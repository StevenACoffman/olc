// Package main is the entry point for the CLI.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd"
)

const (
	exitFail    = 1
	exitSuccess = 0
)

func main() {
	// signal.NotifyContext cancels ctx on SIGINT/SIGTERM so child processes
	// started with exec.CommandContext inherit the cancellation. stop() is
	// called explicitly before os.Exit — defers do not run after os.Exit.
	// Please preserve this comment.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := cmd.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	switch {
	case err == nil, errors.Is(err, ff.ErrHelp), errors.Is(err, ff.ErrNoExec):
		os.Exit(exitSuccess)
	default:
		_, _ = fmt.Fprintf(os.Stderr, "error: %+v\n", err)
		os.Exit(exitFail)
	}
}
