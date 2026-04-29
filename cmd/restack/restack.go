// Package restack implements the "restack" command.
// It rebases the current branch (and its descendants) onto their stacked parents,
// using GitHub open PRs as the primary source for discovering the stack tree and
// git config (branch.<name>.stackParent) as the offline fallback.
//
// Design mirrors our-lovely-cli-private's git-restack with these Go-specific
// enhancements borrowed from gh-stack: fork-point awareness for squash-merged
// parents, auto-stash, and --continue/--abort for conflict recovery.
package restack

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cockroachdb/errors"
	gogithub "github.com/google/go-github/v84/github"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	ghpkg "github.com/StevenACoffman/olc/pkg/github"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// Config holds the configuration for the restack command.
type Config struct {
	*root.Config
	Branch       string // start restacking from this branch instead of current
	Only         bool   // restack only the starting branch, not its descendants
	Print        bool   // print the PR stack, do not rebase
	Pull         bool   // fetch latest before each rebase
	Interactive  bool   // use git rebase -i (opens editor per branch)
	NoVerify     bool   // --no-verify on force push
	Continue     bool   // resume after a conflict
	Abort        bool   // abort a restack in progress
	Empty        string // --empty strategy for git rebase: drop, keep, or ask
	SimpleUpdate bool   // use local @{upstream} tracking to discover stack
	SetUpstream  bool   // only fix upstream tracking refs, do not rebase
	Flags        *ff.FlagSet
	Command      *ff.Command
}

// stackNode is one entry in the ordered list of branches to rebase.
type stackNode struct {
	Branch string `json:"branch"`
	Parent string `json:"parent"`
}

// state is written to .git/olc-restack-state.json so --continue can resume.
type state struct {
	OriginalBranch string      `json:"originalBranch"`
	StashRef       string      `json:"stashRef"`
	Pending        []stackNode `json:"pending"` // remaining branches (head = currently in-progress)
}

// engine drives a single restack run.
type engine struct {
	cfg         *Config
	ghClient    *ghpkg.Client // nil when GitHub is unreachable or auth is missing
	startBranch string
	opLog       []string
	fetched     map[string]bool // branches already fetched this run
	simpleMode  bool            // true when running in --simple-update-downstream mode
}

// New creates and registers the restack command.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("restack").SetParent(parent.Flags)
	// Note: -b means --branch (start branch) here; in pr -b means --base (PR base branch).
	cfg.Flags.StringVar(&cfg.Branch, 'b', "branch", "",
		"start restacking from this branch instead of the current one")
	cfg.Flags.BoolVar(&cfg.Only, 0, "only",
		"restack only the starting branch, not its descendants")
	cfg.Flags.BoolVar(&cfg.Print, 0, "print",
		"print the PR stack (base ← head #N) without rebasing")
	cfg.Flags.BoolVar(&cfg.Pull, 0, "pull",
		"fetch each branch from origin before rebasing (recommended)")
	cfg.Flags.BoolVar(&cfg.Interactive, 'i', "interactive",
		"use git rebase -i so you can edit the rebase plan (opens editor)")
	cfg.Flags.BoolVar(&cfg.NoVerify, 0, "no-verify",
		"pass --no-verify to the force-push (skips pre-push hooks)")
	cfg.Flags.BoolVar(&cfg.Continue, 0, "continue",
		"continue a restack that was interrupted by a merge conflict")
	cfg.Flags.BoolVar(&cfg.Abort, 0, "abort",
		"abort an in-progress restack and restore original state")
	cfg.Flags.StringVar(&cfg.Empty, 0, "empty", "",
		"how git rebase handles empty commits: drop, keep, or ask")
	cfg.Flags.BoolVar(&cfg.SimpleUpdate, 's', "simple-update-downstream",
		"use local @{upstream} tracking refs instead of GitHub PRs to discover the stack")
	cfg.Flags.BoolVar(&cfg.SetUpstream, 'u', "set-upstream",
		"reset the upstream tracking ref for each stacked branch to its PR base (no rebase)")
	cfg.Command = &ff.Command{
		Name:      "restack",
		Usage:     "olc restack [FLAGS]",
		ShortHelp: "rebase the current stacked branch (and descendants) onto their parents",
		LongHelp: `Restack discovers the current branch's position in the PR stack using the
GitHub API (open PRs) and rebases each branch in the stack onto its parent.
When GitHub is unavailable, branch.<name>.stackParent git config is used instead.

GitHub PR discovery (primary):
  Queries for open PRs with baseRefName equal to each branch in the stack,
  building the tree breadth-first. Parent relationships found this way are
  also written to branch.<name>.stackParent for offline use.

Fork-point strategy (squash-merge awareness):
  If a parent branch has been squash-merged, the stored fork point is used:
    git rebase --onto <parent> <forkPoint>
  This replays only commits made after the fork, avoiding re-apply conflicts.

Per-branch prompts (matching original behaviour):
  Before each rebase: "Restack <branch> onto <parent>?"
  After success:      "Force push <branch>?"
  After push:         "Keep going?"

Upstream tracking repair:
  Before each rebase, the upstream tracking ref for the branch is checked.
  If it is missing or points to the wrong branch, you will be offered the
  option to reset it to the PR base branch.

Conflict recovery:
  On a merge conflict the command saves its state and exits. Resolve the
  conflict manually, then run:
    git rebase --continue
    olc restack --continue
  Or to abandon everything: olc restack --abort

Integration branches (label "integration-branch") are never rebased.

Flags:
  --pull                    fetch each branch from origin before rebasing (recommended)
  --interactive             use git rebase -i to review/edit the rebase plan
  --empty <drop|keep|ask>   how to handle empty commits during rebase
  --no-verify               skip pre-push hooks when force-pushing
  --only                    restack the starting branch only, not its descendants
  --print                   show the PR stack without making any changes
  --simple-update-downstream (-s)  use local @{upstream} to find stack (no GitHub); non-interactive
  --set-upstream (-u)       only fix upstream tracking refs, do not rebase`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, _ []string) error {
	if cfg.SimpleUpdate && cfg.SetUpstream {
		return errors.New("--simple-update-downstream and --set-upstream are mutually exclusive")
	}
	switch {
	case cfg.Continue:
		return cfg.doContinue(ctx)
	case cfg.Abort:
		return cfg.doAbort(ctx)
	case cfg.SimpleUpdate:
		return cfg.doSimpleUpdate(ctx)
	case cfg.SetUpstream:
		return cfg.doSetUpstream(ctx)
	default:
		return cfg.doRestack(ctx)
	}
}

