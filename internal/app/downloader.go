package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultWorkers = 8

type downloadTask struct {
	change Change
	url    string
	target string
}

func downloadChanges(ctx context.Context, repository string, revision int64, stage string, changes []Change, opts UpdateOptions, report *progressReporter) ([]applyOp, error) {
	var tasks []downloadTask
	var ops []applyOp
	report.log("preparing download plan from %d changed paths", len(changes))
	collapsed := collapseChangesProgress(changes, func(n int) {
		if n%10000 == 0 {
			report.log("normalizing changed paths: %d/%d", n, len(changes))
		}
	})
	report.log("download plan normalization complete: %d paths remain", len(collapsed))
	for i, ch := range collapsed {
		if ch.Item == "deleted" {
			ops = append(ops, applyOp{change: ch})
			continue
		}
		if ch.Kind != "file" && ch.Kind != "dir" {
			return nil, fmt.Errorf("unsupported SVN node kind %q for %s", ch.Kind, ch.Rel)
		}
		// A modified directory entry is normally a property-only change. SVN-Lite
		// does not materialize arbitrary directory properties, so child file
		// changes (if any) are handled independently.
		if ch.Kind == "dir" && ch.Item == "modified" {
			continue
		}
		dest := filepath.Join(stage, "downloads", filepath.FromSlash(ch.Rel))
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return nil, err
		}
		remote := repositoryURL(repository, ch.Rel)
		tasks = append(tasks, downloadTask{change: ch, url: remote, target: dest})
		ops = append(ops, applyOp{change: ch, staged: dest})
		if report.enabled && (i+1)%5000 == 0 {
			report.log("download plan prepared: %d/%d paths", i+1, len(collapsed))
		}
	}
	if len(tasks) == 0 {
		report.log("download phase: no file downloads required")
		return ops, nil
	}
	report.log("download plan ready: %d downloads, %d total operations", len(tasks), len(ops))
	workers := opts.Workers
	if workers <= 0 {
		workers = defaultWorkers
	}
	if workers > len(tasks) {
		workers = len(tasks)
	}
	if workers > runtime.NumCPU()*2 {
		workers = runtime.NumCPU() * 2
	}
	report.log("starting %d download workers", workers)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan downloadTask)
	errCh := make(chan error, 1)
	var wg sync.WaitGroup
	var completed atomic.Int64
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
					report.log("download progress: %d/%d files completed", completed.Load(), len(tasks))
				}
			}
		}()
	}
	worker := func() {
		defer wg.Done()
		for task := range jobs {
			if ctx.Err() != nil {
				return
			}
			var err error
			if task.change.Kind == "dir" {
				err = export(ctx, task.url, revision, task.target)
			} else {
				err = catTo(ctx, task.url, revision, task.target)
			}
			if err != nil {
				select {
				case errCh <- fmt.Errorf("download %s: %w", task.change.Rel, err):
					cancel()
				default:
				}
				return
			}
			n := completed.Add(1)
			if report.enabled && (n == int64(len(tasks)) || n%100 == 0) {
				report.log("download progress: %d/%d files completed", n, len(tasks))
			}
		}
	}
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go worker()
	}
feed:
	for _, task := range tasks {
		select {
		case jobs <- task:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	close(progressDone)
	select {
	case err := <-errCh:
		return nil, err
	default:
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	report.log("download phase complete: %d files downloaded", completed.Load())
	return ops, nil
}

// collapseChanges removes child entries covered by an added/replaced/deleted
// directory operation. SVN commonly reports both the directory and its children.
func collapseChanges(changes []Change) []Change {
	return collapseChangesProgress(changes, nil)
}

func collapseChangesProgress(changes []Change, progress func(int)) []Change {
	covered := make(map[string]bool)
	for i, ch := range changes {
		if progress != nil {
			progress(i + 1)
		}
		if ch.Kind == "dir" && (ch.Item == "added" || ch.Item == "replaced" || ch.Item == "deleted") {
			covered[ch.Rel] = true
		}
	}
	out := make([]Change, 0, len(changes))
	for i, ch := range changes {
		if progress != nil {
			progress(i + 1)
		}
		parent := filepath.ToSlash(filepath.Dir(filepath.FromSlash(ch.Rel)))
		skip := false
		for parent != "." && parent != "" {
			if covered[parent] {
				skip = true
				break
			}
			parent = filepath.ToSlash(filepath.Dir(filepath.FromSlash(parent)))
		}
		if !skip {
			out = append(out, ch)
		}
	}
	return out
}

func repositoryURL(repository, rel string) string {
	return strings.TrimSuffix(repository, "/") + "/" + escapeRepoPath(rel)
}
