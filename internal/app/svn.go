package app

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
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
	if to < from {
		return nil, fmt.Errorf("target revision %d is older than local revision %d; use reset", to, from)
	}
	out, err := runSVN(ctx, "diff", "--summarize", "--xml", "-r", fmt.Sprintf("%d:%d", from, to), repository)
	if err != nil {
		return nil, err
	}
	var d diffXML
	if err := xml.Unmarshal(out, &d); err != nil {
		return nil, err
	}
	base, err := url.Parse(repository)
	if err != nil {
		return nil, err
	}
	var changes []Change
	for _, p := range d.Paths.Entries {
		u, err := url.Parse(strings.TrimSpace(p.Path))
		if err != nil {
			return nil, fmt.Errorf("invalid changed URL %q: %w", p.Path, err)
		}
		if u.Scheme != base.Scheme || u.Host != base.Host {
			return nil, fmt.Errorf("changed path is outside repository URL: %s", p.Path)
		}
		basePath := strings.TrimSuffix(base.EscapedPath(), "/")
		changedPath := u.EscapedPath()
		if changedPath == basePath {
			return nil, fmt.Errorf("repository root itself changed; use reset")
		}
		if !strings.HasPrefix(changedPath, basePath+"/") {
			return nil, fmt.Errorf("changed path is outside repository root: %s", p.Path)
		}
		relEscaped := strings.TrimPrefix(changedPath, basePath+"/")
		rel, err := url.PathUnescape(relEscaped)
		if err != nil {
			return nil, err
		}
		if err := validateRel(rel); err != nil {
			return nil, err
		}
		changes = append(changes, Change{Rel: rel, Item: p.Item, Kind: p.Kind})
	}
	return changes, nil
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
	// SVN export expects a destination that does not already exist.
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	_, err := runSVN(ctx, "export", "-r", strconv.FormatInt(revision, 10), repository, target)
	return err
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