// ─── main restack ─────────────────────────────────────────────────────────────

func (cfg *Config) doRestack(ctx context.Context) error {
	// Try to connect to GitHub — used as primary source for stack discovery.
	var ghClient *ghpkg.Client
	ghClient, _ = ghpkg.NewFromRepo(ctx)

	startBranch, err := gitpkg.CurrentBranch()
	if err != nil {
		return errors.Wrap(err, "reading current branch")
	}

	// Determine which branch to start restacking from.
	restackBranch := startBranch
	if cfg.Branch != "" && cfg.Branch != startBranch {
		fmt.Fprintf(cfg.Stdout, "\n  Currently on %s; starting restack from %s\n",
			tui.Bold(startBranch), tui.Bold(cfg.Branch))
		if !cfg.Confirm("Is that what you want?", true) {
			fmt.Fprintf(cfg.Stdout, "  OK, restacking from %s instead.\n", tui.Bold(startBranch))
		} else {
			restackBranch = cfg.Branch
		}
	}

	if !cfg.Pull && !cfg.Print {
		fmt.Fprintln(cfg.Stderr, tui.Warn(
			"Not fetching latest changes before rebasing. "+
				"Use --pull to fetch first (recommended)."))
	}

	eng := &engine{
		cfg:         cfg,
		ghClient:    ghClient,
		startBranch: startBranch,
		fetched:     make(map[string]bool),
	}

	// Look up the starting branch's open PR so we know its base.
	var startPR *gogithub.PullRequest
	if ghClient != nil {
		startPR, _ = ghClient.GetOpenPRForBranch(ctx, restackBranch)
	}

	// Discover the ordered list of (branch, parent) pairs for the full stack.
	stack := eng.discoverStack(ctx, restackBranch, startPR)

	if len(stack) == 0 {
		return errors.Errorf(
			"no stack found for %q\n\n"+
				"  Create stacked branches with: olc review-branch <name> [parent]\n"+
				"  Or record a parent manually:  git config branch.%s.stackParent <parent>",
			restackBranch, restackBranch,
		)
	}

	if cfg.Print {
		return eng.printStack(ctx, stack)
	}

	// Auto-stash uncommitted changes.
	stashRef := ""
	dirty, err := gitpkg.IsDirty()
	if err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("could not check working tree: "+err.Error()))
	} else if dirty {
		fmt.Fprintln(cfg.Stdout, tui.Info("Stashing uncommitted changes…"))
		ref, err := gitpkg.Stash(ctx, "olc-restack auto-stash")
		if err != nil {
			return errors.Wrap(err, "stashing changes")
		}
		stashRef = ref
		if stashRef != "" {
			fmt.Fprintf(cfg.Stdout, "  Stashed as %s\n\n", tui.Subtle(stashRef))
		}
	}

	return eng.processStack(ctx, &state{
		OriginalBranch: startBranch,
		StashRef:       stashRef,
		Pending:        stack,
	})
}

