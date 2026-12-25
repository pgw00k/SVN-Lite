package app

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type Client struct{ URL string }

func runSVN(ctx context.Context, args ...string) ([]byte, error) {
	all := append([]string{"--non-interactive"}, args...)
	cmd := exec.CommandContext(ctx, "svn", all...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("svn %s failed: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

type infoXML struct {
	Entry struct {
		Revision string `xml:"revision,attr"`
		URL      string `xml:"url"`
	} `xml:"entry"`
}

func remoteRevision(ctx context.Context, repository string) (int64, error) {
	return remoteRevisionProgress(ctx, repository, nil)
}

func remoteRevisionProgress(ctx context.Context, repository string, heartbeat func()) (int64, error) {
	if heartbeat != nil {
		done := make(chan struct{})
		go func() {
			t := time.NewTicker(5 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					heartbeat()
				}
			}
		}()
		defer close(done)
	}
	out, err := runSVN(ctx, "info", "--xml", "-r", "HEAD", repository+"@HEAD")
	if err != nil {
		return 0, err
	}
	var x infoXML
	if err := xml.Unmarshal(out, &x); err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(x.Entry.Revision, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("cannot parse repository revision from svn info: %w", err)
	}
	return n, nil
}

type diffXML struct {
	Paths struct {
		Entries []struct {
			Path string `xml:",chardata"`
			Item string `xml:"item,attr"`
			Kind string `xml:"kind,attr"`
		} `xml:"path"`
	} `xml:"paths"`
}

type Change struct {
	Rel  string
	Item string
	Kind string
}

func getChanges(ctx context.Context, repository string, from, to int64) ([]Change, error) {
	return getChangesProgress(ctx, repository, from, to, nil)
}

func getChangesProgress(ctx context.Context, repository string, from, to int64, progress func(int64)) ([]Change, error) {
	var changes []Change
	_, err := streamChangesProgress(ctx, repository, from, to, progress, func(ch Change) error {
		changes = append(changes, ch)
		return nil
	})
	return changes, err
}

// streamChangesProgress parses svn diff XML incrementally and sends each path
// to the caller. It never retains the complete change list in memory.
func streamChangesProgress(ctx context.Context, repository string, from, to int64, progress func(int64), consume func(Change) error) (int64, error) {
	if to < from {
		return 0, fmt.Errorf("target revision %d is older than local revision %d; use reset", to, from)
	}
	args := []string{"--non-interactive", "diff", "--summarize", "--xml", "-r", fmt.Sprintf("%d:%d", from, to), repository}
	cmd := exec.CommandContext(ctx, "svn", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	var parsed atomic.Int64
	done := make(chan struct{})
	if progress != nil {
		go func() {
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					progress(parsed.Load())
				}
			}
		}()
	}
	closeDone := func() { close(done) }
	base, err := url.Parse(repository)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		closeDone()
		return 0, err
	}
	decoder := xml.NewDecoder(stdout)
	for {
		token, tokenErr := decoder.Token()
		if tokenErr == io.EOF {
			break
		}
		if tokenErr != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			closeDone()
			return parsed.Load(), fmt.Errorf("parse svn diff XML after %d paths: %w", parsed.Load(), tokenErr)
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "path" {
			continue
		}
		var entry struct {
			Path string `xml:",chardata"`
			Item string `xml:"item,attr"`
			Kind string `xml:"kind,attr"`
		}
		if err := decoder.DecodeElement(&entry, &start); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			closeDone()
			return parsed.Load(), err
		}
		u, err := url.Parse(strings.TrimSpace(entry.Path))
		if err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			closeDone()
			return parsed.Load(), err
		}
		if u.Scheme != base.Scheme || u.Host != base.Host {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			closeDone()
			return parsed.Load(), fmt.Errorf("changed path outside repository URL: %s", entry.Path)
		}
		basePath := strings.TrimSuffix(base.EscapedPath(), "/")
		changedPath := u.EscapedPath()
		if changedPath == basePath || !strings.HasPrefix(changedPath, basePath+"/") {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			closeDone()
			return parsed.Load(), fmt.Errorf("changed path outside repository root: %s", entry.Path)
		}
		rel, err := url.PathUnescape(strings.TrimPrefix(changedPath, basePath+"/"))
		if err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			closeDone()
			return parsed.Load(), err
		}
		if err := validateRel(rel); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			closeDone()
			return parsed.Load(), err
		}
		if err := consume(Change{Rel: rel, Item: entry.Item, Kind: entry.Kind}); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			closeDone()
			return parsed.Load(), fmt.Errorf("store changed path %s: %w", rel, err)
		}
		parsed.Add(1)
	}
	closeDone()
	if err := cmd.Wait(); err != nil {
		return parsed.Load(), fmt.Errorf("svn diff --summarize failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if progress != nil {
		progress(parsed.Load())
	}
	return parsed.Load(), nil
}

func validateRel(rel string) error {
	if rel == "" || strings.Contains(rel, "\\") || strings.HasPrefix(rel, "/") {
		return fmt.Errorf("unsafe repository path %q", rel)
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("unsafe repository path %q", rel)
		}
	}
	return nil
}

func export(ctx context.Context, repository string, revision int64, target string) error {
	// SVN export expects a destination that does not already exist. Discard
	// stdout: svn export prints one line per file, which could otherwise create
	// a huge in-memory buffer when exporting a large added directory.
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	args := []string{"--non-interactive", "export", "-r", strconv.FormatInt(revision, 10), repository, target}
	cmd := exec.CommandContext(ctx, "svn", args...)
	cmd.Stdout = io.Discard
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("svn export %s failed: %w: %s", repository, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func catTo(ctx context.Context, repository string, revision int64, target string) error {
	cmd := exec.CommandContext(ctx, "svn", "--non-interactive", "cat", "-r", strconv.FormatInt(revision, 10), repository)
	f, err := os.Create(target)
	if err != nil {
		return err
	}
	cmd.Stdout = f
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	closeErr := f.Close()
	if runErr != nil {
		_ = os.Remove(target)
		return fmt.Errorf("svn cat failed: %w: %s", runErr, strings.TrimSpace(stderr.String()))
	}
	if closeErr != nil {
		_ = os.Remove(target)
		return closeErr
	}
	return nil
}
