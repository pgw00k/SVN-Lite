// 组织快照管理流程，按已固定的版本生成变更清单、分批应用并提交最终版本。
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
	return UpdateWithOptions(ctx, target, requested, UpdateOptions{DiffRetries: 10, FileRetries: 2})
}

func UpdateWithOptions(ctx context.Context, target string, requested int64, opts UpdateOptions) error {
	if opts.BatchSize == 0 {
		opts.BatchSize = MaxUpdateBatchSize
	}
	if opts.BatchSize < 1 || opts.BatchSize > MaxUpdateBatchSize {
		return fmt.Errorf("--batch-size must be between 1 and %d", MaxUpdateBatchSize)
	}
	if opts.DiffOnly && opts.Prefetch {
		return fmt.Errorf("--diff-only cannot be combined with --prefetch")
	}
	report := newProgressReporter(opts)
	report.log("update started: target=%s", target)
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	unlock, err := acquireLock(root)
	if err != nil {
		return err
	}
	defer unlock()
	// 只生成清单时不能触发可能改写工作目录文件的事务恢复。
	if opts.DiffOnly {
		if _, err := os.Lstat(filepath.Join(root, transactionName)); err == nil {
			return fmt.Errorf("interrupted apply transaction requires update without --diff-only")
		} else if !os.IsNotExist(err) {
			return err
		}
	} else if err := recoverTransaction(root); err != nil {
		return err
	}
	m, err := loadManifest(root)
	if err != nil {
		return err
	}
	report.log("local state: revision=%d inventory=%s", m.Revision, m.Inventory)

	activeStage, activeFrom, activeTo, hasActive, err := getActiveSession(root)
	if err != nil {
		return err
	}
	// Crash window: files and manifest were committed and the journal cleared,
	// but active-session metadata was not yet cleared.
	if hasActive && activeTo == m.Revision && activeFrom < activeTo {
		report.log("finishing cleanup of an already committed r%d:r%d session", activeFrom, activeTo)
		if filepath.Base(activeStage) != activeStage || !strings.HasPrefix(activeStage, ".svn-lite-tmp-") {
			return fmt.Errorf("invalid completed session stage %q", activeStage)
		}
		if m.Inventory == "none" {
			if err := markInventoryNone(root, m.Repository, m.Revision); err != nil {
				return err
			}
		} else {
			if err := setDBMetadata(root, "repository", m.Repository); err != nil {
				return err
			}
			if err := setDBMetadata(root, "revision", fmt.Sprint(m.Revision)); err != nil {
				return err
			}
		}
		if err := clearActiveSession(root); err != nil {
			return err
		}
		_ = os.RemoveAll(filepath.Join(root, activeStage))
		hasActive = false
	}
	to := requested
	if hasActive {
		if activeFrom != m.Revision {
			return fmt.Errorf("unfinished update session starts at r%d but local manifest is r%d", activeFrom, m.Revision)
		}
		if requested < 0 {
			to = activeTo
			report.log("resuming saved update target r%d", to)
		} else if requested != activeTo {
			return fmt.Errorf("unfinished update session targets r%d; resume with --revision %d or run discard-session", activeTo, activeTo)
		}
	} else if to < 0 {
		report.log("querying remote HEAD: %s", m.Repository)
		to, err = remoteRevisionProgress(ctx, m.Repository, func() { report.log("remote HEAD query still running") })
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

	var stage string
	if hasActive {
		if filepath.Base(activeStage) != activeStage || !strings.HasPrefix(activeStage, ".svn-lite-tmp-") {
			return fmt.Errorf("invalid active update stage %q", activeStage)
		}
		stage = filepath.Join(root, activeStage)
		if _, err := os.Stat(stage); err != nil {
			return fmt.Errorf("active update staging directory missing: %w", err)
		}
		report.log("reusing persistent update session %s", activeStage)
	} else {
		stageName := fmt.Sprintf(".svn-lite-tmp-r%d-r%d", m.Revision, to)
		stage = filepath.Join(root, stageName)
		if _, err := os.Lstat(stage); err == nil {
			return fmt.Errorf("orphan staging directory exists: %s; inspect it before retrying", stage)
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := os.Mkdir(stage, 0700); err != nil {
			return err
		}
		if err := initLocalDB(stage, m.Repository, to); err != nil {
			_ = os.RemoveAll(stage)
			return err
		}
		oldManifest, err := os.ReadFile(filepath.Join(root, manifestName))
		if err != nil {
			_ = os.RemoveAll(stage)
			return err
		}
		if err := os.WriteFile(filepath.Join(stage, "old-manifest.json"), oldManifest, 0600); err != nil {
			_ = os.RemoveAll(stage)
			return err
		}
		if err := setActiveSession(root, stageName, m.Revision, to); err != nil {
			_ = os.RemoveAll(stage)
			return err
		}
		report.log("created resumable session for r%d:r%d", m.Revision, to)
	}
	success := false
	defer func() {
		if success {
			_ = os.RemoveAll(stage)
		}
	}()

	rawCount, err := prepareChangeDB(ctx, m.Repository, m.Revision, to, stage, report, opts)
	if err != nil {
		return err
	}
	effectiveCount, err := effectiveChangeCount(stage)
	if err != nil {
		return err
	}
	report.log("Diff ready: %d unique paths, %d effective operations", rawCount, effectiveCount)
	if opts.DiffOnly {
		fmt.Printf("Diff saved for r%d:r%d (%d effective operations). Run update to apply it.\n", m.Revision, to, effectiveCount)
		return nil
	}

	if effectiveCount > 0 {
		if err := syncChangesInBatches(ctx, root, m.Repository, to, stage, opts, report); err != nil {
			if recoveryErr := recoverTransaction(root); recoveryErr != nil {
				return fmt.Errorf("batch update failed: %v; recovery failed: %w", err, recoveryErr)
			}
			return err
		}
	}
	report.log("all file operations complete; committing Revision %d", to)
	nextInventory := m.Inventory
	if effectiveCount > 0 {
		nextInventory = "none"
	}
	newManifest := &Manifest{Version: 1, Repository: m.Repository, Revision: to, LastSync: time.Now().UTC(), Inventory: nextInventory}
	if err := saveManifest(root, newManifest); err != nil {
		if recoveryErr := recoverTransaction(root); recoveryErr != nil {
			return fmt.Errorf("%v; recovery failed: %w", err, recoveryErr)
		}
		return err
	}
	if effectiveCount > 0 {
		if err := markInventoryNone(root, m.Repository, to); err != nil {
			return err
		}
		if err := clearJournal(root); err != nil {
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
	if err := clearActiveSession(root); err != nil {
		return err
	}
	success = true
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