// ─── stack discovery ──────────────────────────────────────────────────────────

// discoverStack builds the ordered list of (branch, parent) pairs for the
// stack rooted at startBranch. GitHub open PRs are the primary source; git
// config stackParent is the fallback. Parents found via GitHub are written
// back to git config so future offline runs work.
func (e *engine) discoverStack(
	ctx context.Context,
	startBranch string,
	startPR *gogithub.PullRequest,
) []stackNode {
	var result []stackNode

	// The starting branch itself: find its parent from PR or git config.
	if startPR != nil {
		parent := startPR.GetBase().GetRef()
		_ = gitpkg.SetStackParent(ctx, startBranch, parent) // sync to config
		if !ghpkg.PRHasLabel(startPR, ghpkg.IntegrationBranchLabel) {
			result = append(result, stackNode{startBranch, parent})
		}
	} else if parent := gitpkg.GetStackParent(ctx, startBranch); parent != "" {
		result = append(result, stackNode{startBranch, parent})
	}

	// BFS to collect descendants.
	if !e.cfg.Only {
		queue := []string{startBranch}
		for len(queue) > 0 {
			base := queue[0]
			queue = queue[1:]
			children := e.childNodes(ctx, base)
			for _, node := range children {
				result = append(result, node)
				queue = append(queue, node.Branch)
			}
		}
	}

	return result
}

// childNodes returns the direct children of base in the stack. GitHub open PRs
// take precedence; falls back to inspecting stackParent git config on all
// local branches.
func (e *engine) childNodes(ctx context.Context, base string) []stackNode {
	if e.ghClient != nil {
		prs, err := e.ghClient.ListChildPRs(ctx, base)
		if err == nil {
			var nodes []stackNode
			for _, pr := range prs {
				if ghpkg.PRHasLabel(pr, ghpkg.IntegrationBranchLabel) {
					continue
				}
				branch := pr.GetHead().GetRef()
				_ = gitpkg.SetStackParent(ctx, branch, base) // sync to config
				nodes = append(nodes, stackNode{branch, base})
			}
			return nodes
		}
	}
	// Fallback: scan all local branches for those whose stackParent is base.
	all, _ := gitpkg.ListLocalBranches()
	var nodes []stackNode
	for _, b := range all {
		if gitpkg.GetStackParent(ctx, b) == base {
			nodes = append(nodes, stackNode{b, base})
		}
	}
	return nodes
}

// ─── simple-update-downstream discovery ───────────────────────────────────────

// discoverStackFromUpstreams builds an ordered list of (branch, parent) pairs
// by inspecting the @{upstream} tracking ref of every local branch. Only local
// upstreams are considered; remote tracking refs (origin/*, remotes/*) are
// ignored so the tree reflects intentional stacked-branch relationships rather
// than ordinary origin tracking.
func (e *engine) discoverStackFromUpstreams(
	ctx context.Context,
	startBranch string,
) []stackNode {
	all, _ := gitpkg.ListLocalBranches()

	// Build map: parent → direct children.
	childrenOf := make(map[string][]string, len(all))
	for _, b := range all {
		upstream := gitpkg.GetBranchUpstream(ctx, b)
		if upstream == "" ||
			strings.HasPrefix(upstream, "origin/") ||
			strings.HasPrefix(upstream, "remotes/") {
			continue
		}
		childrenOf[upstream] = append(childrenOf[upstream], b)
	}

	var result []stackNode

	// --only: only direct children, not the full subtree.
	if e.cfg.Only {
		for _, ch := range childrenOf[startBranch] {
			result = append(result, stackNode{ch, startBranch})
		}
		return result
	}

	type item struct{ branch, parent string }
	queue := make([]item, 0, len(childrenOf[startBranch]))
	for _, ch := range childrenOf[startBranch] {
		queue = append(queue, item{ch, startBranch})
	}

	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		result = append(result, stackNode{it.branch, it.parent})
		for _, ch := range childrenOf[it.branch] {
			queue = append(queue, item{ch, it.branch})
		}
	}
	return result
}

// ─── --simple-update-downstream ───────────────────────────────────────────────

