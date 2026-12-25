package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const updateBatchSize = 500

type streamedTask struct {
	change Change
	url    string
	target string
}

const effectiveChangesSQL = `SELECT COUNT(*) FROM pending_changes c
WHERE NOT (c.kind='dir' AND c.item='modified')
AND NOT EXISTS (SELECT 1 FROM pending_changes p
 WHERE p.kind='dir' AND p.item IN ('added','replaced','deleted')
 AND length(p.path)<length(c.path)
 AND substr(c.path,1,length(p.path)+1)=p.path||'/')`

const effectiveChangesPageSQL = `SELECT c.path,c.item,c.kind FROM pending_changes c
WHERE NOT (c.kind='dir' AND c.item='modified')
AND NOT EXISTS (SELECT 1 FROM pending_changes p
 WHERE p.kind='dir' AND p.item IN ('added','replaced','deleted')
 AND length(p.path)<length(c.path)
 AND substr(c.path,1,length(p.path)+1)=p.path||'/')
ORDER BY c.path`

// prepareChangeDB streams svn diff XML directly into SQLite. Memory usage is
// bounded independently of the number of changed paths.
func prepareChangeDB(ctx context.Context, repository string, from, to int64, stage string, report *progressReporter) (int64, error) {
	local, err := openLocalDB(stage)
	if err != nil {
		return 0, err
	}
	defer local.close()
	tx, err := local.db.Begin()
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM pending_changes; DELETE FROM txn_entries`); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	stmt, err := tx.Prepare(`INSERT INTO pending_changes(path,item,kind) VALUES(?,?,?) ON CONFLICT(path) DO UPDATE SET item=excluded.item,kind=excluded.kind`)
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	var stored int64
	var lastLog time.Time
	diffDone := make(chan struct{})
	report.heartbeat("svn diff is running; waiting for/reading repository change data", diffDone)
	count, streamErr := streamChangesProgress(ctx, repository, from, to, func(n int64) {
		report.log("SVN diff parsed %d paths", n)
	}, func(ch Change) error {
		if _, err := stmt.Exec(ch.Rel, ch.Item, ch.Kind); err != nil {
			return err
		}
		stored++
		if time.Since(lastLog) >= 5*time.Second {
			report.log("stored %d changed paths in SQLite", stored)
			lastLog = time.Now()
		}
		return nil
	})
	close(diffDone)
	_ = stmt.Close()
	if streamErr != nil {
		_ = tx.Rollback()
		return count, streamErr
	}
	if err := tx.Commit(); err != nil {
		return count, err
	}
	return count, nil
}

func effectiveChangeCount(stage string) (int64, error) {
	l, err := openLocalDB(stage)
	if err != nil {
		return 0, err
	}
	defer l.close()
	var n int64
	err = l.db.QueryRow(effectiveChangesSQL).Scan(&n)
	return n, err
}

// downloadChangesFromDB uses a bounded worker queue and never materializes the
// complete change list or operation list in Go memory.
func downloadChangesFromDB(ctx context.Context, repository string, revision int64, stage string, workers int, report *progressReporter) error {
	l, err := openLocalDB(stage)
	if err != nil {
		return err
	}
	defer l.close()
	var total int64
	if err := l.db.QueryRow(effectiveChangesSQL).Scan(&total); err != nil {
		return err
	}
	if total == 0 {
		report.log("download phase: no file downloads required")
		return nil
	}
	rows, err := l.db.Query(effectiveChangesPageSQL)
	if err != nil {
		return err
	}
	if workers <= 0 {
		workers = defaultWorkers
	}
	if workers > 64 {
		workers = 64
	}
	if workers > runtime.NumCPU()*2 {
		workers = runtime.NumCPU() * 2
	}
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan streamedTask, workers*4)
	errCh := make(chan error, 1)
	var wg sync.WaitGroup
	var done atomic.Int64
	progressDone := make(chan struct{})
	if report.enabled {
		go func() {
			ticker := time.NewTicker(report.interval)
			defer ticker.Stop()
			for {
				select {
				case <-progressDone:
					return
				case <-ticker.C:
					report.log("download progress: %d/%d paths", done.Load(), total)
				}
			}
		}()
	}
	worker := func() {
		defer wg.Done()
		for task := range jobs {
			if workCtx.Err() != nil {
				return
			}
			var e error
			if task.change.Item == "deleted" {
				done.Add(1)
				continue
			}
			if task.change.Kind == "dir" && task.change.Item == "modified" {
				done.Add(1)
				continue
			}
			if task.change.Kind == "dir" {
				e = export(workCtx, task.url, revision, task.target)
			} else if task.change.Kind == "file" {
				e = catTo(workCtx, task.url, revision, task.target)
			} else {
				e = fmt.Errorf("unsupported SVN node kind %q", task.change.Kind)
			}
			if e != nil {
				select {
				case errCh <- fmt.Errorf("download %s: %w", task.change.Rel, e):
				default:
				}
				cancel()
				return
			}
			done.Add(1)
		}
	}
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go worker()
	}
	var sendErr error
	for rows.Next() {
		var ch Change
		if err := rows.Scan(&ch.Rel, &ch.Item, &ch.Kind); err != nil {
			sendErr = err
			break
		}
		if workCtx.Err() != nil {
			sendErr = workCtx.Err()
			break
		}
		var dest string
		if ch.Item != "deleted" && !(ch.Kind == "dir" && ch.Item == "modified") {
			dest = filepath.Join(stage, "downloads", filepath.FromSlash(ch.Rel))
			if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
				sendErr = err
				break
			}
		}
		task := streamedTask{change: ch, url: repositoryURL(repository, ch.Rel), target: dest}
		select {
		case jobs <- task:
		case <-workCtx.Done():
			sendErr = workCtx.Err()
		}
		if sendErr != nil {
			break
		}
	}
	if err := rows.Err(); err != nil && sendErr == nil {
		sendErr = err
	}
	_ = rows.Close()
	close(jobs)
	wg.Wait()
	close(progressDone)
	select {
	case e := <-errCh:
		return e
	default:
	}
	if sendErr != nil {
		return sendErr
	}
	if err := workCtx.Err(); err != nil {
		return err
	}
	report.log("download phase complete: %d/%d paths", done.Load(), total)
	return nil
}

// applyChangesFromDB journals each bounded batch in SQLite before touching the
// target tree. A process crash can therefore recover without a giant JSON list.
func applyChangesFromDB(root, stage string, report *progressReporter) error {
	l, err := openLocalDB(stage)
	if err != nil {
		return err
	}
	defer l.close()
	var count int64
	if err := l.db.QueryRow(effectiveChangesSQL).Scan(&count); err != nil {
		return err
	}
	backupRoot := filepath.Join(stage, "backup")
	if err := os.MkdirAll(backupRoot, 0755); err != nil {
		return err
	}
	journal := transactionJournal{Version: 2, Stage: filepath.Base(stage)}
	if err := writeJournal(root, journal); err != nil {
		return err
	}
	lastPath := ""
	var applied int64
	for applied < count {
		rows, err := l.db.Query(`SELECT c.path,c.item,c.kind FROM pending_changes c
WHERE c.path > ? AND NOT (c.kind='dir' AND c.item='modified')
AND NOT EXISTS (SELECT 1 FROM pending_changes p
 WHERE p.kind='dir' AND p.item IN ('added','replaced','deleted')
 AND length(p.path)<length(c.path)
 AND substr(c.path,1,length(p.path)+1)=p.path||'/')
ORDER BY c.path LIMIT ?`, lastPath, updateBatchSize)
		if err != nil {
			return err
		}
		var batch []Change
		for rows.Next() {
			var ch Change
			if err := rows.Scan(&ch.Rel, &ch.Item, &ch.Kind); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, ch)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		if len(batch) == 0 {
			break
		}
		lastPath = batch[len(batch)-1].Rel
		if report.enabled {
			report.log("apply batch: preparing paths %d-%d of %d", applied+1, applied+int64(len(batch)), count)
		}
		tx, err := l.db.Begin()
		if err != nil {
			return err
		}
		for _, ch := range batch {
			dst := filepath.Join(root, filepath.FromSlash(ch.Rel))
			if err := ensureNoSymlinkParents(root, dst); err != nil {
				_ = tx.Rollback()
				return err
			}
			_, err = tx.Exec(`INSERT INTO txn_entries(path,existed) VALUES(?,?)`, ch.Rel, boolInt(pathExists(dst)))
			if err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		report.log("apply batch journal committed: %d paths", len(batch))
		for _, ch := range batch {
			dst := filepath.Join(root, filepath.FromSlash(ch.Rel))
			backup := filepath.Join(backupRoot, filepath.FromSlash(ch.Rel))
			if pathExists(dst) {
				if err := os.MkdirAll(filepath.Dir(backup), 0755); err != nil {
					return err
				}
				if err := os.Rename(dst, backup); err != nil {
					return err
				}
			}
			if ch.Item != "deleted" {
				src := filepath.Join(stage, "downloads", filepath.FromSlash(ch.Rel))
				if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
					return err
				}
				if err := os.Rename(src, dst); err != nil {
					return err
				}
			}
			applied++
			if report.enabled && (applied%100 == 0 || applied == count) {
				report.log("apply progress: %d/%d paths applied", applied, count)
			}
		}
	}
	if applied != count {
		return fmt.Errorf("apply stopped early: applied %d of %d effective paths", applied, count)
	}
	report.log("apply phase complete: %d/%d paths", applied, count)
	return nil
}

func pathExists(path string) bool { _, err := os.Lstat(path); return err == nil }
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func recoverSQLiteTransaction(root string, j transactionJournal, stage string) error {
	l, err := openLocalDB(stage)
	if err != nil {
		return err
	}
	defer l.close()
	rows, err := l.db.Query(`SELECT path,existed FROM txn_entries ORDER BY seq DESC`)
	if err != nil {
		return err
	}
	backupRoot := filepath.Join(stage, "backup")
	for rows.Next() {
		var rel string
		var existed int
		if err := rows.Scan(&rel, &existed); err != nil {
			_ = rows.Close()
			return err
		}
		if err := validateRel(rel); err != nil {
			_ = rows.Close()
			return err
		}
		dst := filepath.Join(root, filepath.FromSlash(rel))
		if err := ensureNoSymlinkParents(root, dst); err != nil {
			_ = rows.Close()
			return err
		}
		backup := filepath.Join(backupRoot, filepath.FromSlash(rel))
		if existed != 0 {
			if pathExists(backup) {
				if err := os.RemoveAll(dst); err != nil {
					_ = rows.Close()
					return err
				}
				if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
					_ = rows.Close()
					return err
				}
				if err := os.Rename(backup, dst); err != nil {
					_ = rows.Close()
					return err
				}
			}
		} else if err := os.RemoveAll(dst); err != nil {
			_ = rows.Close()
			return err
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	l.close()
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
	} else {
		// Manifest absence is not expected for an SVN-Lite update transaction.
		return fmt.Errorf("old manifest missing from interrupted transaction")
	}
	if old, err := loadManifest(root); err == nil {
		if err := markInventoryNone(root, old.Repository, old.Revision); err != nil {
			return err
		}
	}
	if err := clearJournal(root); err != nil {
		return err
	}
	return os.RemoveAll(stage)
}
