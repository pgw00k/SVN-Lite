// SVN-Lite 命令入口，负责参数解析和中断信号传递。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"svn-lite/internal/app"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:]); err != nil && err != flag.ErrHelp {
		fmt.Fprintln(os.Stderr, "svn-lite:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		usage()
		return fmt.Errorf("missing command")
	}
	switch args[0] {
	case "checkout":
		fs := flag.NewFlagSet("checkout", flag.ContinueOnError)
		url := fs.String("url", "", "SVN repository URL")
		rev := fs.Int64("revision", -1, "revision (default: HEAD)")
		target := fs.String("target", ".", "target directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *url == "" {
			return fmt.Errorf("--url is required")
		}
		return app.Checkout(ctx, *url, *rev, *target)
	case "migrate-wc":
		fs := flag.NewFlagSet("migrate-wc", flag.ContinueOnError)
		target := fs.String("target", ".", "existing SVN working-copy root")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return app.MigrateWorkingCopy(ctx, *target)
	case "adopt":
		fs := flag.NewFlagSet("adopt", flag.ContinueOnError)
		target := fs.String("target", ".", "existing local directory")
		url := fs.String("url", "", "SVN repository URL represented by this directory")
		rev := fs.Int64("revision", -1, "revision represented by this directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *url == "" || *rev < 0 {
			return fmt.Errorf("--url and --revision are required")
		}
		return app.Adopt(ctx, *target, *url, *rev)
	case "set-url":
		fs := flag.NewFlagSet("set-url", flag.ContinueOnError)
		target := fs.String("target", ".", "managed directory")
		url := fs.String("url", "", "new SVN repository URL")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *url == "" {
			return fmt.Errorf("--url is required")
		}
		return app.SetURL(ctx, *target, *url)
	case "set-revision":
		fs := flag.NewFlagSet("set-revision", flag.ContinueOnError)
		target := fs.String("target", ".", "managed directory")
		rev := fs.Int64("revision", -1, "revision to declare as current")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *rev < 0 {
			return fmt.Errorf("--revision is required")
		}
		return app.SetRevision(ctx, *target, *rev)
	case "update":
		fs := flag.NewFlagSet("update", flag.ContinueOnError)
		target := fs.String("target", ".", "managed directory")
		rev := fs.Int64("revision", -1, "target revision (default: HEAD; resumes saved target if a session exists)")
		verbose := fs.Bool("verbose", false, "show detailed update progress")
		debug := fs.Bool("debug", false, "enable diagnostic progress output")
		workers := fs.Int("workers", 4, "parallel changed-file downloads")
		batchSize := fs.Int("batch-size", app.MaxUpdateBatchSize, "maximum effective paths per apply batch (one directory may contain many files)")
		interval := fs.Duration("progress-every", 5*time.Second, "progress reporting interval")
		retries := fs.Int("diff-retries", 10, "additional retries per unfinished Diff directory")
		idle := fs.Duration("diff-idle-timeout", app.DefaultDiffIdleTimeout, "timeout waiting for more SVN diff/list output")
		diffOnly := fs.Bool("diff-only", false, "save the complete change plan and stop before downloading or applying files")
		fileRetries := fs.Int("file-retries", 2, "additional retries for individual changed-file downloads")
		retryDelay := fs.Duration("retry-delay", 5*time.Second, "delay between Diff/file retries")
		prefetch := fs.Bool("prefetch", false, "download committed Diff checkpoints while the listing continues (uses more staging disk)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *batchSize < 1 || *batchSize > app.MaxUpdateBatchSize {
			return fmt.Errorf("--batch-size must be between 1 and %d", app.MaxUpdateBatchSize)
		}
		return app.UpdateWithOptions(ctx, *target, *rev, app.UpdateOptions{
			Verbose: *verbose || *debug, Workers: *workers, BatchSize: *batchSize,
			ProgressEvery: *interval,
			DiffOnly:      *diffOnly, DiffIdleTimeout: *idle,
			DiffRetries: *retries, FileRetries: *fileRetries, RetryDelay: *retryDelay, Prefetch: *prefetch,
		})
	case "failures":
		fs := flag.NewFlagSet("failures", flag.ContinueOnError)
		target := fs.String("target", ".", "managed directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return app.Failures(*target, os.Stdout)
	case "discard-session":
		fs := flag.NewFlagSet("discard-session", flag.ContinueOnError)
		target := fs.String("target", ".", "managed directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return app.DiscardSession(*target)
	case "info":
		fs := flag.NewFlagSet("info", flag.ContinueOnError)
		target := fs.String("target", ".", "checkout directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return app.Info(*target)
	case "remote-info":
		fs := flag.NewFlagSet("remote-info", flag.ContinueOnError)
		url := fs.String("url", "", "SVN repository URL")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *url == "" {
			return fmt.Errorf("--url is required")
		}
		return app.RemoteInfo(ctx, *url)
	case "index":
		fs := flag.NewFlagSet("index", flag.ContinueOnError)
		target := fs.String("target", ".", "managed directory")
		workers := fs.Int("workers", 8, "parallel hash workers")
		interval := fs.Duration("progress-every", 2*time.Second, "progress reporting interval")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return app.Index(ctx, *target, *workers, *interval)
	case "verify":
		fs := flag.NewFlagSet("verify", flag.ContinueOnError)
		target := fs.String("target", ".", "managed directory")
		workers := fs.Int("workers", 8, "parallel hash workers")
		interval := fs.Duration("progress-every", 2*time.Second, "progress reporting interval")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return app.Verify(ctx, *target, *workers, *interval)
	case "changes":
		fs := flag.NewFlagSet("changes", flag.ContinueOnError)
		url := fs.String("url", "", "SVN repository URL")
		from := fs.Int64("from", -1, "start revision")
		to := fs.Int64("to", -1, "end revision")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *url == "" || *from < 0 || *to < 0 {
			return fmt.Errorf("--url, --from and --to are required")
		}
		return app.Changes(ctx, *url, *from, *to)
	case "reset":
		fs := flag.NewFlagSet("reset", flag.ContinueOnError)
		url := fs.String("url", "", "SVN repository URL")
		rev := fs.Int64("revision", -1, "revision (default: HEAD)")
		target := fs.String("target", ".", "target directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *url == "" {
			return fmt.Errorf("--url is required")
		}
		return app.Reset(ctx, *url, *rev, *target)
	case "help", "-h", "--help":
		usage()
		return nil
	default:
		usage()
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func usage() {
	fmt.Println(`SVN-Lite - SVN snapshot and incremental synchronizer

Commands:
  index       --target DIR [--workers 8] [--progress-every 2s] (explicit full scan + SHA-256)
  migrate-wc  --target DIR (auto-detect and convert a clean SVN working copy)
  adopt       --target DIR --url URL --revision N
  set-url     --target DIR --url URL
  set-revision --target DIR --revision N
  checkout    --url URL [--revision N] [--target DIR]
  update      [--target DIR] [--revision N] [--debug] [--diff-only] [--diff-retries 10] [--diff-idle-timeout 2m]
              [--workers 4] [--batch-size 500] [--file-retries 2] [--retry-delay 5s] [--prefetch]
  failures    [--target DIR] (list unresolved downloads and apply errors)
  discard-session --target DIR (explicitly discard a saved incomplete update)
  info        [--target DIR]
  remote-info --url URL
  verify      [--target DIR]
  changes     --url URL --from N --to N
  reset       --url URL [--revision N] [--target DIR]`)
}
