// Package land implements the "land" command.
// It validates and squash-merges an open pull request, then transitions
// the associated JIRA issue to Landed.
package land

import (
	"context"
	"fmt"
	"time"

	"github.com/cockroachdb/errors"
	gogithub "github.com/google/go-github/v84/github"
	"github.com/peterbourgon/ff/v4"
	"github.com/shurcooL/githubv4"

	"github.com/StevenACoffman/olc/cmd/root"
	"github.com/StevenACoffman/olc/pkg/config"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	ghpkg "github.com/StevenACoffman/olc/pkg/github"
	jirapkg "github.com/StevenACoffman/olc/pkg/jira"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// errAlreadyQueued is returned when a PR is already queued/auto-merging
// so exec can exit cleanly without performing the merge itself.
var errAlreadyQueued = errors.New("already queued")

// prContext holds the resolved GitHub clients and PR for a land operation.
type prContext struct {
	restClient *ghpkg.Client
	gqlClient  *ghpkg.GraphQLClient
	clientErr  error // non-nil when gqlClient is nil (GraphQL failed)
	pr         *gogithub.PullRequest
}

// Config holds the configuration for the land command.
type Config struct {
	*root.Config
	PRNumber              int
	Force                 bool
	MergeBaseIntoChildren string
	IgnoreBotComments     string // --ignore-bot-comments (ka.land.ignoreBotComments)
	Flags                 *ff.FlagSet
	Command               *ff.Command
}

// New creates and registers the land command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("land").SetParent(parent.Flags)
	cfg.Flags.IntVar(
		&cfg.PRNumber,
		0,
		"pr",
		0,
		"PR number to land (default: open PR for current branch)",
	)
	cfg.Flags.BoolVar(
		&cfg.Force,
		'f',
		"force",
		"skip review-approval, merge-state, and winter-holiday-freeze checks",
	)
	cfg.Flags.StringVar(
		&cfg.MergeBaseIntoChildren,
		0,
		"merge-base-into-children",
		"",
		"after landing, merge new base into stacked child branches: always|ask|never (ka.land.mergeBaseIntoChildren; default: ask)",
	)
	cfg.Flags.StringVar(
		&cfg.IgnoreBotComments,
		0,
		"ignore-bot-comments",
		"khan-actions-bot",
		"comma-separated bot logins to exclude from review checks (ka.land.ignoreBotComments)",
	)
	cfg.Command = &ff.Command{
		Name:      "land",
		Usage:     "olc land [FLAGS]",
		ShortHelp: "squash-merge the current pull request",
		LongHelp: `Land squash-merges the open pull request for the current branch.

Steps:
  1. Find the open PR (or use --pr N)
  2. Fetch merge-state via GraphQL: block on DIRTY/DRAFT, warn on BEHIND
  3. Detect if the PR is already enqueued/auto-merging and exit cleanly
  4. Check that at least one approval exists (unless --force)
  5. Warn during the winter holiday freeze (Dec 19 – Jan 5)
  6. Squash-merge the PR
  7. Reparent any child PRs (stacked on top of this one) to this PR's base
  8. Optionally merge the new base into each child's branch (ka.land.mergeBaseIntoChildren)
  9. Transition the JIRA issue to "Landed" (unless --no-jira)

Stacked PR behaviour:
  A child PR is any open PR whose base branch equals the branch being landed.
  After landing, each child is retargeted to the grandparent branch so the
  stack remains coherent. Set ka.land.mergeBaseIntoChildren to "always",
  "never", or "ask" (default) to control whether the new base is also merged
  into each child's head branch automatically.`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, _ []string) error {
	olcCfg, branch, err := cfg.validateAndLoadConfig()
	if err != nil {
		return err
	}

	prc, err := cfg.resolveGitHubPR(ctx)
	if err != nil {
		return err
	}
	prNumber := prc.pr.GetNumber()
	prHead := prc.pr.GetHead().GetRef()
	prBase := prc.pr.GetBase().GetRef()

	tui.PrintPRHeader(cfg.Stdout, prNumber, prc.pr.GetTitle(), prc.pr.GetHTMLURL(), prHead, prBase)

	if err := cfg.runMergeStateChecks(
		ctx, prc.gqlClient, prc.clientErr, prNumber, prc.restClient.Owner, prc.restClient.Repo,
	); err != nil {
		if errors.Is(err, errAlreadyQueued) {
			return nil
		}
		return err
	}

	if isDuringWinterHoliday(time.Now()) && !cfg.Force {
		if err := cfg.requireConfirm(
			"You are landing during the winter holiday freeze (Dec 19 – Jan 5).\n"+
				"   Deploys during this period may not be monitored closely.",
			"Land anyway?",
			"landing during the winter holiday freeze — use --force to override",
			"aborted: winter holiday freeze",
		); err != nil {
			return err
		}
	}

	if err := cfg.checkReviewPolicy(ctx, prc.restClient, prNumber); err != nil {
		return err
	}

	if !cfg.Confirm(fmt.Sprintf("Squash-merge PR %s?", tui.PRNum(prNumber)), true) {
		return errors.New("aborted")
	}

	commitTitle := fmt.Sprintf("%s (#%d)", prc.pr.GetTitle(), prNumber)
	if err := prc.restClient.MergePR(ctx, prNumber, commitTitle, ""); err != nil {
		return errors.Wrap(err, "merging PR")
	}
	fmt.Fprintln(cfg.Stdout, tui.Success(fmt.Sprintf("Landed PR #%d", prNumber)))

	if err := cfg.handleStackedChildren(ctx, prc.restClient, olcCfg, prHead, prBase); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("stacked PR children: "+err.Error()))
	}

	cfg.cleanupAfterLand(ctx, prHead, prBase)

	cfg.transitionJIRA(ctx, branch, olcCfg)

	return nil
}

