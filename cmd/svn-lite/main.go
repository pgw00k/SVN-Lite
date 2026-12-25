package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"svn-lite/internal/app"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:]); err != nil {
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
	case "update":
		fs := flag.NewFlagSet("update", flag.ContinueOnError)
		target := fs.String("target", ".", "checkout directory")
		rev := fs.Int64("revision", -1, "target revision (default: HEAD)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return app.Update(ctx, *target, *rev)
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
	case "verify":
		fs := flag.NewFlagSet("verify", flag.ContinueOnError)
		target := fs.String("target", ".", "checkout directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return app.Verify(*target)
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
  checkout    --url URL [--revision N] [--target DIR]
  update      [--target DIR] [--revision N]
  info        [--target DIR]
  remote-info --url URL
  verify      [--target DIR]
  changes     --url URL --from N --to N
  reset       --url URL [--revision N] [--target DIR]`)
}
