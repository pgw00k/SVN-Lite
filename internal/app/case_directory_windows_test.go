// 复现 Windows 上同名大小写目录被整目录移动，以及打开文件占用导致的重命名失败。
package app

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWindowsSharedDirectoryResume(t *testing.T) {
	requireSVNTools(t, "svn", "svnmucc", "svnadmin")
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo")
	url := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(repoDir)}).String()
	run := func(name string, args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(ctx, name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", name, err, out)
		}
	}
	run("svnadmin", "create", repoDir)
	src := filepath.Join(dir, "source")
	putTestFile(t, src, "unchanged")
	run("svnmucc", "-m", "base", "mkdir", url+"/maya", "put", src, url+"/maya/keep", "put", src, url+"/maya/p1", "put", src, url+"/maya/p2",
		"mkdir", url+"/map", "mkdir", url+"/map/art", "put", src, url+"/map/art/keep")
	putTestFile(t, src, "updated")
	run("svnmucc", "-m", "target", "mkdir", url+"/Maya", "put", src, url+"/Maya/wall", "put", src, url+"/maya/p1", "put", src, url+"/maya/p2",
		"mkdir", url+"/map/Art", "put", src, url+"/map/Art/added")
	for _, test := range []string{"legacy-staged", "fresh", "ambiguous-child"} {
		t.Run(test, func(t *testing.T) {
			root := filepath.Join(dir, test)
			if err := Checkout(ctx, url, 1, root); err != nil {
				t.Fatal(err)
			}
			if !pathExists(filepath.Join(root, "Maya", "keep")) {
				t.Skip("case sensitive directory")
			}
			if test == "legacy-staged" {
				// 旧会话失败回滚后暂存目录同时包含两个 SVN 目录的内容，且新增文件可能被父目录过滤。
				stage := makeApplyFixture(t, root, url, []Change{
					{"Maya", "added", "dir"}, {"Maya/wall", "added", "file"},
					{"maya/p1", "modified", "file"}, {"maya/p2", "modified", "file"},
					{"map/Art", "added", "dir"},
				})
				local, err := openLocalDB(stage)
				if err != nil {
					t.Fatal(err)
				}
				_, err = local.db.Exec(`UPDATE pending_changes SET download_status='PENDING' WHERE path IN ('Maya/wall','maya/p2')`)
				local.close()
				if err != nil {
					t.Fatal(err)
				}
				putTestFile(t, filepath.Join(stage, "downloads", "Maya", "wall"), "updated")
				putTestFile(t, filepath.Join(stage, "downloads", "maya", "p1"), "updated")
				if err := os.Remove(filepath.Join(root, "maya", "p1")); err != nil {
					t.Fatal(err)
				}
			}
			if test == "ambiguous-child" {
				putTestFile(t, filepath.Join(root, "maya", "wall"), "existing")
			}
			err := UpdateWithOptions(ctx, root, 2, UpdateOptions{BatchSize: 10})
			if test == "ambiguous-child" {
				if err == nil {
					t.Fatal("overwrote an ambiguous file")
				}
				checkTestFile(t, filepath.Join(root, "maya", "wall"), "existing")
				var list bytes.Buffer
				if err := Failures(root, &list); err != nil || !strings.Contains(list.String(), "BLOCKED") {
					t.Fatalf("missing conflict: %v %s", err, list.String())
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				checkTestFile(t, filepath.Join(root, "Maya", "wall"), "updated")
			}
			checkTestFile(t, filepath.Join(root, "maya", "keep"), "unchanged")
			checkTestFile(t, filepath.Join(root, "maya", "p1"), "updated")
			checkTestFile(t, filepath.Join(root, "maya", "p2"), "updated")
			// 原有的 map/art 在 Diff 中没有任何变更，不能丢失旧目录里的 keep。
			checkTestFile(t, filepath.Join(root, "map", "art", "keep"), "unchanged")
			checkTestFile(t, filepath.Join(root, "map", "Art", "added"), "updated")
		})
	}
}

func TestWindowsTwoNewDirectoriesAreDeferredBeforeExport(t *testing.T) {
	root := t.TempDir()
	makeApplyFixture(t, root, testDiffRepo, []Change{
		{"Maya", "added", "dir"}, {"maya", "added", "dir"}, {"z", "deleted", "file"},
	})
	putTestFile(t, filepath.Join(root, "z"), "old")
	err := UpdateWithOptions(context.Background(), root, -1, UpdateOptions{BatchSize: 1})
	if err == nil || !strings.Contains(err.Error(), "2 of 3 paths") || pathExists(filepath.Join(root, "z")) {
		t.Fatalf("unresolved aliases: %v", err)
	}
	var list bytes.Buffer
	if err := Failures(root, &list); err != nil || strings.Count(list.String(), "BLOCKED") != 2 {
		t.Fatalf("expected two deferred directories: %v %s", err, list.String())
	}
}

func TestWindowsLockedFileDoesNotBlockLaterBatches(t *testing.T) {
	root := t.TempDir()
	stage := makeApplyFixture(t, root, testDiffRepo, []Change{
		{"a", "modified", "file"}, {"b", "modified", "file"}, {"c", "modified", "file"}, {"d", "modified", "file"},
	})
	for _, rel := range []string{"a", "b", "c", "d"} {
		putTestFile(t, filepath.Join(root, rel), "old")
		putTestFile(t, filepath.Join(stage, "downloads", rel), "new")
	}
	locked, err := os.Open(filepath.Join(root, "b"))
	if err != nil {
		t.Fatal(err)
	}
	defer locked.Close()
	opts := UpdateOptions{BatchSize: 3}
	if err := UpdateWithOptions(context.Background(), root, -1, opts); err == nil {
		t.Fatal("locked file should remain unresolved")
	}
	for _, rel := range []string{"a", "c", "d"} {
		checkTestFile(t, filepath.Join(root, rel), "new")
	}
	checkTestFile(t, filepath.Join(root, "b"), "old")
	checkTestFile(t, filepath.Join(stage, "downloads", "b"), "new")
	var list bytes.Buffer
	if err := Failures(root, &list); err != nil || !strings.Contains(list.String(), "STAGED\tb\tapply: rename") {
		t.Fatalf("rename error lost: %s, %v", list.String(), err)
	}
	if err := locked.Close(); err != nil {
		t.Fatal(err)
	}
	if err := UpdateWithOptions(context.Background(), root, -1, opts); err != nil {
		t.Fatal(err)
	}
	checkTestFile(t, filepath.Join(root, "b"), "new")
}
