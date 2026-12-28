// SVN 命令封装、故障分类与固定版本的文件下载。
package app

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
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

type DiffStreamError struct {
	Command   string
	Parsed    int64
	ExitCode  int
	Stderr    string
	ParseErr  error
	WaitErr   error
	Retryable bool
}

func (e *DiffStreamError) Error() string {
	command := e.Command
	if command == "" {
		command = "diff"
	}
	parts := []string{fmt.Sprintf("SVN %s stream failed after %d parsed entries", command, e.Parsed)}
	if e.ParseErr != nil {
		parts = append(parts, "XML: "+e.ParseErr.Error())
	}
	if e.WaitErr != nil {
		parts = append(parts, "process: "+e.WaitErr.Error())
	} else {
		parts = append(parts, "process exit: 0")
	}
	if e.Stderr != "" {
		parts = append(parts, "stderr: "+e.Stderr)
	}
	return strings.Join(parts, "; ")
}

func (e *DiffStreamError) IsRetryable() bool { return e.Retryable }

func retryableSVNFailure(parseErr, waitErr error, stderr string, ctxErr error) bool {
	if ctxErr != nil {
		return false // user cancellation / shutdown is not a transport retry
	}
	msg := strings.ToLower(stderr)
	// 权限、证书、版本和路径错误优先于截断信号，避免错误配置反复重连。
	permanent := []string{
		"e170001", "e175013", "e170000", "e160013", "e215004", "e215000",
		"e160006", "e230001", "e195012", "e200009", "no such revision",
		"authentication failed", "authorization failed", "authentication required",
		"could not authenticate", "forbidden", "not found",
		"repository not found", "does not exist",
	}
	for _, marker := range permanent {
		if strings.Contains(msg, marker) {
			return false
		}
	}
	if unexpectedEOF(parseErr) || errors.Is(parseErr, errDiffIdle) {
		return true
	}
	if waitErr == nil && parseErr == nil {
		return false
	}
	transient := []string{
		"unexpected eof", "eof", "connection reset", "connection aborted",
		"connection timed out", "operation timed out", "timed out",
		"could not connect", "connection refused", "connection closed",
		"network is unreachable", "network error", "broken pipe",
		"e175002", "e175003", "e170013", "e120108", "e120105",
		"e120109", "e730061", "e730054", "e730053",
		"408", "429", "500", "502", "503", "504",
		"bad gateway", "service unavailable", "gateway timeout",
		"temporarily unavailable",
	}
	for _, marker := range transient {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	// Unknown errors are not retried automatically: they may be local parsing,
	// path-validation, or database failures rather than transient network faults.
	return false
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
	args := []string{"--non-interactive", "export", "-r", strconv.FormatInt(revision, 10), pinnedURL(repository, revision), target}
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
	cmd := exec.CommandContext(ctx, "svn", "--non-interactive", "cat", "-r", strconv.FormatInt(revision, 10), pinnedURL(repository, revision))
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
