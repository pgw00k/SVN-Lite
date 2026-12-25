package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const transactionName = ".svn-lite-active-txn.json"

type applyOp struct {
	change Change
	staged string
}

type rollbackEntry struct {
	path    string
	backup  string
	existed bool
}

type journalEntry struct {
	Rel     string `json:"path"`
	Existed bool   `json:"existed"`
}
type transactionJournal struct {
	Version int            `json:"version"`
	Stage   string         `json:"stage"`
	Entries []journalEntry `json:"entries"`
}

// applyWithRollback writes a durable intent journal before changing the target.
// The old manifest is copied into stage by Update before this function is called.
func applyWithRollback(root, stage string, ops []applyOp) (func() error, error) {
	return applyWithRollbackProgress(root, stage, ops, nil)
}

func applyWithRollbackProgress(root, stage string, ops []applyOp, report *progressReporter) (func() error, error) {
	backupRoot := filepath.Join(stage, "backup")
	if err := os.MkdirAll(backupRoot, 0755); err != nil {
		return nil, err
	}
	journal := transactionJournal{Version: 1, Stage: filepath.Base(stage)}
	entries := make([]rollbackEntry, 0, len(ops))
	if report != nil {
		report.log("transaction preflight: validating %d paths", len(ops))
	}
	for i, op := range ops {
		rel := filepath.FromSlash(op.change.Rel)
		if rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return nil, fmt.Errorf("unsafe path %q", op.change.Rel)
		}
		dst := filepath.Join(root, rel)
		if err := ensureNoSymlinkParents(root, dst); err != nil {
			return nil, err
		}
		entry := rollbackEntry{path: dst, backup: filepath.Join(backupRoot, rel)}
		if _, err := os.Lstat(dst); err == nil {
			entry.existed = true
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		entries = append(entries, entry)
		journal.Entries = append(journal.Entries, journalEntry{Rel: op.change.Rel, Existed: entry.existed})
		if report != nil && (i+1)%5000 == 0 {
			report.log("transaction preflight: %d/%d paths checked", i+1, len(ops))
		}
	}
	if report != nil {
		report.log("writing transaction journal for %d paths", len(journal.Entries))
	}
	if err := writeJournal(root, journal); err != nil {
		return nil, err
	}

	rollback := func() error {
		var firstErr error
		for i := len(entries) - 1; i >= 0; i-- {
			e := entries[i]
			if e.existed {
				if _, err := os.Lstat(e.backup); err == nil {
					if err := os.RemoveAll(e.path); err != nil && firstErr == nil {
						firstErr = err
					}
					if err := os.MkdirAll(filepath.Dir(e.path), 0755); err != nil && firstErr == nil {
						firstErr = err
					}
					if err := os.Rename(e.backup, e.path); err != nil && firstErr == nil {
						firstErr = err
					}
				} else if !os.IsNotExist(err) && firstErr == nil {
					firstErr = err
				}
			} else {
				if err := os.RemoveAll(e.path); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}
		return firstErr
	}
	fail := func(cause error) error {
		if rbErr := rollback(); rbErr != nil {
			return fmt.Errorf("%v; rollback failed: %w (transaction journal retained)", cause, rbErr)
		}
		if clearErr := clearJournal(root); clearErr != nil {
			return fmt.Errorf("%v; clear transaction journal: %w", cause, clearErr)
		}
		return cause
	}

	if report != nil {
		report.log("apply phase started: %d filesystem operations", len(ops))
	}
	for i, op := range ops {
		e := entries[i]
		if err := os.MkdirAll(filepath.Dir(e.path), 0755); err != nil {
			return nil, fail(err)
		}
		if e.existed {
			if err := os.MkdirAll(filepath.Dir(e.backup), 0755); err != nil {
				return nil, fail(err)
			}
			if err := os.Rename(e.path, e.backup); err != nil {
				return nil, fail(err)
			}
		}
		if op.change.Item != "deleted" {
			if err := os.Rename(op.staged, e.path); err != nil {
				return nil, fail(err)
			}
		}
		if report != nil && ((i+1)%100 == 0 || i+1 == len(ops)) {
			report.log("apply progress: %d/%d paths applied", i+1, len(ops))
		}
	}
	if report != nil {
		report.log("apply phase complete")
	}
	return rollback, nil
}

func writeJournal(root string, j transactionJournal) error {
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(root, transactionName+".tmp")
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return replaceFile(tmp, filepath.Join(root, transactionName))
}

func clearJournal(root string) error {
	if err := os.Remove(filepath.Join(root, transactionName)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// recoverTransaction rolls back an interrupted update. It is safe to run when
// the crash happened before, during, or just after a file replacement.
func recoverTransaction(root string) error {
	journalPath := filepath.Join(root, transactionName)
	data, err := os.ReadFile(journalPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var j transactionJournal
	if err := json.Unmarshal(data, &j); err != nil {
		return fmt.Errorf("read transaction journal: %w", err)
	}
	if (j.Version != 1 && j.Version != 2) || !strings.HasPrefix(j.Stage, ".svn-lite-tmp-") || filepath.Base(j.Stage) != j.Stage {
		return fmt.Errorf("invalid SVN-Lite transaction journal; refusing automatic recovery")
	}
	stage := filepath.Join(root, j.Stage)
	if j.Version == 2 {
		return recoverSQLiteTransaction(root, j, stage)
	}
	for i := len(j.Entries) - 1; i >= 0; i-- {
		e := j.Entries[i]
		if err := validateRel(e.Rel); err != nil {
			return err
		}
		dst := filepath.Join(root, filepath.FromSlash(e.Rel))
		if err := ensureNoSymlinkParents(root, dst); err != nil {
			return err
		}
		if !e.Existed {
			if err := os.RemoveAll(dst); err != nil {
				return err
			}
			continue
		}
		backup := filepath.Join(stage, "backup", filepath.FromSlash(e.Rel))
		if _, err := os.Lstat(backup); err == nil {
			if err := os.RemoveAll(dst); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
				return err
			}
			if err := os.Rename(backup, dst); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	oldManifest := filepath.Join(stage, "old-manifest.json")
	if data, err := os.ReadFile(oldManifest); err == nil {
		tmp := filepath.Join(root, manifestName+".recover")
		if err := os.WriteFile(tmp, data, 0644); err != nil {
			return err
		}
		if err := replaceFile(tmp, filepath.Join(root, manifestName)); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := clearJournal(root); err != nil {
		return err
	}
	return os.RemoveAll(stage)
}

func ensureNoSymlinkParents(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("path escapes checkout: %s", target)
	}
	cur := root
	parts := strings.Split(filepath.Dir(rel), string(filepath.Separator))
	for _, part := range parts {
		if part == "." || part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to traverse symlink parent: %s", cur)
		}
		if !info.IsDir() {
			return fmt.Errorf("parent path is not a directory: %s", cur)
		}
	}
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to replace symlink: %s", target)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
