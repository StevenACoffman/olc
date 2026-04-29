// Package dequeue implements the "dequeue" command.
// It removes a pull request from the GitHub merge queue, or disables
// auto-merge if the PR has it enabled but is not yet queued.
package dequeue

import (
	"context"
	"fmt"

	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	ghpkg "github.com/StevenACoffman/olc/pkg/github"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// Config holds the configuration for the dequeue command.
type Config struct {
	*root.Config
	PRNumber int
	Flags    *ff.FlagSet
	Command  *ff.Command
}

// New creates and registers the dequeue command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("dequeue").SetParent(parent.Flags)
	cfg.Flags.IntVar(&cfg.PRNumber, 0, "pr", 0, "PR number (default: open PR for current branch)")
	cfg.Command = &ff.Command{
		Name:      "dequeue",
		Usage:     "olc dequeue [FLAGS]",
		ShortHelp: "remove a pull request from the merge queue",
		LongHelp: `Dequeue removes the pull request for the current branch from the GitHub
merge queue, or disables auto-merge if the PR has it enabled but is not
yet in the queue.

The operation performed depends on the PR's current state:
  • In merge queue         → dequeuePullRequest (GraphQL mutation)
  • Auto-merge enabled     → disablePullRequestAutoMerge (GraphQL mutation)
  • Neither                → error: nothing to do`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, _ []string) error {
	restClient, gqlClient, err := ghpkg.NewClients(ctx)
	if err != nil {
		return err
	}
	owner, repo := restClient.Owner, restClient.Repo

	pr, err := restClient.ResolvePR(ctx, cfg.PRNumber)
	if err != nil {
		return err
	}
	prNumber := pr.GetNumber()

	tui.PrintPRHeader(cfg.Stdout, prNumber, pr.GetTitle(), pr.GetHTMLURL(),
		pr.GetHead().GetRef(), pr.GetBase().GetRef())

	status, err := gqlClient.GetPRMergeStatus(ctx, prNumber)
	if err != nil {
		return errors.Wrap(err, "fetching PR merge status")
	}

	// Require the base branch to have merge queue enabled.
	if !status.IsMergeQueueEnabled {
		return errors.Errorf(
			"base branch %q does not have a merge queue. "+
				"`olc dequeue` only applies to merge-queue pull requests.\n\n"+
				"  PR: %s",
			status.BaseRefName,
			tui.URL(ghpkg.PRURL(owner, repo, prNumber)),
		)
	}

	switch {
	case status.IsInMergeQueue:
		if !cfg.Confirm(
			fmt.Sprintf(
				"Remove PR %s from the merge queue and cancel the deploy?",
				tui.PRNum(prNumber),
			),
			true,
		) {
			return errors.New("aborted")
		}
		if err := gqlClient.DequeuePR(ctx, status.NodeID); err != nil {
			return errors.Wrap(err, "dequeuing PR")
		}
		fmt.Fprintln(cfg.Stdout, tui.Success(fmt.Sprintf(
			"PR %s removed from the merge queue.", tui.PRNum(prNumber),
		)))

	case status.AutoMergeEnabled:
		// Auto-merge is just a setting (the deploy hasn't started), so no confirmation needed.
		fmt.Fprintln(cfg.Stdout, tui.Info("Disabling auto-merge..."))
		if err := gqlClient.DisableAutoMerge(ctx, status.NodeID); err != nil {
			return errors.Wrap(err, "disabling auto-merge")
		}
		fmt.Fprintln(cfg.Stdout, tui.Success(fmt.Sprintf(
			"Auto-merge disabled on PR %s. Run `olc queue` to re-enable.", tui.PRNum(prNumber),
		)))

	default:
		return errors.Errorf(
			"PR %s is not in the merge queue and does not have auto-merge enabled — nothing to do.\n\n"+
				"  State:             %s\n"+
				"  MergeStateStatus:  %s",
			tui.PRNum(prNumber),
			status.State,
			status.MergeStateStatus,
		)
	}

	return nil
}
