// Package reviewbranch implements the "review-branch" command.
// It creates a new local tracking branch off a deploy branch, blocking
// creation off master/main in repos where that is protected.
package reviewbranch

import (
	"context"
	"fmt"

	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	"github.com/StevenACoffman/olc/pkg/config"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// Config holds the configuration for the review-branch command.
type Config struct {
	*root.Config
	Parent  string
	Flags   *ff.FlagSet
	Command *ff.Command
}

// New creates and registers the review-branch command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("review-branch").SetParent(parent.Flags)
	cfg.Flags.StringVar(
		&cfg.Parent,
		0,
		"parent",
		"",
		"deploy branch to base off (default: second positional arg, then branch.review-parent-default git config, then current branch)",
	)
	cfg.Command = &ff.Command{
		Name:      "review-branch",
		Usage:     "olc review-branch <branch-name> [parent] [FLAGS]",
		ShortHelp: "create a new local review branch off a deploy branch",
		LongHelp: `Review-branch creates a new local tracking branch for use with GitHub-style deploys.

All review branches should be based off a deploy branch, not master/main.
Use 'olc deploy-branch' to create the deploy branch first.

The parent is resolved in this order:
  1. --parent flag
  2. Second positional argument  (git review-branch <name> <parent>)
  3. branch.review-parent-default git config
  4. Current branch (no switch)

Steps:
  1. Validate the branch name; error if it already exists locally
  2. Check for uncommitted changes (warns before switching)
  3. Switch to the resolved parent branch
  4. Block creation off master when:
       • kaclone.protect-master = true in git config, OR
       • any remote URL contains Khan/webapp
  5. Create the new local branch (git checkout --track -b <name>)

To set a persistent default parent branch:
  git config branch.review-parent-default <deploy-branch-name>`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(
			"branch name required\n\nUsage: olc review-branch <branch-name> [parent] [FLAGS]",
		)
	}
	name := args[0]

	if err := gitpkg.ValidateBranchName(name); err != nil {
		return err
	}

	// Fail early if the target branch already exists locally.
	if err := gitpkg.EnsureLocalBranchAbsent(name); err != nil {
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

	// Resolve parent: --parent flag → second positional arg → git config → current branch.
	parent := cfg.Parent
	if parent == "" && len(args) >= 2 {
		parent = args[1]
	}
	if parent == "" {
		if v, err := config.Get("branch.review-parent-default"); err == nil && v != "" {
			parent = v
		}
	}

	// Switch to the parent branch if one was resolved.
	if parent != "" {
		current, err := gitpkg.CurrentBranch()
		if err != nil {
			return errors.Wrap(err, "reading current branch")
		}
		if current != parent {
			fmt.Fprintln(cfg.Stdout, tui.Info("Switching to "+tui.Bold(parent)+"…"))
			// Use checkout rather than requiring a pre-existing local branch:
			// git checkout <parent> will create a local tracking branch from
			// origin/<parent> automatically if the local branch doesn't exist yet.
			if err := gitpkg.Checkout(ctx, parent); err != nil {
				return errors.Wrapf(err, "checking out parent branch %q\n"+
					"  Run 'olc deploy-branch %s' to create it first", parent, parent)
			}
		}
	}

	// Block creation off master when protection is configured.
	if err := cfg.checkMasterProtection(ctx); err != nil {
		return err
	}

	// Show which branch the review branch will be based on.
	basedOn, _ := gitpkg.CurrentBranch()
	if basedOn != "" {
		fmt.Fprintf(cfg.Stdout, "Creating review branch %s off %s…\n",
			tui.Bold(name), tui.Subtle(basedOn))
	} else {
		fmt.Fprintf(cfg.Stdout, "Creating review branch %s…\n", tui.Bold(name))
	}

	// Create the review branch off HEAD (--track sets up remote tracking if a
	// matching origin/<name> branch already exists).
	if err := gitpkg.CreateTrackingBranch(ctx, name); err != nil {
		return errors.Wrap(err, "creating branch")
	}

	cfg.recordStackMetadata(ctx, name, basedOn)

	summary, _ := gitpkg.HeadSummary(ctx)
	fmt.Fprintln(cfg.Stdout, tui.Success("Created review branch "+name))
	if summary != "" {
		fmt.Fprintf(cfg.Stdout, "  HEAD: %s\n", tui.Subtle(summary))
	}
	return nil
}

// recordStackMetadata writes the stacked parent and fork point for a new branch
// so that olc pr can use it as the PR base and olc restack can detect squash-merged parents.
func (cfg *Config) recordStackMetadata(ctx context.Context, name, basedOn string) {
	if basedOn == "" {
		return
	}
	if err := gitpkg.SetStackParent(ctx, name, basedOn); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not record stack parent: "+err.Error()))
	}
	if sha, err := gitpkg.RevParse(ctx, basedOn); err == nil {
		if err := gitpkg.SetStackForkPoint(ctx, name, sha); err != nil {
			fmt.Fprintln(cfg.Stderr, tui.Warn("Could not record stack fork point: "+err.Error()))
		}
	}
}

// checkMasterProtection returns an error if the current branch is master and
// this repository has master-protection configured. Matches the original shell
// script which checks only "master" (not "main"). Two conditions trigger
// protection:
//   - kaclone.protect-master = true in git config
//   - any remote URL contains "Khan/webapp"
func (cfg *Config) checkMasterProtection(ctx context.Context) error {
	current, err := gitpkg.CurrentBranch()
	if err != nil {
		return nil //nolint:nilerr // can't determine branch — skip check rather than block
	}
	if current != "master" {
		return nil
	}

	protected := false
	if v, err := config.Get("kaclone.protect-master"); err == nil && v == "true" {
		protected = true
	}
	if !protected && gitpkg.RemoteURLContains(ctx, "Khan/webapp") {
		protected = true
	}

	if protected {
		return errors.New("FATAL: review branches must not be based off master\n\n" +
			"  All review branches should be based off a deploy branch.\n" +
			"  Switch to a deploy branch first:\n\n" +
			"    olc deploy-branch <name>\n\n" +
			"  Then re-run with --parent <deploy-branch>",
		)
	}
	return nil
}
