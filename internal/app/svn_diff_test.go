// 验证真实 SVN 子进程的空闲超时、截断 XML，以及目录拆分后的端到端更新。
package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDiffXMLRequiresCompleteListing(t *testing.T) {
	listing := xmlListing{"diff", "paths", "path"}
	for _, tc := range []struct {
		doc    string
		parsed int64
		ok     bool
	}{
		{`<diff><paths/></diff>`, 0, true},
		{`<diff><paths><path>file</path></paths></diff>`, 1, true},
		{`<diff><paths><path>file</path><path>next`, 1, false},
		{`<diff><paths></paths>`, 0, false},
		{`<diff/>`, 0, false},
		{`<diff><paths/></diff><diff/>`, 0, false},
		{`<html/>`, 0, false},
		{"", 0, false},
	} {
		n, err := listing.decode(strings.NewReader(tc.doc), func(svnEntry) error { return nil })
		if n != tc.parsed || (err == nil) != tc.ok {
			t.Errorf("%q: parsed=%d, error=%v", tc.doc, n, err)
		}
	}
	if retryableSVNFailure(errDiffIdle, nil, "svn: E160006: No such revision", nil) {
		t.Fatal("permanent error should take precedence over timeout")
	}
}

func requireSVNTools(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s unavailable", name)
		}
	}
}

func TestDiffIdleTimeoutStopsSilentProcess(t *testing.T) {
	requireSVNTools(t, "svn")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer server.Close()
	source := SVNDiffSource{Repository: server.URL + "/repo", From: 1, To: 3, IdleTimeout: 500 * time.Millisecond}
	err := source.Changes(ctx, DiffJob{}, func(Change) error { return nil })
	cancel() // 释放仍在等待的 HTTP 处理器，避免等待整个测试超时时间。
	var stream *DiffStreamError
	if !errors.As(err, &stream) || !stream.IsRetryable() || !errors.Is(stream.ParseErr, errDiffIdle) {
		t.Fatalf("expected retryable idle timeout, got %v", err)
	}
}

func TestSplitDiffOnlyAndApplyPinnedSVN(t *testing.T) {
	requireSVNTools(t, "svn", "svnadmin", "svnmucc")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	scratch := t.TempDir()
	repo := filepath.Join(scratch, "repo")
	mirror := filepath.Join(scratch, "mirror")
	run := func(name string, args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(ctx, name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", name, err, out)
		}
	}
	run("svnadmin", "create", repo)
	path := filepath.ToSlash(repo)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	repository := (&url.URL{Scheme: "file", Path: path}).String()
	remote := func(rel string) string { return repositoryURL(repository, rel) }
	oldFile, newFile := filepath.Join(scratch, "old"), filepath.Join(scratch, "new")
	for name, content := range map[string]string{oldFile: "old", newFile: "new"} {
		if err := os.WriteFile(name, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const dir = "a b"
	const nested = dir + "/nested"
	run("svnmucc", "-m", "base", "mkdir", remote(dir), "put", oldFile, remote(nested),
		"mkdir", remote("swap"), "put", oldFile, remote("swap/old"),
		"put", oldFile, remote("removed"))
	if err := Checkout(ctx, repository, 1, mirror); err != nil {
		t.Fatal(err)
	}
	run("svnmucc", "-m", "update", "put", newFile, remote(nested), "rm", remote("removed"),
		"rm", remote("swap"), "put", newFile, remote("swap"), "mkdir", remote("fresh"),
		"put", newFile, remote("fresh/leaf"), "propset", "note", "changed", repository)
	// 复用旧版的未完成会话以触发浅层接管，不依赖实际网络断开。
	stage := filepath.Join(mirror, ".svn-lite-tmp-r1-r2")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := setActiveSession(mirror, filepath.Base(stage), 1, 2); err != nil {
		t.Fatal(err)
	}
	local, err := openLocalDB(stage)
	if err != nil {
		t.Fatal(err)
	}
	_, err = local.db.Exec(`INSERT INTO update_session VALUES(1,?,1,2,'diff_incomplete',0,'','')`, repository)
	local.close()
	if err != nil {
		t.Fatal(err)
	}
	checkFile := func(rel, want string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(mirror, rel))
		if err != nil || string(b) != want {
			t.Fatalf("%s: got %q, want %q, error %v", rel, b, want, err)
		}
	}
	checkRevision := func(want int64) {
		t.Helper()
		m, err := loadManifest(mirror)
		if err != nil || m.Revision != want {
			t.Fatalf("manifest: %+v, %v", m, err)
		}
	}
	if err := UpdateWithOptions(ctx, mirror, -1, UpdateOptions{DiffOnly: true, Prefetch: true}); err == nil {
		t.Fatal("unexpected prefetch during --diff-only")
	}
	if err := UpdateWithOptions(ctx, mirror, -1, UpdateOptions{DiffOnly: true}); err != nil {
		t.Fatal(err)
	}
	checkFile(nested, "old")
	checkFile("removed", "old")
	checkRevision(1)
	if pathExists(filepath.Join(stage, "downloads")) {
		t.Fatal("Diff-only downloaded files")
	}
	// HEAD 删除路径后仍应下载指定旧版本，且直接复用持久化的清单。
	run("svnmucc", "-m", "advance", "rm", remote(dir), "rm", remote("fresh"))
	if err := UpdateWithOptions(ctx, mirror, -1, UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	checkRevision(2)
	checkFile(nested, "new")
	checkFile("fresh/leaf", "new")
	checkFile("swap", "new")
	for _, p := range []string{stage, filepath.Join(mirror, "removed"), filepath.Join(mirror, ".svn")} {
		if pathExists(p) {
			t.Errorf("unexpected path after update: %s", p)
		}
	}
}
