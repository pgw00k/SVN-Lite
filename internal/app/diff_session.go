// 管理 Diff 检查点、瞬时故障退避和目录拆分，全部任务完成后才允许应用变更。
package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"
)

type DiffSource interface {
	Changes(context.Context, DiffJob, func(Change) error) error
	Directories(context.Context, DiffJob, func(string) error) error
}

type DiffSession struct {
	Store    DiffStore
	Source   DiffSource
	Report   *progressReporter
	Options  UpdateOptions
	Prefetch func() error
}

func diffRetryDelay(base time.Duration, retryNumber int) time.Duration {
	if base <= 0 {
		base = 5 * time.Second
	}
	const limit = time.Minute
	delay := min(base, limit)
	for i := 1; i < retryNumber && delay < limit; i++ {
		delay = min(delay*2, limit)
	}
	return delay
}

func prepareChangeDB(ctx context.Context, repository string, from, to int64, stage string, report *progressReporter, opts UpdateOptions) (int64, error) {
	local, err := openLocalDB(stage)
	if err != nil {
		return 0, err
	}
	defer local.close()
	session := DiffSession{
		Store:  DiffStore{DB: local.db},
		Source: SVNDiffSource{Repository: repository, From: from, To: to, IdleTimeout: opts.DiffIdleTimeout},
		Report: report, Options: opts,
	}
	downloader := BatchDownloader{Repository: repository, Revision: to, Stage: stage, Options: opts, Report: report}
	if opts.Prefetch {
		session.Prefetch = func() error {
			return downloader.Prefetch(ctx, local.db)
		}
	}
	count, err := session.Run(ctx, repository, from, to)
	if err != nil || runtime.GOOS != "windows" {
		return count, err
	}
	if err := session.Store.MarkCaseRenames(filepath.Dir(stage)); err != nil {
		return count, err
	}
	if err := downloader.ResolveDirectoryAliases(ctx, local.db, false); err != nil {
		return count, err
	}
	return session.Store.Count()
}

func (s DiffSession) Run(ctx context.Context, repository string, from, to int64) (int64, error) {
	complete, err := s.Store.Initialize(repository, from, to)
	if err != nil {
		return 0, err
	}
	if complete {
		s.Report.log("reusing completed Diff session r%d:r%d", from, to)
		return s.Store.Count()
	}
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		job, err := s.Store.Next()
		if err != nil {
			return 0, err
		}
		remaining, err := s.runJob(ctx, job, from, to)
		if err != nil {
			count, countErr := s.Store.Count()
			if countErr != nil {
				return 0, errors.Join(err, countErr)
			}
			return count, fmt.Errorf("Diff r%d:r%d stopped with %d unique paths saved: %w", from, to, count, err)
		}
		s.Report.log("Diff directory /%s complete; %d directories pending", job.Path, remaining)
		if remaining == 0 {
			return s.Store.Count()
		}
	}
}

// 重试预算属于当前目录。拆分本身不重置预算，只有该目录安全出队后才进入下一个任务。
func (s DiffSession) runJob(ctx context.Context, job DiffJob, from, to int64) (int64, error) {
	retries := max(0, s.Options.DiffRetries)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		depth := "recursive"
		if job.Shallow {
			depth = "immediates"
		}
		label := fmt.Sprintf("Diff r%d:r%d /%s (%s)", from, to, job.Path, depth)
		s.Report.log("%s attempt %d (retry limit %d)", label, attempt+1, retries)
		done := make(chan struct{})
		var parsed atomic.Int64
		s.Report.heartbeat(label, parsed.Load, done)
		err := s.readChanges(ctx, job, &parsed)
		var remaining int64
		if err == nil {
			remaining, err = s.Store.Complete(ctx, job, s.Source)
		}
		close(done)
		if err == nil {
			return remaining, nil
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		var failure *DiffStreamError
		if !errors.As(err, &failure) || !failure.IsRetryable() {
			return 0, fmt.Errorf("%s: %w", label, err)
		}
		s.Report.log("%s interrupted (exit=%d): %v", label, failure.ExitCode, err)
		if !job.Shallow {
			// 先持久化拆分决定。即使重试耗尽，下次启动也不会再次拉取整棵大树。
			if splitErr := s.Store.Split(job); splitErr != nil {
				return 0, splitErr
			}
			job.Shallow = true
			s.Report.log("splitting /%s into immediate changes and child directories", job.Path)
		}
		if attempt >= retries {
			return 0, fmt.Errorf("%s failed after %d attempts: %w", label, attempt+1, err)
		}
		delay := diffRetryDelay(s.Options.RetryDelay, attempt+1)
		s.Report.log("retrying /%s in %s", job.Path, delay)
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (s DiffSession) readChanges(ctx context.Context, job DiffJob, parsed *atomic.Int64) error {
	batch := make([]Change, 0, diffCommitEvery)
	flush := func() error {
		count, err := s.Store.Save(job, batch)
		if err != nil {
			return err
		}
		s.Report.log("Diff checkpoint /%s: %d parsed, %d unique paths saved", job.Path, parsed.Load(), count)
		batch = batch[:0]
		return nil
	}
	err := s.Source.Changes(ctx, job, func(ch Change) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch = append(batch, ch)
		parsed.Add(1)
		if len(batch) < diffCommitEvery {
			return nil
		}
		if err := flush(); err != nil {
			return err
		}
		if s.Prefetch != nil {
			if err := s.Prefetch(); err != nil {
				// 个别下载错误已在下载器内记录，此处只剩下取消或无法安全继续的故障。
				return fmt.Errorf("prefetch checkpoint: %w", err)
			}
		}
		return nil
	})
	// 截断时仅保存已完整解析的条目。目录仍在队列，绝不把部分结果当成完整清单。
	var failure *DiffStreamError
	if len(batch) > 0 && (err == nil || errors.As(err, &failure) && failure.IsRetryable()) {
		if saveErr := flush(); saveErr != nil {
			return saveErr
		}
	}
	return err
}