// validateAndLoadConfig validates flags and loads olc + git config.
func (cfg *Config) validateAndLoadConfig() (*config.Config, string, error) {
	if cfg.MergeBaseIntoChildren != "" && !config.ValidANA(cfg.MergeBaseIntoChildren) {
		return nil, "", fmt.Errorf(
			"--merge-base-into-children: invalid value %q (want always|ask|never)",
			cfg.MergeBaseIntoChildren,
		)
	}
	olcCfg := config.Load()
	cfg.NoJira = cfg.NoJira || olcCfg.NoJira
	if err := cfg.ApplyFlagOverrides(olcCfg); err != nil {
		return nil, "", err
	}
	branch, err := gitpkg.CurrentBranch()
	if err != nil {
		return nil, "", errors.Wrap(err, "reading current branch")
	}
	return olcCfg, branch, nil
}

// resolveGitHubPR creates GitHub clients and resolves the target PR.
func (cfg *Config) resolveGitHubPR(ctx context.Context) (*prContext, error) {
	// NewClients: REST is required; GraphQL is optional (non-fatal for land).
	// queue/dequeue treat GraphQL failure as fatal — see their exec functions.
	restClient, gqlClient, clientErr := ghpkg.NewClients(ctx)
	if restClient == nil {
		return nil, clientErr // REST failed
	}
	pr, err := restClient.ResolvePR(ctx, cfg.PRNumber)
	if err != nil {
		return nil, err
	}
	return &prContext{
		restClient: restClient,
		gqlClient:  gqlClient,
		clientErr:  clientErr,
		pr:         pr,
	}, nil
}

// runMergeStateChecks runs GraphQL merge-state checks when available.
// A nil gqlClient is non-fatal: a warning is printed and the checks are skipped.
func (cfg *Config) runMergeStateChecks(
	ctx context.Context,
	gqlClient *ghpkg.GraphQLClient,
	clientErr error,
	prNumber int,
	owner, repo string,
) error {
	if gqlClient == nil {
		// GraphQL failure is non-fatal for land: REST checks (review policy,
		// winter-holiday freeze, merge) still run. queue/dequeue require
		// GraphQL and treat this as fatal.
		fmt.Fprintln(
			cfg.Stderr,
			tui.Warn("GraphQL unavailable: "+clientErr.Error()+" — skipping merge-state checks"),
		)
		return nil
	}
	ms, msErr := gqlClient.GetPRMergeStatus(ctx, prNumber)
	if msErr == nil {
		return cfg.checkMergeState(ms, prNumber, owner, repo)
	}
	fmt.Fprintln(cfg.Stderr, tui.Warn("merge-state check failed: "+msErr.Error()))
	return nil
}

