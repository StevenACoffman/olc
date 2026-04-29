// Package queue implements the "queue" command.
// It enables auto-merge (squash) on an open pull request, adding it to the
// GitHub merge queue once all required checks pass.
package queue

import (
	"context"
	"fmt"

	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"
	"github.com/shurcooL/githubv4"

	"github.com/StevenACoffman/olc/cmd/root"
	ghpkg "github.com/StevenACoffman/olc/pkg/github"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// Config holds the configuration for the queue command.
type Config struct {
	*root.Config
	PRNumber int
	Force    bool
	Flags    *ff.FlagSet
	Command  *ff.Command
}

// New creates and registers the queue command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("queue").SetParent(parent.Flags)
	cfg.Flags.IntVar(&cfg.PRNumber, 0, "pr", 0, "PR number (default: open PR for current branch)")
	cfg.Flags.BoolVar(
		&cfg.Force,
		'f',
		"force",
		"skip the \"Queue anyway?\" confirmation when the base branch is in the merge queue",
	)
	cfg.Command = &ff.Command{
		Name:      "queue",
		Usage:     "olc queue [FLAGS]",
		ShortHelp: "enable auto-merge to add a pull request to the merge queue",
		LongHelp: `Queue enables squash auto-merge on the pull request for the current branch.

Once all required status checks pass, GitHub will automatically squash-merge
the PR via the repository's merge queue.

Use 'olc dequeue' to cancel a queued PR.`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

//nolint:funlen // sequential guard checks; splitting would not improve clarity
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

	// Guard conditions.
	if status.Merged {
		return errors.Errorf("PR %s is already merged", tui.PRNum(prNumber))
	}
	if status.State != githubv4.PullRequestStateOpen {
		return errors.Errorf("PR %s is not open (state: %s)", tui.PRNum(prNumber), status.State)
	}
	if status.IsDraft {
		return errors.Errorf(
			"PR %s is a draft — mark it ready for review before queuing", tui.PRNum(prNumber),
		)
	}
	if status.IsInMergeQueue {
		fmt.Fprintf(cfg.Stdout, "%s\n",
			tui.Info(fmt.Sprintf("PR %s is already in the merge queue.", tui.PRNum(prNumber))))
		fmt.Fprintf(cfg.Stdout, "  %s\n", tui.URL(ghpkg.PRURL(owner, repo, prNumber)))
		return nil
	}
	if status.AutoMergeEnabled {
		fmt.Fprintf(cfg.Stdout, "%s\n",
			tui.Info(fmt.Sprintf("Auto-merge is already enabled on PR %s.", tui.PRNum(prNumber))))
		fmt.Fprintf(cfg.Stdout, "  %s\n", tui.URL(ghpkg.PRURL(owner, repo, prNumber)))
		return nil
	}

	// Warn when merge state signals a problem.
	switch status.MergeStateStatus {
	case githubv4.MergeStateStatusDirty:
		return errors.Errorf(
			"PR %s has merge conflicts that must be resolved first", tui.PRNum(prNumber),
		)
	case githubv4.MergeStateStatusBlocked:
		if status.BaseInMergeQueue {
			fmt.Fprintln(cfg.Stdout, tui.Warn(
				"Base branch is currently in the merge queue. "+
					"You must wait until it finishes before queueing this PR.",
			))
			if !cfg.Force && !cfg.Confirm("Queue anyway?", false) {
				return errors.New("aborted")
			}
		}
	}

	if !cfg.Confirm(
		fmt.Sprintf(
			"Enable auto-merge on PR %s to add it to the merge queue?",
			tui.PRNum(prNumber),
		),
		true,
	) {
		return errors.New("aborted")
	}

	if err := gqlClient.EnableAutoMerge(ctx, status.NodeID); err != nil {
		return errors.Wrap(err, "enabling auto-merge")
	}

	fmt.Fprintln(cfg.Stdout, tui.Success(fmt.Sprintf(
		"Auto-merge enabled on PR %s. It will be merged once all checks pass.",
		tui.PRNum(prNumber),
	)))
	fmt.Fprintf(cfg.Stdout, "  %s\n", tui.URL(ghpkg.PRURL(owner, repo, prNumber)))
	return nil
}