// doSimpleUpdate runs restack in simple-update-downstream mode: the stack tree
// is built from local @{upstream} tracking refs rather than GitHub open PRs,
// and git rebase is non-interactive by default (unless --interactive is set).
func (cfg *Config) doSimpleUpdate(ctx context.Context) error {
	startBranch, err := gitpkg.CurrentBranch()
	if err != nil {
		return errors.Wrap(err, "reading current branch")
	}

	restackBranch := startBranch
	if cfg.Branch != "" && cfg.Branch != startBranch {
		fmt.Fprintf(cfg.Stdout, "\n  Currently on %s; starting restack from %s\n",
			tui.Bold(startBranch), tui.Bold(cfg.Branch))
		if cfg.Confirm("Is that what you want?", true) {
			restackBranch = cfg.Branch
		} else {
			fmt.Fprintf(cfg.Stdout, "  OK, restacking from %s instead.\n", tui.Bold(startBranch))
		}
	}

	fmt.Fprintln(cfg.Stdout, tui.Info("Running in simple update-downstream mode."))
	fmt.Fprintln(
		cfg.Stdout,
		tui.Info("Requires autosetupmerge = always in gitconfig for full effect."),
	)
	fmt.Fprintln(cfg.Stdout)

	eng := &engine{
		cfg:         cfg,
		startBranch: startBranch,
		fetched:     make(map[string]bool),
		simpleMode:  true,
	}

	stack := eng.discoverStackFromUpstreams(ctx, restackBranch)
	if len(stack) == 0 {
		return errors.Errorf(
			"no downstream branches found for %q via @{upstream} tracking\n\n"+
				"  Ensure local branches have their upstream set with:\n"+
				"    git branch --set-upstream-to <parent> <branch>",
			restackBranch,
		)
	}

	if cfg.Print {
		return eng.printStack(ctx, stack)
	}

	// Auto-stash uncommitted changes.
	stashRef := ""
	dirty, err := gitpkg.IsDirty()
	if err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("could not check working tree: "+err.Error()))
	} else if dirty {
		fmt.Fprintln(cfg.Stdout, tui.Info("Stashing uncommitted changes…"))
		ref, err := gitpkg.Stash(ctx, "olc-restack auto-stash")
		if err != nil {
			return errors.Wrap(err, "stashing changes")
		}
		stashRef = ref
		if stashRef != "" {
			fmt.Fprintf(cfg.Stdout, "  Stashed as %s\n\n", tui.Subtle(stashRef))
		}
	}

	return eng.processStack(ctx, &state{
		OriginalBranch: startBranch,
		StashRef:       stashRef,
		Pending:        stack,
	})
}

// ─── --set-upstream ────────────────────────────────────────────────────────────

// doSetUpstream iterates the stacked branch tree and offers to reset the
// upstream tracking ref for each branch to match its PR base. No rebasing occurs.
func (cfg *Config) doSetUpstream(ctx context.Context) error {
	var ghClient *ghpkg.Client
	ghClient, _ = ghpkg.NewFromRepo(ctx)

	startBranch, err := gitpkg.CurrentBranch()
	if err != nil {
		return errors.Wrap(err, "reading current branch")
	}

	restackBranch := startBranch
	if cfg.Branch != "" && cfg.Branch != startBranch {
		fmt.Fprintf(cfg.Stdout, "\n  Currently on %s; starting from %s\n",
			tui.Bold(startBranch), tui.Bold(cfg.Branch))
		if cfg.Confirm("Is that what you want?", true) {
			restackBranch = cfg.Branch
		} else {
			fmt.Fprintf(cfg.Stdout, "  OK, starting from %s instead.\n", tui.Bold(startBranch))
		}
	}

	eng := &engine{
		cfg:         cfg,
		ghClient:    ghClient,
		startBranch: startBranch,
		fetched:     make(map[string]bool),
	}

	var startPR *gogithub.PullRequest
	if ghClient != nil {
		startPR, _ = ghClient.GetOpenPRForBranch(ctx, restackBranch)
	}
	stack := eng.discoverStack(ctx, restackBranch, startPR)

	if len(stack) == 0 {
		return errors.Errorf(
			"no stack found for %q\n\n"+
				"  Create stacked branches with: olc review-branch <name> [parent]\n"+
				"  Or record a parent manually:  git config branch.%s.stackParent <parent>",
			restackBranch, restackBranch,
		)
	}

	fmt.Fprintf(cfg.Stdout, "\n  Checking upstream tracking for %d branch(es)…\n\n", len(stack))
	for _, node := range stack {
		eng.maybeResetUpstream(ctx, node.Parent, node.Branch)
	}

	eng.printSummary()
	return nil
}