// checkReviewPolicy enforces review approval requirements unless --force is set.
func (cfg *Config) checkReviewPolicy(
	ctx context.Context,
	restClient *ghpkg.Client,
	prNumber int,
) error {
	if cfg.Force {
		return nil
	}
	policy, reviewErr := restClient.CheckReviewPolicy(
		ctx,
		prNumber,
		config.SplitTrimCSV(cfg.IgnoreBotComments),
	)
	if reviewErr == nil {
		switch policy {
		case ghpkg.ReviewPolicyChangesRequested:
			return errors.New(
				"PR has change requests — address them or use --force to override",
			)
		case ghpkg.ReviewPolicyNoApprovals:
			return cfg.requireConfirm(
				"No approvals yet on this PR.",
				"Land without an approval?",
				"PR has no approvals — use --force to land without approval",
				"aborted: no approval",
			)
		}
		return nil
	}
	fmt.Fprintln(cfg.Stderr, tui.Warn("Could not read review status: "+reviewErr.Error()))
	return nil
}

// transitionJIRA moves the JIRA issue associated with branch to "Landed".
func (cfg *Config) transitionJIRA(ctx context.Context, branch string, olcCfg *config.Config) {
	jiraKey := jirapkg.ParseFromBranchName(branch, olcCfg.WorkonPrefix)
	if jiraKey == "" || cfg.NoJira {
		return
	}
	wc := jirapkg.SafeConnect(cfg.Stderr)
	if wc == nil {
		return
	}
	target := jirapkg.StatusLanded
	if err := jirapkg.TransitionTo(ctx, wc.Client, jiraKey, target); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("JIRA transition: "+err.Error()))
	} else {
		fmt.Fprintln(cfg.Stdout, tui.Success("Moved "+jiraKey+" → "+target))
	}
}

// checkMergeState validates GraphQL merge-state fields and returns an error
// or prints warnings as appropriate. Returns nil if landing should proceed.
func (cfg *Config) checkMergeState(
	ms *ghpkg.PRMergeStatus,
	prNumber int,
	owner, repo string,
) error {
	// Already merged — nothing to do.
	if ms.Merged || ms.State == githubv4.PullRequestStateMerged {
		return errors.Errorf("PR %s is already merged", tui.PRNum(prNumber))
	}

	// Not open.
	if ms.State != githubv4.PullRequestStateOpen {
		return errors.Errorf("PR %s is not open (state: %s)", tui.PRNum(prNumber), ms.State)
	}

	// Draft PRs cannot be merged.
	if ms.IsDraft {
		return errors.Errorf(
			"PR %s is a draft — mark it ready for review before landing", tui.PRNum(prNumber),
		)
	}

	// Unresolvable conflicts.
	if ms.MergeStateStatus == githubv4.MergeStateStatusDirty {
		return errors.Errorf(
			"PR %s has merge conflicts that must be resolved first", tui.PRNum(prNumber),
		)
	}

	// Already in the merge queue or auto-merge enabled — treat as success.
	if ms.IsInMergeQueue {
		fmt.Fprintf(cfg.Stdout, "%s\n",
			tui.Info(fmt.Sprintf(
				"PR %s is already in the merge queue — it will be merged automatically.",
				tui.PRNum(prNumber),
			)))
		fmt.Fprintf(cfg.Stdout, "  %s\n", tui.URL(ghpkg.PRURL(owner, repo, prNumber)))
		// Return a sentinel that callers won't treat as a real error — we use
		// a non-nil value so the rest of exec can skip the actual merge call.
		// We achieve this by returning a typed sentinel.
		return errAlreadyQueued
	}
	if ms.AutoMergeEnabled {
		fmt.Fprintf(cfg.Stdout, "%s\n",
			tui.Info(fmt.Sprintf(
				"PR %s already has auto-merge enabled — it will be merged once checks pass.",
				tui.PRNum(prNumber),
			)))
		return errAlreadyQueued
	}

	// Warn when behind base but not blocking.
	if ms.MergeStateStatus == githubv4.MergeStateStatusBehind && !cfg.Force {
		fmt.Fprintf(cfg.Stdout, "%s\n",
			tui.Warn(fmt.Sprintf(
				"PR %s is behind its base branch %q but can still be merged.",
				tui.PRNum(prNumber), ms.BaseRefName,
			)))
		if !cfg.Confirm("Land anyway?", true) {
			return errors.New("aborted: PR is behind base branch")
		}
	}

	// Warn when the base branch is itself in the merge queue.
	if ms.BaseInMergeQueue && !cfg.Force {
		if err := cfg.requireConfirm(
			fmt.Sprintf(
				"Base branch %q is currently in the merge queue. "+
					"Landing now may cause merge conflicts.",
				ms.BaseRefName,
			),
			"Land anyway?",
			"base branch is in merge queue — use --force to land anyway",
			"aborted: base branch is in merge queue",
		); err != nil {
			return err
		}
	}

	return nil
}

