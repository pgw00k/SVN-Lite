package app

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func Checkout(ctx context.Context, repository string, revision int64, target string) error {
	if revision < 0 {
		var err error
		revision, err = remoteRevision(ctx, repository)
		if err != nil {
			return err
		}
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	if _, err := os.Stat(abs); err == nil {
		return fmt.Errorf("target already exists: %s (use an empty/nonexistent directory)", abs)
	} else if !os.IsNotExist(err) {
		return err
	}
	parent := filepath.Dir(abs)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	unlock, err := acquireLock(abs)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Stat(abs); err == nil {
		return fmt.Errorf("target already exists: %s", abs)
	} else if !os.IsNotExist(err) {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".svn-lite-checkout-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := export(ctx, repository, revision, stage); err != nil {
		return err
	}
	m, err := buildManifest(stage, repository, revision)
	if err != nil {
		return err
	}
	if err := saveManifest(stage, m); err != nil {
		return err
	}
	if err := os.Rename(stage, abs); err != nil {
		return err
	}
	fmt.Printf("Checkout complete: revision %d -> %s\n", revision, abs)
	return nil
}

func Reset(ctx context.Context, repository string, revision int64, target string) error {
	abs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	if _, err := os.Stat(abs); err != nil {
		return fmt.Errorf("target does not exist: %w", err)
	}
	unlock, err := acquireLock(abs)
	if err != nil {
		return err
	}
	defer unlock()
	if err := recoverTransaction(abs); err != nil {
		return err
	}
	parent := filepath.Dir(abs)
	stage, err := os.MkdirTemp(parent, ".svn-lite-reset-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if revision < 0 {
		revision, err = remoteRevision(ctx, repository)
		if err != nil {
			return err
		}
	}
	if err := export(ctx, repository, revision, stage); err != nil {
		return err
	}
	m, err := buildManifest(stage, repository, revision)
	if err != nil {
		return err
	}
	if err := saveManifest(stage, m); err != nil {
		return err
	}
	backup := abs + ".svn-lite-old"
	if _, err := os.Lstat(backup); err == nil {
		return fmt.Errorf("reset backup already exists: %s; inspect it before retrying", backup)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(abs, backup); err != nil {
		return err
	}
	if err := os.Rename(stage, abs); err != nil {
		_ = os.Rename(backup, abs)
		return err
	}
	_ = os.RemoveAll(backup)
	fmt.Printf("Reset complete: revision %d\n", revision)
	return nil
}

func Update(ctx context.Context, target string, requested int64) error {
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	m, err := loadManifest(root)
	if err != nil {
		return err
	}
	to := requested
	if to < 0 {
		to, err = remoteRevision(ctx, m.Repository)
		if err != nil {
			return err
		}
	}
	if to == m.Revision {
		fmt.Printf("Already at revision %d\n", to)
		return nil
	}
	if to < m.Revision {
		return fmt.Errorf("target revision %d is older than local revision %d; use reset", to, m.Revision)
	}
	unlock, err := acquireLock(root)
	if err != nil {
		return err
	}
	defer unlock()
	if err := recoverTransaction(root); err != nil {
		return err
	}
	// Reload after acquiring the lock in case another process completed an update.
	m, err = loadManifest(root)
	if err != nil {
		return err
	}
	if to < m.Revision {
		return fmt.Errorf("checkout advanced to revision %d while waiting for lock", m.Revision)
	}
	if to == m.Revision {
		fmt.Printf("Already at revision %d\n", to)
		return nil
	}
	changes, err := getChanges(ctx, m.Repository, m.Revision, to)
	if err != nil {
		return err
	}
	stage, err := os.MkdirTemp(root, ".svn-lite-tmp-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	oldManifest, err := os.ReadFile(filepath.Join(root, manifestName))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stage, "old-manifest.json"), oldManifest, 0600); err != nil {
		return err
	}
	ops, err := downloadChanges(ctx, m.Repository, to, stage, changes)
	if err != nil {
		return err
	}
	rollback, err := applyWithRollback(root, stage, ops)
	if err != nil {
		return err
	}
	newManifest, err := buildManifest(root, m.Repository, to)
	if err != nil {
		if recoveryErr := recoverTransaction(root); recoveryErr != nil {
			return fmt.Errorf("%v; recovery failed: %w", err, recoveryErr)
		}
		return err
	}
	if err := saveManifest(root, newManifest); err != nil {
		if recoveryErr := recoverTransaction(root); recoveryErr != nil {
			return fmt.Errorf("%v; recovery failed: %w", err, recoveryErr)
		}
		return err
	}
	if err := clearJournal(root); err != nil {
		if recoveryErr := recoverTransaction(root); recoveryErr != nil {
			return fmt.Errorf("clear transaction journal: %v; recovery failed: %w", err, recoveryErr)
		}
		return err
	}
	_ = rollback // backups are discarded when stage is removed after commit

	fmt.Printf("Updated revision %d -> %d (%d changed paths)\n", m.Revision, to, len(changes))
	return nil
}

func nowUTC() time.Time { return time.Now().UTC() }

func escapeRepoPath(rel string) string {
	parts := strings.Split(rel, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func Info(target string) error {
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	unlock, err := acquireLock(root)
	if err != nil {
		return err
	}
	defer unlock()
	if err := recoverTransaction(root); err != nil {
		return err
	}
	m, err := loadManifest(root)
	if err != nil {
		return err
	}
	fmt.Printf("Repository: %s\nRevision:   %d\nLast sync:  %s\nFiles:      %d\n", m.Repository, m.Revision, m.LastSync.Format(time.RFC3339), len(m.Files))
	return nil
}

func RemoteInfo(ctx context.Context, repository string) error {
	r, err := remoteRevision(ctx, repository)
	if err != nil {
		return err
	}
	fmt.Printf("Repository: %s\nHEAD:       %d\n", repository, r)
	return nil
}

func Verify(target string) error {
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	unlock, err := acquireLock(root)
	if err != nil {
		return err
	}
	defer unlock()
	if err := recoverTransaction(root); err != nil {
		return err
	}
	m, err := loadManifest(root)
	if err != nil {
		return err
	}
	var problems []string
	seen := make(map[string]bool, len(m.Files))
	for rel, expected := range m.Files {
		seen[rel] = true
		path := filepath.Join(root, filepath.FromSlash(rel))
		actual, err := hashFile(path)
		if err != nil {
			problems = append(problems, rel+": missing/unreadable")
			continue
		}
		if actual != expected {
			problems = append(problems, rel+": content mismatch")
		}
	}
	err = filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		base := filepath.Base(path)
		if base == manifestName || base == manifestName+".tmp" || base == ".svn-lite.lock" || strings.HasPrefix(base, ".svn-lite-tmp-") {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			problems = append(problems, filepath.ToSlash(rel)+": unexpected symlink")
			return nil
		}
		if info.Mode().IsRegular() && !seen[filepath.ToSlash(rel)] {
			problems = append(problems, filepath.ToSlash(rel)+": unexpected file")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		for _, p := range problems {
			fmt.Println("MISMATCH:", p)
		}
		return fmt.Errorf("%d file(s) failed verification", len(problems))
	}
	fmt.Printf("Verification OK: %d files, revision %d\n", len(m.Files), m.Revision)
	return nil
}

func Changes(ctx context.Context, repository string, from, to int64) error {
	changes, err := getChanges(ctx, repository, from, to)
	if err != nil {
		return err
	}
	for _, c := range changes {
		fmt.Printf("%-9s %-5s %s\n", c.Item, c.Kind, c.Rel)
	}
	fmt.Printf("%d changed paths\n", len(changes))
	return nil
}