// ─── print mode ───────────────────────────────────────────────────────────────

func (e *engine) printStack(ctx context.Context, stack []stackNode) error {
	fmt.Fprintf(e.cfg.Stdout, "\n  PR stack (%d branch(es)):\n\n", len(stack))

	for _, node := range stack {
		prNum := ""
		if e.ghClient != nil {
			if pr, err := e.ghClient.GetOpenPRForBranch(
				ctx,
				node.Branch,
			); err == nil &&
				pr != nil {
				prNum = "  " + tui.PRNum(pr.GetNumber())
			}
		}
		behind, _ := gitpkg.CountCommitsBehind(ctx, node.Parent, node.Branch)
		behindStr := ""
		if behind > 0 {
			behindStr = fmt.Sprintf(" (%d behind)", behind)
		}
		fmt.Fprintf(e.cfg.Stdout, "  %s ← %s%s%s\n",
			tui.Subtle(node.Parent),
			tui.Bold(node.Branch),
			tui.Subtle(behindStr),
			prNum,
		)
	}
	fmt.Fprintln(e.cfg.Stdout)
	return nil
}

// ─── processing ───────────────────────────────────────────────────────────────

// processStack iterates s.Pending, rebasing each branch onto its parent with
// per-branch prompts matching the original our-lovely-cli-private behaviour.
func (e *engine) processStack(ctx context.Context, s *state) error {
	for len(s.Pending) > 0 {
		node := s.Pending[0]

		// Pass remaining nodes so conflict handler can persist them.
		keep := e.maybeRebase(ctx, node.Parent, node.Branch, s)
		if !keep {
			// User said "stop" or a conflict was saved — clean up and return.
			return e.finish(ctx, s.OriginalBranch, s.StashRef)
		}

		// Branch successfully rebased (or skipped). Advance.
		s.Pending = s.Pending[1:]
	}

	// All branches done: print summary and clean up.
	e.printSummary()
	return e.finish(ctx, s.OriginalBranch, s.StashRef)
}

// maybeResetUpstream checks whether branch's upstream tracking ref matches
// parent and offers to fix it if not. It mirrors the TypeScript maybeResetUpstream.
func (e *engine) maybeResetUpstream(ctx context.Context, parent, branch string) {
	// Only relevant when parent is a local branch.
	if !gitpkg.LocalBranchExists(parent) {
		return
	}

	upstream := gitpkg.GetBranchUpstream(ctx, branch)

	// Already tracking parent exactly — nothing to do.
	if upstream == parent {
		return
	}
	// Tracking origin/<branch> — standard remote tracking, leave it alone.
	if upstream == "origin/"+branch {
		return
	}
	// Tracking some other origin/ ref — leave it alone (matches original behaviour).
	if strings.HasPrefix(upstream, "origin/") || strings.HasPrefix(upstream, "remotes/") {
		return
	}

	var reason string
	switch {
	case upstream == "":
		reason = fmt.Sprintf("No upstream for %s found.", tui.Bold(branch))
	case !gitpkg.LocalBranchExists(upstream):
		reason = fmt.Sprintf("The upstream for %s is %s, but it no longer exists.",
			tui.Bold(branch), tui.Bold(upstream))
	default:
		reason = fmt.Sprintf("The upstream for %s is %s, but the PR's base is %s.",
			tui.Bold(branch), tui.Bold(upstream), tui.Bold(parent))
	}

	fmt.Fprintln(e.cfg.Stdout, "  "+reason)
	if e.cfg.Confirm(fmt.Sprintf("Reset upstream of %s to %s?", branch, parent), true) {
		if err := gitpkg.SetBranchUpstream(ctx, branch, parent); err != nil {
			fmt.Fprintln(e.cfg.Stderr, tui.Warn("  Failed to reset upstream: "+err.Error()))
			e.logOp(fmt.Sprintf("tried to reset upstream of %s to %s but failed", branch, parent))
		} else {
			fmt.Fprintf(e.cfg.Stdout, "  Reset upstream of %s to %s.\n",
				tui.Bold(branch), tui.Bold(parent))
			e.logOp(fmt.Sprintf("reset upstream of %s to %s", branch, parent))
		}
	}
}

