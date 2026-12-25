package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateRel(t *testing.T) {
	for _, good := range []string{"src/main.go", "目录/文件.txt", "a b/c"} {
		if err := validateRel(good); err != nil {
			t.Errorf("validateRel(%q): %v", good, err)
		}
	}
	for _, bad := range []string{"", "../secret", "a/../secret", "/absolute", `a\\b`, "a//b", "./a"} {
		if err := validateRel(bad); err == nil {
			t.Errorf("validateRel(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestCollapseChanges(t *testing.T) {
	in := []Change{
		{Rel: "dir", Item: "added", Kind: "dir"},
		{Rel: "dir/a.txt", Item: "added", Kind: "file"},
		{Rel: "other.txt", Item: "modified", Kind: "file"},
	}
	got := collapseChanges(in)
	if len(got) != 2 || got[0].Rel != "dir" || got[1].Rel != "other.txt" {
		t.Fatalf("unexpected collapsed changes: %#v", got)
	}
}

func TestManifestRoundTripAndVerifyHash(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src", "a.txt"), []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	m, err := buildManifest(root, "https://example.test/repo", 42)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveManifest(root, m); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadManifest(root)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Revision != 42 || len(loaded.Files) != 1 {
		t.Fatalf("unexpected manifest: %#v", loaded)
	}
	rec, err := hashFile(filepath.Join(root, "src", "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if rec != loaded.Files["src/a.txt"] {
		t.Fatalf("hash mismatch: %#v != %#v", rec, loaded.Files["src/a.txt"])
	}
}

func TestApplyRollback(t *testing.T) {
	root := t.TempDir()
	stage := t.TempDir()
	old := filepath.Join(root, "file.txt")
	if err := os.WriteFile(old, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(stage, "new.txt")
	if err := os.WriteFile(staged, []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}
	rollback, err := applyWithRollback(root, stage, []applyOp{{change: Change{Rel: "file.txt", Item: "modified", Kind: "file"}, staged: staged}})
	if err != nil {
		t.Fatal(err)
	}
	if err := rollback(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(old)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "old" {
		t.Fatalf("rollback restored %q, want old", b)
	}
}

func TestRecoverInterruptedTransaction(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(root, ".svn-lite-tmp-test")
	backup := filepath.Join(stage, "backup", "a.txt")
	if err := os.MkdirAll(filepath.Dir(backup), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, []byte("before"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "a"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("after"), 0644); err != nil {
		t.Fatal(err)
	}
	oldManifest := []byte(`{"version":1,"repository":"https://example.test/repo","revision":1,"last_sync":"2026-01-01T00:00:00Z","files":{}}`)
	if err := os.WriteFile(filepath.Join(stage, "old-manifest.json"), oldManifest, 0600); err != nil {
		t.Fatal(err)
	}
	j := transactionJournal{Version: 1, Stage: filepath.Base(stage), Entries: []journalEntry{{Rel: "a.txt", Existed: true}}}
	if err := writeJournal(root, j); err != nil {
		t.Fatal(err)
	}
	if err := recoverTransaction(root); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "before" {
		t.Fatalf("recovered file = %q, want before", got)
	}
	if _, err := os.Stat(filepath.Join(root, transactionName)); !os.IsNotExist(err) {
		t.Fatalf("journal still exists: %v", err)
	}
	m, err := loadManifest(root)
	if err != nil {
		t.Fatal(err)
	}
	if m.Revision != 1 {
		t.Fatalf("manifest revision = %d, want 1", m.Revision)
	}
}
