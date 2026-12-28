// 分页读取有效路径，控制并发和暂存规模，并在每个文件完成时持久化下载状态。
package app

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 沿用原来的 500 路径上限，素材较大时可用 --batch-size 缩小单次应用规模。
const MaxUpdateBatchSize = 500

type BatchDownloader struct {
	Repository string
	Revision   int64
	Stage      string
	Options    UpdateOptions
	Report     *progressReporter
}

func (d BatchDownloader) Page(db *sql.DB, after string, prefetch bool) ([]stagedChange, error) {
	query := `SELECT c.path,c.item,c.kind,c.download_status` + effectiveChangesFromSQL + ` AND c.path>?`
	if prefetch {
		query += ` AND c.download_status='PENDING'`
	} else {
		query += ` AND c.download_status<>'APPLIED'`
	}
	rows, err := db.Query(query+` ORDER BY c.path LIMIT ?`, after, d.Options.BatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []stagedChange
	for rows.Next() {
		var entry stagedChange
		if err := rows.Scan(&entry.Rel, &entry.Item, &entry.Kind, &entry.Status); err != nil {
			return nil, err
		}
		batch = append(batch, entry)
	}
	return batch, rows.Err()
}

// 预下载只在显式开启后执行，不能应用尚未确定父目录覆盖关系的清单。
func (d BatchDownloader) Prefetch(ctx context.Context, db *sql.DB) error {
	after := ""
	for {
		batch, err := d.Page(db, after, true)
		if err != nil || len(batch) == 0 {
			return err
		}
		if err := d.Download(ctx, db, batch); err != nil {
			return err
		}
		after = batch[len(batch)-1].Rel
	}
}

func (d BatchDownloader) Download(ctx context.Context, db *sql.DB, batch []stagedChange) error {
	workers := d.Options.Workers
	if workers <= 0 {
		workers = 4
	}
	// 限制同时运行的 svn 子进程数量，避免弱网下大量连接互相干扰。
	workers = min(workers, 32, len(batch))
	type result struct {
		rel string
		err error
	}
	queue := make(chan Change, len(batch))
	for _, entry := range batch {
		if entry.Status == "STAGED" && (entry.Item == "deleted" || pathExists(d.destination(entry.Rel))) {
			continue
		}
		queue <- entry.Change
	}
	close(queue)
	total := len(queue)
	if total == 0 {
		return ctx.Err()
	}
	d.Report.log("downloading batch: %d pending, %d already staged", total, len(batch)-total)
	results := make(chan result, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ch := range queue {
				if ctx.Err() != nil {
					return
				}
				results <- result{ch.Rel, d.fetch(ctx, ch)}
			}
		}()
	}
	go func() { wg.Wait(); close(results) }()

	// 只有本协程写库。某个大文件等待重试时，已成功的文件也能立即留作下次复用。
	var batchErr error
	completed := 0
	ticker := time.NewTicker(d.Report.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			d.Report.log("batch download: %d/%d paths staged", completed, total)
		case item, ok := <-results:
			if !ok {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return batchErr
			}
			status, message := "STAGED", ""
			if item.err != nil {
				status, message = "PENDING", item.err.Error()
				if batchErr == nil {
					batchErr = fmt.Errorf("download %s: %w", item.rel, item.err)
				}
			}
			if _, err := db.Exec(`UPDATE pending_changes SET download_status=?,last_error=? WHERE path=?`, status, message, item.rel); err != nil {
				if batchErr == nil {
					batchErr = err
				}
			} else if item.err == nil {
				completed++
			}
		}
	}
}

func (d BatchDownloader) destination(rel string) string {
	return filepath.Join(d.Stage, "downloads", filepath.FromSlash(rel))
}

func (d BatchDownloader) fetch(ctx context.Context, ch Change) error {
	if ch.Item == "deleted" {
		return nil
	}
	if ch.Kind != "file" && ch.Kind != "dir" {
		return fmt.Errorf("unsupported SVN node kind %q", ch.Kind)
	}
	dest := d.destination(ch.Rel)
	// 独立目录避免 foo 的临时文件与仓库里真实的 foo.part 冲突。成功后同卷重命名。
	tmp := filepath.Join(d.Stage, "partial", filepath.FromSlash(ch.Rel))
	for _, path := range []string{dest, tmp} {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
	}
	remote := repositoryURL(d.Repository, ch.Rel)
	delay := d.Options.RetryDelay
	if delay <= 0 {
		delay = 5 * time.Second
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		if ch.Kind == "dir" {
			err = export(ctx, remote, d.Revision, tmp)
		} else {
			err = catTo(ctx, remote, d.Revision, tmp)
		}
		if err == nil {
			if err := os.RemoveAll(dest); err != nil {
				return err
			}
			return os.Rename(tmp, dest)
		}
		_ = os.RemoveAll(tmp)
		if attempt >= d.Options.FileRetries {
			return err
		}
		d.Report.log("retry download %s (%d/%d): %v", ch.Rel, attempt+1, d.Options.FileRetries, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}
