// Package deploybranch implements the "deploy-branch" command.
// It creates a remote deploy branch for use with GitHub-style deploys,
// or checks out an existing one if it already exists on origin.
package deploybranch

import (
	"context"
	"fmt"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	"github.com/StevenACoffman/olc/pkg/config"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// Config holds the configuration for the deploy-branch command.
type Config struct {
	*root.Config
	Parent  string
	NoFetch bool
	Flags   *ff.FlagSet
	Command *ff.Command
}

// New creates and registers the deploy-branch command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("deploy-branch").SetParent(parent.Flags)
	cfg.Flags.StringVar(&cfg.Parent, 0, "parent", "",
		"start point for a new branch (default: origin's default branch, e.g. origin/main)")
	cfg.Flags.BoolVar(&cfg.NoFetch, 0, "no-fetch",
		"skip 'git fetch origin' (use when remote refs are already current)")
	cfg.Command = &ff.Command{
		Name:      "deploy-branch",
		Usage:     "olc deploy-branch <branch-name> [FLAGS]",
		ShortHelp: "create a remote deploy branch for GitHub-style deploys",
		LongHelp: `Deploy-branch creates a remote deploy branch for use with GitHub-style deploys.

For GitHub-style deploys all work must branch off a deploy branch; use
olc review-branch to create a review branch based on a deploy branch.

If <branch-name> already exists on origin, the existing remote branch is
checked out locally and set to track it (with a warning). If it exists both
locally and on origin it is checked out and its upstream is updated.

Otherwise a new branch is created from the parent ref (without tracking) and
pushed to origin.

The parent defaults to the repository's default remote branch (origin/HEAD).
Override with --parent, e.g. --parent origin/release-2024 or --parent main
(bare branch names are resolved against origin automatically).`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("branch name required\n\nUsage: olc deploy-branch <branch-name> [FLAGS]")
	}
	deployBranch := args[0]

	// Validate branch name before touching git.
	if err := gitpkg.ValidateBranchName(deployBranch); err != nil {
		return err
	}

	olcCfg := config.Load()
	if err := cfg.ApplyFlagOverrides(olcCfg); err != nil {
		return err
	}

	// Guard against a dirty working tree before any branch switch.
	if err := gitpkg.GuardCleanWorkingTree(
		olcCfg.AbortOnDirtyGit,
		cfg.Yes,
		cfg.Stderr,
		tui.Warn("Working tree has uncommitted changes."),
		cfg.Confirm,
	); err != nil {
		return err
	}

	// Fetch unless the caller opted out.
	if !cfg.NoFetch {
		fmt.Fprintln(cfg.Stdout, tui.Info("Fetching origin…"))
		if err := gitpkg.Fetch(ctx, "origin"); err != nil {
			return errors.Wrap(err, "fetching origin")
		}
	}

	// Resolve the parent ref. A bare name like "main" is prefixed with "origin/".
	parent, err := cfg.resolveParent(ctx)
	if err != nil {
		return err
	}

	// Short-circuit: already on this branch.
	if current, err := gitpkg.CurrentBranch(); err == nil && current == deployBranch {
		fmt.Fprintf(cfg.Stdout, "%s\n", tui.Info("Already on branch "+tui.Bold(deployBranch)))
		return nil
	}

	if gitpkg.RemoteBranchExists(deployBranch) {
		return cfg.handleExisting(ctx, deployBranch)
	}
	return cfg.handleNew(ctx, deployBranch, parent)
}

// resolveParent returns the fully-qualified start-point ref to use.
// A bare name (e.g. "main") is treated as "origin/main". An explicit
// "origin/…" ref is used as-is. The empty string falls back to origin/HEAD.
func (cfg *Config) resolveParent(ctx context.Context) (string, error) {
	if cfg.Parent == "" {
		p, err := gitpkg.DefaultRemoteBranch(ctx)
		if err != nil {
			return "", errors.Wrap(err, "determining default remote branch\n\n"+
				"Set one explicitly with --parent, e.g. --parent origin/main")
		}
		return p, nil
	}

	// Already qualified (origin/foo or refs/…).
	if strings.Contains(cfg.Parent, "/") {
		return cfg.Parent, nil
	}

	// Bare branch name — assume the user means the remote copy.
	qualified := "origin/" + cfg.Parent
	fmt.Fprintf(cfg.Stdout, "%s\n",
		tui.Info("Treating --parent "+cfg.Parent+" as "+qualified))
	return qualified, nil
}

// handleExisting checks out a deploy branch that already exists on origin.
func (cfg *Config) handleExisting(ctx context.Context, name string) error {
	fmt.Fprintf(cfg.Stdout, "%s branch %s already exists on origin — checking it out\n",
		tui.Warn("WARNING:"), tui.Bold("origin/"+name))

	if gitpkg.LocalBranchExists(name) {
		// Local branch exists: just switch to it.
		if err := gitpkg.CheckoutExisting(ctx, name); err != nil {
			return errors.Wrapf(err, "checking out existing local branch %s", name)
		}
	} else {
		// Local branch absent: create a local copy from the remote tracking ref.
		if err := gitpkg.CreateBranchFrom(ctx, name, "origin/"+name); err != nil {
			return errors.Wrapf(err, "creating local branch %s from origin/%s", name, name)
		}
	}

	// Ensure upstream tracking is set (idempotent).
	if err := gitpkg.SetUpstreamTracking(ctx, name); err != nil {
		return errors.Wrapf(err, "setting upstream tracking for %s", name)
	}

	summary, _ := gitpkg.HeadSummary(ctx)
	fmt.Fprintf(cfg.Stdout, "%s\n",
		tui.Success("Checked out "+name+" → tracking origin/"+name))
	if summary != "" {
		fmt.Fprintf(cfg.Stdout, "  HEAD: %s\n", tui.Subtle(summary))
	}
	return nil
}

// handleNew creates and pushes a deploy branch that does not yet exist on origin.
func (cfg *Config) handleNew(ctx context.Context, name, parent string) error {
	fmt.Fprintf(cfg.Stdout, "Creating deploy branch %s from %s…\n",
		tui.Bold(name), tui.Subtle(parent))

	if err := gitpkg.CreateBranchFrom(ctx, name, parent); err != nil {
		return errors.Wrapf(err, "creating branch %s from %s", name, parent)
	}

	summary, _ := gitpkg.HeadSummary(ctx)

	if err := gitpkg.Push(ctx, name, true); err != nil {
		return errors.Wrap(err, "pushing deploy branch")
	}

	fmt.Fprintf(cfg.Stdout, "%s\n",
		tui.Success("Created and pushed "+name+" → tracking origin/"+name))
	if summary != "" {
		fmt.Fprintf(cfg.Stdout, "  HEAD: %s\n", tui.Subtle(summary))
	}
	return nil
}