// maybeRebase performs a single branch rebase with user confirmation.
// s is the current state used to persist remaining work on conflict.
// Returns true if the cascade should continue (rebase skipped, or succeeded
// and user said "keep going"), false if the cascade should stop (conflict
// saved, or user opted out).
func (e *engine) maybeRebase(ctx context.Context, parent, branch string, s *state) bool {
	// Optionally fetch latest for both branches.
	if e.cfg.Pull {
		if gitpkg.RemoteBranchExists(parent) {
			e.fetchLatest(ctx, parent)
		}
		if gitpkg.RemoteBranchExists(branch) {
			e.fetchLatest(ctx, branch)
		}
	}

	behind, err := gitpkg.CountCommitsBehind(ctx, parent, branch)
	if err != nil {
		fmt.Fprintln(e.cfg.Stderr, tui.Warn(fmt.Sprintf(
			"Could not count commits for %s — is it checked out locally? Skipping.",
			tui.Bold(branch),
		)))
		return true
	}

	// Offer to fix the upstream tracking ref before doing anything else.
	e.maybeResetUpstream(ctx, parent, branch)

	if behind == 0 {
		fmt.Fprintf(e.cfg.Stdout, "  %s is up to date with %s — skipping\n",
			tui.Bold(branch), tui.Subtle(parent))
		return true
	}

	var confirmMsg string
	if e.simpleMode {
		confirmMsg = fmt.Sprintf("Update %s with commits from %s?", branch, parent)
	} else {
		confirmMsg = fmt.Sprintf("Restack %s onto %s?", branch, parent)
	}

	fmt.Fprintf(e.cfg.Stdout, "\n  %s is %d commit(s) behind %s\n",
		tui.Bold(branch), behind, tui.Subtle(parent))

	if !e.cfg.Confirm(confirmMsg, true) {
		return true // user declined this one; continue with siblings
	}

	if !e.cfg.Pull && !e.warnRemoteCommits(ctx, branch) {
		return true
	}

	if err := gitpkg.CheckoutExisting(ctx, branch); err != nil {
		fmt.Fprintln(e.cfg.Stderr, tui.Warn(fmt.Sprintf(
			"Could not checkout %s: %v — skipping", branch, err)))
		return true
	}

	rebaseErr := e.runRebase(ctx, parent, branch)
	if rebaseErr != nil {
		// Save the full remaining state (s.Pending still has this node at [0])
		// so --continue knows exactly where to resume.
		if err := saveState(ctx, s); err != nil {
			fmt.Fprintln(e.cfg.Stderr, tui.Warn("could not save restack state: "+err.Error()))
		}
		fmt.Fprintf(e.cfg.Stderr, "\n%s\n\n"+
			"  Resolve the conflict, then:\n"+
			"    git rebase --continue\n"+
			"    olc restack --continue\n\n"+
			"  To abandon:\n"+
			"    olc restack --abort\n",
			tui.Warn("Merge conflict in "+tui.Bold(branch)+": "+rebaseErr.Error()),
		)
		return false
	}

	if sha, err := gitpkg.RevParse(ctx, parent); err == nil {
		_ = gitpkg.SetStackForkPoint(ctx, branch, sha)
	}

	e.logOp(fmt.Sprintf("rebased %s onto %s", branch, parent))
	fmt.Fprintln(e.cfg.Stdout, tui.Success("  Rebased "+branch))
	fmt.Fprintln(e.cfg.Stdout)

	e.offerForcePush(ctx, branch)

	if !e.cfg.Confirm("Keep going?", true) {
		return false
	}
	fmt.Fprintln(e.cfg.Stdout)
	return true
}

// warnRemoteCommits warns the user if origin has commits not present locally
// and returns false if the user declines to continue.
func (e *engine) warnRemoteCommits(ctx context.Context, branch string) bool {
	commits, err := gitpkg.ListRemoteCommitsNotLocal(ctx, branch)
	if err != nil || len(commits) == 0 {
		return true
	}
	fmt.Fprintf(e.cfg.Stdout, "\n  %s\n", tui.Warn(fmt.Sprintf(
		"These commits are on origin/%s but not local — a force push will overwrite them:",
		branch,
	)))
	for _, c := range commits {
		fmt.Fprintf(e.cfg.Stdout, "    %s\n", tui.Subtle(c))
	}
	if !e.cfg.Confirm("Continue anyway?", false) {
		return false
	}
	fmt.Fprintln(e.cfg.Stdout)
	return true
}

