// 覆盖路径级补偿、版本提交门槛、已安装文件的复用和单文件回滚。
package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func putTestFile(t *testing.T, name, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func checkTestFile(t *testing.T, name, value string) {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil || string(data) != value {
		t.Fatalf("%s: got %q, %v, want %q", name, data, err, value)
	}
}

func makeApplyFixture(t *testing.T, root, repository string, changes []Change) string {
	t.Helper()
	stage := filepath.Join(root, ".svn-lite-tmp-r1-r2")
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveManifest(root, &Manifest{Version: 1, Repository: repository, Revision: 1, Inventory: "none"}); err != nil {
		t.Fatal(err)
	}
	if err := initLocalDB(root, repository, 1); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, manifestName))
	if err != nil {
		t.Fatal(err)
	}
	putTestFile(t, filepath.Join(stage, "old-manifest.json"), string(data))
	if err := setActiveSession(root, filepath.Base(stage), 1, 2); err != nil {
		t.Fatal(err)
	}
	s := openTestSession(t, stage, scriptedDiff{}, 0)
	if _, err := s.Store.Initialize(repository, 1, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.Save(DiffJob{}, changes); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.Complete(context.Background(), DiffJob{}, s.Source); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.DB.Exec(`UPDATE pending_changes SET download_status='STAGED'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.DB.Close(); err != nil {
		t.Fatal(err)
	}
	return stage
}

func TestUnresolvedPathKeepsRevisionAndSuccessfulSiblings(t *testing.T) {
	root := t.TempDir()
	stage := makeApplyFixture(t, root, testDiffRepo, []Change{
		{"a/blocked", "added", "file"}, {"b", "modified", "file"}, {"c", "deleted", "file"},
	})
	putTestFile(t, filepath.Join(root, "a"), "parent is a file")
	putTestFile(t, filepath.Join(root, "b"), "old")
	putTestFile(t, filepath.Join(root, "c"), "delete me")
	putTestFile(t, filepath.Join(stage, "downloads", "a", "blocked"), "retry me")
	putTestFile(t, filepath.Join(stage, "downloads", "b"), "new")
	opts := UpdateOptions{BatchSize: 2}
	err := UpdateWithOptions(context.Background(), root, -1, opts)
	if err == nil || !strings.Contains(err.Error(), "1 of 3 paths") {
		t.Fatalf("unresolved path: %v", err)
	}
	checkTestFile(t, filepath.Join(root, "b"), "new")
	checkTestFile(t, filepath.Join(root, "a"), "parent is a file")
	if pathExists(filepath.Join(root, "c")) || pathExists(filepath.Join(root, transactionName)) {
		t.Fatal("subsequent batch not committed")
	}
	if m, err := loadManifest(root); err != nil || m.Revision != 1 {
		t.Fatalf("revision changed: %v, %v", m, err)
	}
	var list bytes.Buffer
	if err := Failures(root, &list); err != nil || !strings.Contains(list.String(), "a/blocked") || !strings.Contains(list.String(), "preflight") {
		t.Fatalf("failures: %s, %v", list.String(), err)
	}
	if err := DiscardSession(root); err == nil {
		t.Fatal("discarded a mixed revision")
	}
	if err := os.Rename(filepath.Join(root, "a"), filepath.Join(root, "unblocked")); err != nil {
		t.Fatal(err)
	}
	if err := UpdateWithOptions(context.Background(), root, -1, opts); err != nil {
		t.Fatal(err)
	}
	checkTestFile(t, filepath.Join(root, "a", "blocked"), "retry me")
	checkTestFile(t, filepath.Join(root, "b"), "new")
	if m, err := loadManifest(root); err != nil || m.Revision != 2 || pathExists(stage) {
		t.Fatalf("resume not committed: %v, %v", m, err)
	}
}

func TestFinalPassAfterLaterBatch(t *testing.T) {
	root := t.TempDir()
	stage := makeApplyFixture(t, root, testDiffRepo, []Change{{"a", "modified", "invalid"}, {"z", "deleted", "file"}})
	putTestFile(t, filepath.Join(root, "a"), "old")
	putTestFile(t, filepath.Join(root, "z"), "old")
	s := openTestSession(t, stage, scriptedDiff{}, 0)
	// 只在后一批成功、前一项已记录失败时解除故障，验证最后一轮确实再次处理首项。
	if _, err := s.Store.DB.Exec(`CREATE TRIGGER fix_after_z AFTER UPDATE ON pending_changes
		WHEN NEW.path='z' AND NEW.download_status='APPLIED' BEGIN
		UPDATE pending_changes SET item='deleted',kind='file' WHERE path='a' AND last_error LIKE 'download:%';
	END`); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.DB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := UpdateWithOptions(context.Background(), root, -1, UpdateOptions{BatchSize: 1}); err != nil {
		t.Fatal(err)
	}
	if pathExists(stage) || pathExists(filepath.Join(root, "a")) || pathExists(filepath.Join(root, "z")) {
		t.Fatal("final pass skipped")
	}
}

func TestMissingSourceAfterPreflightRestoresOldFile(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(root, "stage")
	old, src := filepath.Join(root, "a"), filepath.Join(stage, "downloads", "a")
	putTestFile(t, old, "old")
	putTestFile(t, src, "new")
	op, err := prepareEntry(root, stage, Change{"a", "modified", "file"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := op.Install(); !os.IsNotExist(err) {
		t.Fatalf("missing source: %v", err)
	}
	checkTestFile(t, old, "old")
	if pathExists(op.Backup) {
		t.Fatal("backup was not restored")
	}
}

func TestFailureRecordingErrorStopsCommit(t *testing.T) {
	root := t.TempDir()
	stage := makeApplyFixture(t, root, testDiffRepo, []Change{{"a", "modified", "invalid"}, {"b", "deleted", "file"}})
	s := openTestSession(t, stage, scriptedDiff{}, 0)
	if _, err := s.Store.DB.Exec(`CREATE TRIGGER reject_errors BEFORE UPDATE ON pending_changes
		WHEN NEW.last_error<>'' BEGIN SELECT RAISE(ABORT,'storage failure'); END`); err != nil {
		t.Fatal(err)
	}
	putTestFile(t, filepath.Join(root, "b"), "untouched")
	err := UpdateWithOptions(context.Background(), root, -1, UpdateOptions{BatchSize: 1})
	if err == nil || !strings.Contains(err.Error(), "storage failure") {
		t.Fatalf("database failure was suppressed: %v", err)
	}
	checkTestFile(t, filepath.Join(root, "b"), "untouched")
}

func TestCommitFailureRestoresFilesAndStaging(t *testing.T) {
	root := t.TempDir()
	stage := makeApplyFixture(t, root, testDiffRepo, []Change{
		{"a", "modified", "file"}, {"b", "added", "file"}, {"c", "deleted", "file"},
	})
	for _, rel := range []string{"a", "c"} {
		putTestFile(t, filepath.Join(root, rel), "old")
	}
	for _, rel := range []string{"a", "b"} {
		putTestFile(t, filepath.Join(stage, "downloads", rel), "new")
	}
	s := openTestSession(t, stage, scriptedDiff{}, 0)
	// 在全部重命名结束后拒绝最后一行状态变更，模拟文件已落地但数据库无法提交的故障。
	if _, err := s.Store.DB.Exec(`CREATE TRIGGER reject_commit BEFORE UPDATE ON pending_changes
		WHEN NEW.path='c' AND NEW.download_status='APPLIED'
		BEGIN SELECT RAISE(ABORT,'commit failed'); END`); err != nil {
		t.Fatal(err)
	}
	opts := UpdateOptions{BatchSize: 3}
	if err := UpdateWithOptions(context.Background(), root, -1, opts); err == nil || !strings.Contains(err.Error(), "commit failed") {
		t.Fatalf("failed to simulate database rejection: %v", err)
	}
	for _, rel := range []string{"a", "c"} {
		checkTestFile(t, filepath.Join(root, rel), "old")
	}
	for _, rel := range []string{"a", "b"} {
		checkTestFile(t, filepath.Join(stage, "downloads", rel), "new")
	}
	if pathExists(filepath.Join(root, "b")) || pathExists(filepath.Join(root, transactionName)) {
		t.Fatal("rollback incomplete")
	}
	if _, err := s.Store.DB.Exec("DROP TRIGGER reject_commit"); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.DB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := UpdateWithOptions(context.Background(), root, -1, opts); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"a", "b"} {
		checkTestFile(t, filepath.Join(root, rel), "new")
	}
	if pathExists(filepath.Join(root, "c")) || pathExists(stage) {
		t.Fatal("retry did not finish")
	}
}
