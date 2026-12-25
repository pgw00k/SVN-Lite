package app

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type scanResult struct {
	rel    string
	info   os.FileInfo
	record FileRecord
	err    error
}

func ignoredIndexPath(rel string) bool {
	base := filepath.Base(rel)
	return rel == manifestName || base == databaseName || base == databaseName+"-wal" || base == databaseName+"-shm" ||
		base == ".svn-lite.lock" || base == transactionName || base == transactionName+".tmp" ||
		base == manifestName+".tmp" || base == manifestName+".bak" || strings.HasPrefix(base, ".svn-lite-tmp-")
}

func scanTree(ctx context.Context, root string, workers int, progressEvery time.Duration, consume func(scanResult) error) (int64, error) {
	if workers <= 0 {
		workers = runtime.NumCPU()
	}
	if workers > 64 {
		workers = 64
	}
	jobs := make(chan string, workers*4)
	results := make(chan scanResult, workers*4)
	var count atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for path := range jobs {
				rel, err := filepath.Rel(root, path)
				if err != nil {
					results <- scanResult{err: err}
					continue
				}
				info, err := os.Lstat(path)
				if err != nil {
					results <- scanResult{rel: filepath.ToSlash(rel), err: err}
					continue
				}
				if !info.Mode().IsRegular() {
					if info.Mode()&os.ModeSymlink != 0 {
						results <- scanResult{rel: filepath.ToSlash(rel), err: fmt.Errorf("symlink is not supported: %s", rel)}
					}
					continue
				}
				rec, err := hashFile(path)
				results <- scanResult{rel: filepath.ToSlash(rel), info: info, record: rec, err: err}
			}
		}()
	}
	walkDone := make(chan error, 1)
	go func() {
		defer close(jobs)
		walkDone <- filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if path == root {
				return nil
			}
			rel, e := filepath.Rel(root, path)
			if e != nil {
				return e
			}
			if ignoredIndexPath(rel) {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if info.IsDir() {
				return nil
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlink is not supported: %s", rel)
			}
			if info.Mode().IsRegular() {
				select {
				case jobs <- path:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})
	}()
	go func() { wg.Wait(); close(results) }()
	var total int64
	last := time.Now()
	for result := range results {
		if result.err != nil {
			return total, result.err
		}
		if result.info == nil {
			continue
		}
		if err := consume(result); err != nil {
			return total, err
		}
		total++
		if progressEvery <= 0 {
			progressEvery = 2 * time.Second
		}
		if time.Since(last) >= progressEvery {
			fmt.Printf("\rScanned and hashed %d files...", total)
			last = time.Now()
		}
	}
	if err := <-walkDone; err != nil {
		return total, err
	}
	count.Store(total)
	fmt.Printf("\rScanned and hashed %d files.\n", total)
	return count.Load(), nil
}

// Index explicitly performs a full directory walk and SHA-256 calculation.
// It is intentionally never called by adopt, checkout, or update.
func Index(ctx context.Context, target string, workers int, progressEvery time.Duration) error {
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
	l, err := openLocalDB(root)
	if err != nil {
		return err
	}
	defer l.close()
	tx, err := l.db.Begin()
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM files`); err != nil {
		tx.Rollback()
		return err
	}
	stmt, err := tx.Prepare(`INSERT INTO files(path,size,mtime_ns,sha256,mode) VALUES(?,?,?,?,?)
ON CONFLICT(path) DO UPDATE SET size=excluded.size,mtime_ns=excluded.mtime_ns,sha256=excluded.sha256,mode=excluded.mode`)
	if err != nil {
		tx.Rollback()
		return err
	}
	defer stmt.Close()
	start := time.Now()
	var indexed int64
	indexed, err = scanTree(ctx, root, workers, progressEvery, func(r scanResult) error {
		_, err := stmt.Exec(r.rel, r.record.Size, r.info.ModTime().UnixNano(), r.record.SHA256, int64(r.info.Mode()))
		return err
	})
	if err != nil {
		tx.Rollback()
		return err
	}
	for k, v := range map[string]string{
		"schema_version": "1", "repository": m.Repository, "revision": fmt.Sprint(m.Revision),
		"inventory": "full", "indexed_files": fmt.Sprint(indexed),
		"updated_at": time.Now().UTC().Format(time.RFC3339Nano),
	} {
		if _, err := tx.Exec(`INSERT INTO metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
			tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Printf("Index complete: %d files, %s elapsed. Database: %s\n", indexed, time.Since(start).Round(time.Second), filepath.Join(root, databaseName))
	return nil
}

// verifyIndexed performs an explicit full scan and compares each file with SQLite.
func verifyIndexed(ctx context.Context, root string, workers int, progressEvery time.Duration) error {
	l, err := openLocalDB(root)
	if err != nil {
		return err
	}
	defer l.close()
	var mode string
	if err := l.db.QueryRow(`SELECT value FROM metadata WHERE key='inventory'`).Scan(&mode); err != nil {
		return fmt.Errorf("SQLite inventory metadata missing; run index first: %w", err)
	}
	if mode != "full" {
		return fmt.Errorf("SQLite file index is not complete; run 'svn-lite index --target %s' first", root)
	}
	if _, err := l.db.Exec(`CREATE TEMP TABLE IF NOT EXISTS seen_paths(path TEXT PRIMARY KEY); DELETE FROM seen_paths`); err != nil {
		return err
	}
	var expectedCount int64
	if err := l.db.QueryRow(`SELECT COUNT(*) FROM files`).Scan(&expectedCount); err != nil {
		return err
	}
	var mismatches []string
	var mismatchCount int64
	addMismatch := func(message string) {
		mismatchCount++
		if len(mismatches) < 100 {
			mismatches = append(mismatches, message)
		}
	}
	_, err = scanTree(ctx, root, workers, progressEvery, func(r scanResult) error {
		var want FileRecord
		qerr := l.db.QueryRow(`SELECT size,sha256 FROM files WHERE path=?`, r.rel).Scan(&want.Size, &want.SHA256)
		if qerr == sql.ErrNoRows {
			addMismatch(r.rel + ": unexpected file")
		} else if qerr != nil {
			return qerr
		} else if want != r.record {
			addMismatch(r.rel + ": content/size mismatch")
		}
		_, err := l.db.Exec(`INSERT OR IGNORE INTO seen_paths(path) VALUES(?)`, r.rel)
		return err
	})
	if err != nil {
		return err
	}
	rows, err := l.db.Query(`SELECT f.path FROM files f LEFT JOIN seen_paths s ON s.path=f.path WHERE s.path IS NULL LIMIT 101`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			rows.Close()
			return err
		}
		addMismatch(path + ": missing file")
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	if mismatchCount > 0 {
		sort.Strings(mismatches)
		for _, item := range mismatches {
			fmt.Println("MISMATCH:", item)
		}
		if mismatchCount > int64(len(mismatches)) {
			fmt.Printf("... and %d more mismatches\\n", mismatchCount-int64(len(mismatches)))
		}
		return fmt.Errorf("verification failed: %d mismatch(es)", mismatchCount)
	}
	fmt.Printf("Verification OK: %d files match SQLite index\\n", expectedCount)
	return nil
}
