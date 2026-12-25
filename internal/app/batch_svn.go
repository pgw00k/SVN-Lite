package app

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// downloadChangesBatchWC uses one sparse temporary working copy and one
// `svn update --targets` invocation for the entire change set. SVN itself
// reuses the repository session and performs its native delta transfer.
func downloadChangesBatchWC(ctx context.Context, repository string, revision int64, stage string, report *progressReporter) error {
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
		report.log("batch SVN download: no paths")
		return nil
	}

	wc := filepath.Join(stage, "sparse-wc")
	if err := os.RemoveAll(wc); err != nil {
		return err
	}
	report.log("creating sparse SVN working copy at revision %d (depth=empty)", revision)
	if err := runSVNStream(ctx, []string{"checkout", "--ignore-externals", "--depth", "empty", "-r", fmt.Sprint(revision), repository, wc}, report, "sparse checkout", nil); err != nil {
		return err
	}

	targetsPath := filepath.Join(stage, "svn-targets.txt")
	targets, err := os.Create(targetsPath)
	if err != nil {
		return err
	}
	rows, err := l.db.Query(effectiveChangesPageSQL)
	if err != nil {
		targets.Close()
		return err
	}
	var targetCount int64
	for rows.Next() {
		var ch Change
		if err := rows.Scan(&ch.Rel, &ch.Item, &ch.Kind); err != nil {
			rows.Close()
			targets.Close()
			return err
		}
		if ch.Item == "deleted" || ch.Kind == "dir" && ch.Item == "modified" {
			continue
		}
		if ch.Kind != "file" && ch.Kind != "dir" {
			rows.Close()
			targets.Close()
			return fmt.Errorf("unsupported SVN node kind %q for %s", ch.Kind, ch.Rel)
		}
		rel := filepath.ToSlash(ch.Rel)
		if strings.ContainsAny(rel, "\r\n") {
			rows.Close()
			targets.Close()
			return fmt.Errorf("path contains newline and cannot be represented in SVN --targets file: %q", ch.Rel)
		}
		if _, err := io.WriteString(targets, rel+"\n"); err != nil {
			rows.Close()
			targets.Close()
			return err
		}
		targetCount++
		if report.enabled && targetCount%50000 == 0 {
			report.log("prepared SVN targets: %d", targetCount)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		targets.Close()
		return err
	}
	rows.Close()
	if err := targets.Sync(); err != nil {
		targets.Close()
		return err
	}
	if err := targets.Close(); err != nil {
		return err
	}
	report.log("prepared one SVN targets file containing %d paths", targetCount)

	if targetCount > 0 {
		report.log("starting one batched SVN update process for %d paths", targetCount)
		if err := runSVNStreamDir(ctx, wc, []string{"update", "--ignore-externals", "--parents", "--depth", "infinity", "-r", fmt.Sprint(revision), "--targets", targetsPath}, report, "batched svn update", nil); err != nil {
			return err
		}
	}

	// Copy the now-updated sparse working-copy entries into the transaction
	// staging tree. Stream the SQLite cursor; do not materialize all paths.
	rows, err = l.db.Query(effectiveChangesPageSQL)
	if err != nil {
		return err
	}
	defer rows.Close()
	var processed, staged int64
	lastLog := time.Now()
	for rows.Next() {
		var ch Change
		if err := rows.Scan(&ch.Rel, &ch.Item, &ch.Kind); err != nil {
			return err
		}
		processed++
		if ch.Item != "deleted" && !(ch.Kind == "dir" && ch.Item == "modified") {
			src := filepath.Join(wc, filepath.FromSlash(ch.Rel))
			dst := filepath.Join(stage, "downloads", filepath.FromSlash(ch.Rel))
			if err := moveTreeEntry(src, dst); err != nil {
				return fmt.Errorf("stage updated path %s: %w", ch.Rel, err)
			}
			staged++
		}
		if report.enabled && time.Since(lastLog) >= report.interval {
			report.log("staging updated paths: %d/%d processed, %d copied", processed, total, staged)
			lastLog = time.Now()
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	report.log("batch SVN download complete: %d paths processed, %d entries staged", processed, staged)
	return nil
}

func runSVNStream(ctx context.Context, args []string, report *progressReporter, label string, onLine func(string)) error {
	return runSVNStreamDir(ctx, "", args, report, label, onLine)
}

func runSVNStreamDir(ctx context.Context, dir string, args []string, report *progressReporter, label string, onLine func(string)) error {
	full := append([]string{"--non-interactive"}, args...)
	cmd := exec.CommandContext(ctx, "svn", full...)
	if dir != "" {
		cmd.Dir = dir
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	if err := cmd.Start(); err != nil {
		return err
	}
	stderrDone := make(chan struct{})
	go func() { defer close(stderrDone); b, _ := io.ReadAll(stderrPipe); stderr.Write(b) }()
	heartbeatDone := make(chan struct{})
	var lineCount atomic.Int64
	if report.enabled {
		go func() {
			ticker := time.NewTicker(report.interval)
			defer ticker.Stop()
			for {
				select {
				case <-heartbeatDone:
					return
				case <-ticker.C:
					report.log("%s still running; stdout lines=%d", label, lineCount.Load())
				}
			}
		}()
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	last := time.Now()
	for scanner.Scan() {
		line := scanner.Text()
		n := lineCount.Add(1)
		if onLine != nil {
			onLine(line)
		}
		if report.enabled && time.Since(last) >= report.interval {
			report.log("%s: %d output lines; latest: %s", label, n, truncateLog(line, 160))
			last = time.Now()
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	close(heartbeatDone)
	<-stderrDone
	if scanErr != nil {
		return fmt.Errorf("%s output: %w", label, scanErr)
	}
	if waitErr != nil {
		return fmt.Errorf("%s failed: %w: %s", label, waitErr, strings.TrimSpace(stderr.String()))
	}
	report.log("%s finished (%d output lines)", label, lineCount.Load())
	return nil
}

func truncateLog(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

// moveTreeEntry moves staged SVN working-copy content into the transaction
// download area. Both live under the same staging directory/filesystem, so
// rename avoids copying hundreds of GB of changed file contents a second time.
func moveTreeEntry(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	return nil
}
