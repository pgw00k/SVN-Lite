// 在 Windows 临时目录验证两种排序方向的大小写改名，确保新文件不会被后续删除。
package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestCaseOnlyRenameWindows(t *testing.T) {
	for _, pair := range [][2]string{{"old.txt", "Old.txt"}, {"Old.txt", "old.txt"}} {
		t.Run(pair[0], func(t *testing.T) {
			oldPath, newPath := pair[0], pair[1]
			root := t.TempDir()
			stage := filepath.Join(root, ".svn-lite-tmp-r1-r2")
			if err := os.MkdirAll(filepath.Join(stage, "downloads"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, oldPath), []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			if !pathExists(filepath.Join(root, newPath)) {
				t.Skip("case-sensitive test folder")
			}
			if err := os.WriteFile(filepath.Join(stage, "downloads", newPath), []byte("new"), 0600); err != nil {
				t.Fatal(err)
			}
			s := openTestSession(t, stage, scriptedDiff{}, 0)
			if _, err := s.Store.Initialize(testDiffRepo, 1, 2); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Store.Save(DiffJob{}, []Change{{oldPath, "deleted", "file"}, {newPath, "added", "file"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Store.Complete(context.Background(), DiffJob{}, s.Source); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Store.DB.Exec(`UPDATE pending_changes SET download_status='STAGED' WHERE item='added'`); err != nil {
				t.Fatal(err)
			}
			opts := UpdateOptions{BatchSize: 1}
			for i := 0; i < 2; i++ {
				n, err := prepareChangeDB(context.Background(), testDiffRepo, 1, 2, stage, s.Report, opts)
				if err != nil || n != 2 {
					t.Fatalf("raw paths=%d, err=%v", n, err)
				}
				count, err := effectiveChangeCount(stage)
				if err != nil || count != 1 {
					t.Fatalf("effective paths=%d, err=%v", count, err)
				}
			}
			if err := syncChangesInBatches(context.Background(), root, testDiffRepo, 2, stage, opts, s.Report); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(root, newPath))
			if err != nil || string(data) != "new" {
				t.Fatalf("installed contents %q, err=%v", data, err)
			}
			files, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			for _, file := range files {
				if file.Name() == newPath {
					return
				}
			}
			t.Fatal("target name has the wrong case")
		})
	}
}
