package app

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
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
	m := &Manifest{Version: 1, Repository: repository, Revision: revision, LastSync: time.Now().UTC(), Inventory: "none"}
	if err := saveManifest(stage, m); err != nil {
		return err
	}
	if err := initLocalDB(stage, repository, revision); err != nil {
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
	m := &Manifest{Version: 1, Repository: repository, Revision: revision, LastSync: time.Now().UTC(), Inventory: "none"}
	if err := saveManifest(stage, m); err != nil {
		return err
	}
	if err := initLocalDB(stage, repository, revision); err != nil {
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
	return UpdateWithOptions(ctx, target, requested, UpdateOptions{})
}

func UpdateWithOptions(ctx context.Context, target string, requested int64, opts UpdateOptions) error {
	report := newProgressReporter(opts)
	report.log("update started: target=%s", target)
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	report.log("loading local manifest")
	m, err := loadManifest(root)
	if err != nil {
		return err
	}
	report.log("local state: revision=%d inventory=%s", m.Revision, m.Inventory)
	to := requested
	if to < 0 {
		report.log("querying remote HEAD: %s", m.Repository)
		to, err = remoteRevisionProgress(ctx, m.Repository, func() { report.log("remote HEAD query still running") })
		if err != nil {
			return err
		}
	}
	if to == m.Revision {
		report.log("already up to date at revision %d", to)
		fmt.Printf("Already at revision %d\n", to)
		return nil
	}
	if to < m.Revision {
		return fmt.Errorf("target revision %d is older than local revision %d; use reset", to, m.Revision)
	}
	report.log("acquiring local update lock")
	unlock, err := acquireLock(root)
	if err != nil {
		return err
	}
	defer unlock()
	report.log("local update lock acquired")
	report.log("checking for interrupted transaction recovery")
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
	report.log("creating SQLite-backed change queue for r%d:r%d", m.Revision, to)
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
	if err := initLocalDB(stage, m.Repository, to); err != nil {
		return err
	}
	report.log("streaming SVN diff into SQLite (no in-memory changed-path slice)")
	rawCount, err := prepareChangeDB(ctx, m.Repository, m.Revision, to, stage, report)
	if err != nil {
		return err
	}
	countDone := make(chan struct{})
	report.heartbeat("counting effective changed paths in SQLite", countDone)
	effectiveCount, err := effectiveChangeCount(stage)
	close(countDone)
	if err != nil {
		return err
	}
	report.log("change detection complete: %d raw paths, %d effective paths", rawCount, effectiveCount)
	if effectiveCount > 0 {
		report.log("download plan: %d effective paths; worker count=%d", effectiveCount, opts.Workers)
		mode := opts.DownloadMode
		if mode == "" {
			mode = "batch"
		}
		report.log("downloading changed content: mode=%s", mode)
		switch mode {
		case "batch":
			if err := downloadChangesBatchWC(ctx, m.Repository, to, stage, report); err != nil {
				return err
			}
		case "per-file":
			if err := downloadChangesFromDB(ctx, m.Repository, to, stage, opts.Workers, report); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported download mode %q (use batch or per-file)", mode)
		}
		report.log("download complete; applying changes in batches of %d", updateBatchSize)
		if err := applyChangesFromDB(root, stage, report); err != nil {
			if recoveryErr := recoverTransaction(root); recoveryErr != nil {
				return fmt.Errorf("apply failed: %v; recovery failed: %w", err, recoveryErr)
			}
			return err
		}
	} else {
		report.log("no file changes in requested revision range")
	}
	// Keep updates O(changed files), not O(total files). A full SHA-256
	// inventory is opt-in because it is expensive for very large trees.
	report.log("filesystem changes applied; updating revision metadata")
	nextInventory := m.Inventory
	if effectiveCount > 0 {
		nextInventory = "none"
	}
	newManifest := &Manifest{
		Version: 1, Repository: m.Repository, Revision: to,
		LastSync: time.Now().UTC(), Inventory: nextInventory,
	}
	if err := saveManifest(root, newManifest); err != nil {
		if recoveryErr := recoverTransaction(root); recoveryErr != nil {
			return fmt.Errorf("%v; recovery failed: %w", err, recoveryErr)
		}
		return err
	}
	if effectiveCount > 0 {
		if err := markInventoryNone(root, m.Repository, to); err != nil {
			if recoveryErr := recoverTransaction(root); recoveryErr != nil {
				return fmt.Errorf("invalidate file index: %v; recovery failed: %w", err, recoveryErr)
			}
			return err
		}
	} else {
		if err := setDBMetadata(root, "revision", fmt.Sprint(to)); err != nil {
			return err
		}
		if err := setDBMetadata(root, "updated_at", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	if effectiveCount > 0 {
		if err := clearJournal(root); err != nil {
			if recoveryErr := recoverTransaction(root); recoveryErr != nil {
				return fmt.Errorf("clear transaction journal: %v; recovery failed: %w", err, recoveryErr)
			}
			return err
		}
	}
	report.log("update committed successfully")
	fmt.Printf("Updated revision %d -> %d (%d changed paths)\n", m.Revision, to, rawCount)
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

func Verify(ctx context.Context, target string, workers int, progressEvery time.Duration) error {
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
	return verifyIndexed(ctx, root, workers, progressEvery)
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
