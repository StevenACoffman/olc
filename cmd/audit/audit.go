// Package audit implements the "audit" command.
// It opens the GitHub pull-request search URL that shows PRs awaiting
// the current user's code review under the "audit" label.
package audit

import (
	"context"
	"fmt"

	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	ghpkg "github.com/StevenACoffman/olc/pkg/github"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// Config holds the configuration for the audit command.
type Config struct {
	*root.Config
	NoBrowse bool
	Flags    *ff.FlagSet
	Command  *ff.Command
}

// New creates and registers the audit command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("audit").SetParent(parent.Flags)
	cfg.Flags.BoolVar(&cfg.NoBrowse, 0, "no-browse", "print the URL instead of opening a browser")
	cfg.Command = &ff.Command{
		Name:      "audit",
		Usage:     "olc audit [FLAGS]",
		ShortHelp: "open GitHub to PRs awaiting your audit review",
		LongHelp: `Audit opens the GitHub search page listing pull requests that:
  • are closed (merged) with no review yet
  • have the "audit" label
  • request your review

Use --no-browse to print the URL without opening a browser.`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, _ []string) error {
	ghClient, err := ghpkg.NewFromRepo(ctx)
	if err != nil {
		return errors.Wrap(err, "GitHub auth")
	}

	login, err := ghClient.GetAuthenticatedUser(ctx)
	if err != nil {
		return errors.Wrap(err, "getting GitHub user")
	}

	url := ghpkg.AuditQueueURL(login)

	if cfg.NoBrowse {
		fmt.Fprintln(cfg.Stdout, tui.URL(url))
		return nil
	}

	fmt.Fprintln(cfg.Stdout, tui.Subtle("  "+url))
	fmt.Fprintln(cfg.Stdout)

	if !cfg.Confirm("Open default browser to view your pending audits?", true) {
		return nil
	}

	if err := tui.OpenBrowser(url); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not open browser: "+err.Error()))
		fmt.Fprintln(cfg.Stdout, tui.URL(url))
	}
	return nil
}