// offerForcePush prompts the user to force push the branch after a successful rebase.
func (e *engine) offerForcePush(ctx context.Context, branch string) {
	if e.cfg.Confirm(fmt.Sprintf("Force push %s?", branch), true) {
		fmt.Fprintln(e.cfg.Stdout)
		if err := gitpkg.ForcePushWithLease(ctx, branch, e.cfg.NoVerify); err != nil {
			fmt.Fprintln(e.cfg.Stderr, tui.Warn("  Push failed: "+err.Error()))
			e.logOp(fmt.Sprintf("rebased %s but push failed", branch))
		} else {
			e.logOp(fmt.Sprintf("rebased %s and force pushed", branch))
			fmt.Fprintln(e.cfg.Stdout, tui.Success("  Pushed "+branch))
		}
	} else {
		e.logOp(fmt.Sprintf("rebased %s, did not push", branch))
	}
	fmt.Fprintln(e.cfg.Stdout)
}

// emptyArgs returns the git rebase extra arguments for --empty handling,
// or nil when no --empty flag was given.
func (e *engine) emptyArgs() []string {
	if e.cfg.Empty == "" {
		return nil
	}
	return []string{"--empty", e.cfg.Empty}
}

// runRebase chooses between fork-point and simple rebase strategies,
// and between interactive (-i) and non-interactive modes.
// In simple-update-downstream mode fork-point detection is skipped.
func (e *engine) runRebase(ctx context.Context, parent, branch string) error {
	extra := e.emptyArgs()

	// In simple-update-downstream mode use plain rebase (no fork-point).
	// Interactive rebase is still applied when -i is explicitly set.
	if e.simpleMode {
		if e.cfg.Interactive {
			return gitpkg.RebaseInteractive(ctx, parent, extra...)
		}
		return gitpkg.Rebase(ctx, parent, extra...)
	}

	forkPoint := gitpkg.GetStackForkPoint(ctx, branch)
	mergeBase, _ := gitpkg.MergeBase(ctx, branch, parent)
	useOnto := forkPoint != "" && mergeBase != "" && forkPoint != mergeBase

	if useOnto {
		fmt.Fprintf(e.cfg.Stdout, "  (fork-point strategy: --onto %s from %s)\n",
			tui.Subtle(parent), tui.Subtle(shortSHA(forkPoint)))
		if e.cfg.Interactive {
			return gitpkg.RebaseInteractiveOnto(ctx, parent, forkPoint, extra...)
		}
		return gitpkg.RebaseOnto(ctx, parent, forkPoint, extra...)
	}

	if e.cfg.Interactive {
		return gitpkg.RebaseInteractive(ctx, parent, extra...)
	}
	return gitpkg.Rebase(ctx, parent, extra...)
}

// ─── --continue ───────────────────────────────────────────────────────────────

func (cfg *Config) doContinue(ctx context.Context) error {
	s, err := loadState(ctx)
	if err != nil {
		return errors.Wrap(err, "no restack in progress (could not load state)")
	}

	// Reconnect to GitHub if possible.
	var ghClient *ghpkg.Client
	ghClient, _ = ghpkg.NewFromRepo(ctx)

	eng := &engine{
		cfg:         cfg,
		ghClient:    ghClient,
		startBranch: s.OriginalBranch,
		fetched:     make(map[string]bool),
	}

	if gitpkg.IsRebaseInProgress() {
		fmt.Fprintln(cfg.Stdout, tui.Info("Completing in-progress rebase…"))
		if err := gitpkg.RebaseContinue(ctx); err != nil {
			fmt.Fprintf(cfg.Stderr,
				"%s\n\n  Resolve remaining conflicts, then re-run 'olc restack --continue'\n",
				tui.Warn(err.Error()))
			return err
		}
		// The head of Pending is the branch that was in-progress.
		if len(s.Pending) > 0 {
			node := s.Pending[0]
			if sha, err := gitpkg.RevParse(ctx, node.Parent); err == nil {
				_ = gitpkg.SetStackForkPoint(ctx, node.Branch, sha)
			}
			eng.logOp(
				fmt.Sprintf(
					"rebased %s onto %s (after conflict resolve)",
					node.Branch,
					node.Parent,
				),
			)
			fmt.Fprintln(cfg.Stdout, tui.Success("  Rebased "+node.Branch))
			fmt.Fprintln(cfg.Stdout)

			if cfg.Confirm(fmt.Sprintf("Force push %s?", node.Branch), true) {
				if err := gitpkg.ForcePushWithLease(ctx, node.Branch, cfg.NoVerify); err != nil {
					fmt.Fprintln(cfg.Stderr, tui.Warn("  Push failed: "+err.Error()))
				} else {
					fmt.Fprintln(cfg.Stdout, tui.Success("  Pushed "+node.Branch))
				}
			}
			fmt.Fprintln(cfg.Stdout)

			s.Pending = s.Pending[1:]
		}
	}

	if len(s.Pending) == 0 {
		eng.printSummary()
		if err := deleteState(ctx); err != nil {
			fmt.Fprintln(cfg.Stderr, tui.Warn("could not save restack state: "+err.Error()))
		}
		return eng.finish(ctx, s.OriginalBranch, s.StashRef)
	}

	if err := deleteState(ctx); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("could not save restack state: "+err.Error()))
	}
	return eng.processStack(ctx, s)
}