// requireConfirm prints warnMsg, then — when --yes is set — returns yesErr
// so the user must supply an explicit override flag rather than being silently
// denied. Otherwise it prompts; if the user declines it returns abortErr.
func (cfg *Config) requireConfirm(warnMsg, prompt, yesErr, abortErr string) error {
	fmt.Fprintln(cfg.Stdout, tui.Warn(warnMsg))
	if cfg.Yes {
		return errors.New(yesErr)
	}
	if !cfg.Confirm(prompt, false) {
		return errors.New(abortErr)
	}
	return nil
}

// cleanupAfterLand switches to the base branch, fast-forwards it, and deletes
// the local head branch. All failures are non-fatal warnings.
func (cfg *Config) cleanupAfterLand(ctx context.Context, headBranch, baseBranch string) {
	current, err := gitpkg.CurrentBranch()
	if err != nil {
		// Detached HEAD or other issue — skip cleanup silently.
		return
	}

	// If we're on the head branch and the base branch exists locally, switch to it.
	if current == headBranch && gitpkg.LocalBranchExists(baseBranch) {
		if err := gitpkg.CheckoutExisting(ctx, baseBranch); err != nil {
			fmt.Fprintln(cfg.Stdout, tui.Warn("could not check out "+baseBranch+": "+err.Error()))
		} else {
			current = baseBranch
		}
	}

	// Fast-forward the base branch from origin.
	if current == baseBranch {
		if err := gitpkg.Pull(ctx, baseBranch); err != nil {
			fmt.Fprintln(cfg.Stdout, tui.Warn("could not pull "+baseBranch+": "+err.Error()))
		}
	}

	// Delete the local head branch if we're no longer on it.
	if current != headBranch && gitpkg.LocalBranchExists(headBranch) {
		if err := gitpkg.DeleteLocalBranch(ctx, headBranch); err != nil {
			fmt.Fprintln(
				cfg.Stdout,
				tui.Warn("could not delete branch "+headBranch+": "+err.Error()),
			)
		} else {
			fmt.Fprintln(cfg.Stdout, tui.Subtle("Deleted local branch "+headBranch))
		}
	}
}

// handleStackedChildren finds open PRs whose base is parentHead (the branch
// that was just merged), reparents each one to parentBase (the grandparent),
// and optionally merges the new base into each child's head branch.
//
// The reparenting step mirrors what the GitHub UI calls "retargeting":
// before: child → parentHead → parentBase
// after:  child → parentBase
//
// The merge-base step mirrors the GitHub "Update branch" button. It is
// controlled by the ka.land.mergeBaseIntoChildren git config setting
// (always / ask / never; default: ask).
//
// All per-child errors are non-fatal: the land itself has already succeeded.
func (cfg *Config) handleStackedChildren(
	ctx context.Context,
	client *ghpkg.Client,
	olcCfg *config.Config,
	parentHead, parentBase string,
) error {
	children, err := client.ListChildPRs(ctx, parentHead)
	if err != nil {
		return errors.Wrap(err, "listing child PRs")
	}
	if len(children) == 0 {
		return nil
	}

	fmt.Fprintf(cfg.Stdout, "\n  %s %d child PR(s) based on %s:\n",
		tui.Info("→"), len(children), tui.Subtle(parentHead))

	for _, child := range children {
		childNum := child.GetNumber()
		fmt.Fprintf(cfg.Stdout, "\n    %s  %s\n    %s\n",
			tui.PRNum(childNum), tui.Bold(child.GetTitle()), tui.URL(child.GetHTMLURL()))

		if !cfg.reparentChild(ctx, client, childNum, parentHead, parentBase) {
			continue
		}
		cfg.mergeBaseIntoChild(ctx, client, olcCfg, childNum, parentBase)
	}

	return nil
}

