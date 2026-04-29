// Package wti implements the "wti" (What's The Issue) command.
// It looks up a JIRA issue and prints a formatted summary.
package wti

import (
	"context"
	"fmt"

	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	"github.com/StevenACoffman/olc/pkg/config"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	jirapkg "github.com/StevenACoffman/olc/pkg/jira"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// Config holds the configuration for the wti command.
type Config struct {
	*root.Config
	Flags   *ff.FlagSet
	Command *ff.Command
}

// New creates and registers the wti command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("wti").SetParent(parent.Flags)
	cfg.Command = &ff.Command{
		Name:      "wti",
		Usage:     "olc wti [issue-key ...]",
		ShortHelp: "look up a JIRA issue",
		LongHelp: `Wti (What's The Issue?) fetches and displays a JIRA issue.

The issue key can be:
  PROJ-1234                            full key
  1234                                 bare number (requires ka.olc.preferredJiraProjectKey)
  https://.../browse/PROJ-1234         URL

Multiple keys can be given to display several issues.
If no key is given, the current branch name is searched for a JIRA key.`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, args []string) error {
	olcCfg := config.Load()

	var rawKeys []string
	if len(args) > 0 {
		rawKeys = args
	} else {
		branch, err := gitpkg.CurrentBranch()
		if err != nil {
			return errors.Wrap(err, "no issue key provided and couldn't read branch")
		}
		key := jirapkg.ParseFromBranchName(branch, olcCfg.WorkonPrefix)
		if key == "" {
			return errors.Errorf("no issue key provided and no JIRA key found in branch %q", branch)
		}
		fmt.Fprintln(cfg.Stdout, tui.Info("Parsed JIRA key from branch: "+key))
		rawKeys = []string{key}
	}

	wc, err := jirapkg.Connect()
	if err != nil {
		if errors.Is(err, jirapkg.ErrNotConfigured) {
			return errors.New(
				"JIRA not configured\n\nSet " + jirapkg.EnvAtlassianHost + ", " + jirapkg.EnvAtlassianUser + ", " + jirapkg.EnvAtlassianToken + " or create ~/.config/jira",
			)
		}
		return errors.Wrap(err, "JIRA client error")
	}

	var errs []error
	for _, raw := range rawKeys {
		key, err := jirapkg.NormalizeKey(raw, olcCfg.PreferredJiraProjectKey)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := jirapkg.DisplayIssue(ctx, cfg.Stdout, wc.Client, key); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