// ─── --abort ──────────────────────────────────────────────────────────────────

func (cfg *Config) doAbort(ctx context.Context) error {
	s, err := loadState(ctx)
	if err != nil {
		return errors.Wrap(err, "no restack in progress (could not load state)")
	}

	if gitpkg.IsRebaseInProgress() {
		fmt.Fprintln(cfg.Stdout, tui.Info("Aborting in-progress rebase…"))
		if err := gitpkg.RebaseAbort(ctx); err != nil {
			return err
		}
	}

	if err := deleteState(ctx); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("could not save restack state: "+err.Error()))
	}

	if err := gitpkg.CheckoutExisting(ctx, s.OriginalBranch); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not return to "+s.OriginalBranch))
	}

	if s.StashRef != "" {
		fmt.Fprintln(cfg.Stdout, tui.Info("Restoring stash…"))
		if err := gitpkg.StashPop(ctx, s.StashRef); err != nil {
			fmt.Fprintln(cfg.Stderr, tui.Warn("Could not restore stash: "+err.Error()))
		}
	}

	fmt.Fprintln(cfg.Stdout, tui.Success("\nRestack aborted."))
	return nil
}

// ─── finish / cleanup ─────────────────────────────────────────────────────────

func (e *engine) finish(ctx context.Context, originalBranch, stashRef string) error {
	if err := gitpkg.CheckoutExisting(ctx, originalBranch); err != nil {
		fmt.Fprintln(e.cfg.Stderr, tui.Warn(
			"Could not return to "+originalBranch+": "+err.Error()))
	}
	if stashRef != "" {
		fmt.Fprintln(e.cfg.Stdout, tui.Info("Restoring stash…"))
		if err := gitpkg.StashPop(ctx, stashRef); err != nil {
			fmt.Fprintln(e.cfg.Stderr, tui.Warn("Could not restore stash: "+err.Error()))
		}
	}
	return nil
}

func (e *engine) printSummary() {
	fmt.Fprintln(e.cfg.Stdout, "\n  Summary:")
	if len(e.opLog) == 0 {
		fmt.Fprintln(e.cfg.Stdout, "  - nothing happened")
	}
	for _, op := range e.opLog {
		fmt.Fprintln(e.cfg.Stdout, "  - "+op)
	}
	fmt.Fprintln(e.cfg.Stdout)
}

// ─── helpers ──────────────────────────────────────────────────────────────────

func (e *engine) logOp(op string) { e.opLog = append(e.opLog, op) }

func (e *engine) fetchLatest(ctx context.Context, branch string) {
	if e.fetched[branch] {
		return
	}
	fmt.Fprintf(e.cfg.Stdout, "  Fetching latest for %s…\n", tui.Bold(branch))
	if err := gitpkg.FetchAndFastForward(ctx, branch); err != nil {
		fmt.Fprintln(e.cfg.Stderr, tui.Warn("  Fetch failed: "+err.Error()))
	}
	e.fetched[branch] = true
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// ─── state persistence ────────────────────────────────────────────────────────

func stateFile(ctx context.Context) (string, error) {
	gitDir, err := gitpkg.GitDir(ctx)
	if err != nil {
		return "", err
	}
	return filepath.Join(gitDir, "olc-restack-state.json"), nil
}

func saveState(ctx context.Context, s *state) error {
	path, err := stateFile(ctx)
	if err != nil {
		return errors.Wrap(err, "saving restack state")
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return errors.Wrap(err, "saving restack state")
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return errors.Wrap(err, "saving restack state")
	}
	return nil
}

func loadState(ctx context.Context) (*state, error) {
	path, err := stateFile(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "loading restack state")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.Wrap(err, "loading restack state")
	}
	var s state
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, errors.Wrap(err, "loading restack state")
	}
	return &s, nil
}

func deleteState(ctx context.Context) error {
	path, err := stateFile(ctx)
	if err != nil {
		return errors.Wrap(err, "deleting restack state")
	}
	if err := os.Remove(path); err != nil {
		return errors.Wrap(err, "deleting restack state")
	}
	return nil
}
