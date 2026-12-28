// 验证小批次失败后只重试未完成项，保留已提交文件与尚未应用的暂存内容。
package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSmallBatchResume(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(root, ".svn-lite-tmp-r1-r2")
	if err := os.MkdirAll(filepath.Join(stage, "downloads"), 0700); err != nil {
		t.Fatal(err)
	}
	s := openTestSession(t, stage, scriptedDiff{}, 0)
	if _, err := s.Store.Initialize(testDiffRepo, 1, 2); err != nil {
		t.Fatal(err)
	}
	// 第二批通过无效节点模拟下载错误，整个测试不访问外部仓库。
	if _, err := s.Store.Save(DiffJob{}, []Change{
		{"a", "modified", "file"}, {"b", "deleted", "file"},
		{"c", "deleted", "file"}, {"d", "modified", "invalid"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.Complete(context.Background(), DiffJob{}, s.Source); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.DB.Exec(`UPDATE pending_changes SET download_status='STAGED' WHERE path='a'`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b", "c", "d"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stage, "downloads", "a"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	opts := UpdateOptions{BatchSize: 2}
	apply := func() error {
		return syncChangesInBatches(context.Background(), root, testDiffRepo, 2, stage, opts, s.Report)
	}
	if err := apply(); err == nil {
		t.Fatal("failed batch was applied")
	}
	var states string
	if err := s.Store.DB.QueryRow(`SELECT group_concat(download_status,',') FROM
		(SELECT download_status FROM pending_changes ORDER BY path)`).Scan(&states); err != nil || states != "APPLIED,APPLIED,STAGED,PENDING" {
		t.Fatalf("states=%q, err=%v", states, err)
	}
	if pathExists(filepath.Join(root, "b")) || !pathExists(filepath.Join(root, "c")) || pathExists(filepath.Join(stage, "backup")) {
		t.Fatal("batch boundary not respected")
	}
	if _, err := s.Store.Save(DiffJob{}, []Change{{"d", "deleted", "file"}}); err != nil {
		t.Fatal(err)
	}
	if err := apply(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(root, "a"))
	if err != nil || string(b) != "new" || pathExists(filepath.Join(root, "c")) || pathExists(filepath.Join(root, "d")) {
		t.Fatalf("incorrect resumed content: %q, %v", b, err)
	}
}

func TestPrefetchUsesCommittedChanges(t *testing.T) {
	stage := t.TempDir()
	s := openTestSession(t, stage, scriptedDiff{}, 0)
	if _, err := s.Store.Initialize(testDiffRepo, 1, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.Save(DiffJob{}, []Change{
		{"old", "deleted", "dir"}, {"old/child", "deleted", "file"}, {"second", "deleted", "file"},
	}); err != nil {
		t.Fatal(err)
	}
	d := BatchDownloader{Options: UpdateOptions{BatchSize: 1}, Report: s.Report, Stage: stage}
	if err := d.Prefetch(context.Background(), s.Store.DB); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.Store.DB.QueryRow(`SELECT COUNT(*) FROM pending_changes WHERE download_status='STAGED'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("staged=%d, err=%v", n, err)
	}
	assertDiffState(t, s, "diff_incomplete", 3, 1)
}