// reparentChild changes the child PR's base from parentHead to parentBase.
// Returns true if reparenting succeeded and the caller should proceed to
// the merge-base step; false if the child should be skipped.
func (cfg *Config) reparentChild(
	ctx context.Context,
	client *ghpkg.Client,
	childNum int,
	parentHead, parentBase string,
) bool {
	// Change the child's base from the now-merged parentHead to parentBase,
	// so the child targets the grandparent branch (usually main).
	fmt.Fprintf(cfg.Stdout, "    Reparenting: %s → %s\n",
		tui.Subtle(parentHead), tui.Subtle(parentBase))

	if err := client.UpdatePRBase(ctx, childNum, parentBase); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn(fmt.Sprintf(
			"    could not reparent PR #%d: %s", childNum, err)))
		return false
	}
	fmt.Fprintln(cfg.Stdout, tui.Success(fmt.Sprintf(
		"    Reparented PR #%d → %s", childNum, parentBase)))
	return true
}

// mergeBaseIntoChild asks GitHub to merge parentBase into the child's head
// branch so the child is no longer behind its new base. The merge policy is
// read from olcCfg (always / ask / never), overridden by --merge-base-into-children.
// Conflicts are reported via a PR comment.
func (cfg *Config) mergeBaseIntoChild(
	ctx context.Context,
	client *ghpkg.Client,
	olcCfg *config.Config,
	childNum int,
	parentBase string,
) {
	mergePolicy := olcCfg.LandMergeBaseIntoChildren
	if cfg.MergeBaseIntoChildren != "" {
		mergePolicy = config.ANAOptions(cfg.MergeBaseIntoChildren)
	}

	shouldMerge := false
	switch mergePolicy {
	case config.ANAAlways:
		shouldMerge = true
	case config.ANANever:
		// skip silently
	default: // ANAAsk
		shouldMerge = cfg.Confirm(
			fmt.Sprintf("    Merge %s into PR #%d's branch?", parentBase, childNum),
			true,
		)
	}
	if !shouldMerge {
		return
	}

	if err := client.UpdateBranch(ctx, childNum); err != nil {
		cfg.handleUpdateBranchError(ctx, client, childNum, parentBase, err)
		return
	}
	fmt.Fprintln(cfg.Stdout, tui.Success(fmt.Sprintf(
		"    Merged %s into PR #%d's branch", parentBase, childNum)))
}

// handleUpdateBranchError handles the error from UpdateBranch for a child PR.
// On conflict it posts a comment; other errors are printed as warnings.
func (cfg *Config) handleUpdateBranchError(
	ctx context.Context,
	client *ghpkg.Client,
	childNum int,
	parentBase string,
	updateErr error,
) {
	if !errors.Is(updateErr, ghpkg.ErrUpdateBranchConflict) {
		fmt.Fprintln(cfg.Stderr, tui.Warn(fmt.Sprintf(
			"    could not update branch for PR #%d: %s", childNum, updateErr)))
		return
	}
	// Post a comment on the child PR so the author knows they need
	// to resolve conflicts manually — mirrors the TypeScript original.
	comment := fmt.Sprintf(
		"⚠️ **Merge conflict** after reparenting to `%s`.\n\n"+
			"The base branch could not be merged into this PR's head branch automatically. "+
			"Please resolve the conflicts manually.",
		parentBase,
	)
	if cerr := client.CreateIssueComment(
		ctx, client.Owner, client.Repo, childNum, comment,
	); cerr != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn(fmt.Sprintf(
			"    conflict comment on PR #%d failed: %s", childNum, cerr)))
	} else {
		fmt.Fprintln(cfg.Stdout, tui.Warn(fmt.Sprintf(
			"    Conflict merging %s into PR #%d — posted comment",
			parentBase, childNum,
		)))
	}
}

// isDuringWinterHoliday returns true from Dec 19 through Jan 5 inclusive.
func isDuringWinterHoliday(t time.Time) bool {
	m, d := int(t.Month()), t.Day()
	return (m == 12 && d >= 19) || (m == 1 && d <= 5)
}
