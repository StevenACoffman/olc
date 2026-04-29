// Package git provides helpers for interacting with the local git repository.
//
// # Design: hybrid go-git + exec.CommandContext strategy
//
// This package uses a deliberate hybrid approach:
//
//   - [go-git/go-git/v5] is used for structured reads: opening the repo,
//     resolving HEAD, walking refs, listing branches. These are infrequent
//     operations that benefit from typed, error-safe access to git internals.
//
//   - [exec.CommandContext] is used for all mutating operations and for any
//     read that involves complex git plumbing (rebase, push, fetch, stash,
//     config reads). The git CLI is the reference implementation; delegating
//     to it avoids re-implementing complex merge/rebase logic and ensures
//     hooks, aliases, and per-user configuration are respected.
//
// go-git performs poorly on large repositories (slow object enumeration, high
// memory usage). Where performance matters — branch listing, log traversal,
// commit counting — the git CLI is always preferred. The go-git calls that
// remain are limited to metadata reads that are fast regardless of repo size
// (HEAD resolution, remote URL, worktree status on small working trees).
//
// This split is intentional. Do not replace go-git calls with exec equivalents
// unless there is a measured performance problem, and do not replace exec calls
// with go-git unless the go-git API provides a clear correctness advantage.
package git

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/cockroachdb/errors"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"

	"github.com/StevenACoffman/olc/pkg/config"
)

// maxBranchSlugLen is the maximum number of characters kept from the
// slugified issue summary when building a branch name.
const maxBranchSlugLen = 40

// OpenRepo opens the git repository by searching upward from the current directory.
func OpenRepo() (*gogit.Repository, error) {
	return gogit.PlainOpenWithOptions(".", &gogit.PlainOpenOptions{
		DetectDotGit: true,
	})
}

// CurrentBranch returns the short name of the checked-out branch.
func CurrentBranch() (string, error) {
	repo, err := OpenRepo()
	if err != nil {
		return "", errors.Wrap(err, "opening repo")
	}
	head, err := repo.Head()
	if err != nil {
		return "", errors.Wrap(err, "reading HEAD")
	}
	if !head.Name().IsBranch() {
		return "", errors.New("HEAD is detached (not on a branch)")
	}
	return head.Name().Short(), nil
}

// GetOriginURL returns the fetch URL of the "origin" remote.
func GetOriginURL() (string, error) {
	repo, err := OpenRepo()
	if err != nil {
		return "", err
	}
	remote, err := repo.Remote("origin")
	if err != nil {
		return "", errors.Wrap(err, "no origin remote")
	}
	urls := remote.Config().URLs
	if len(urls) == 0 {
		return "", errors.New("origin remote has no URLs")
	}
	return urls[0], nil
}

// OwnerAndRepo parses the GitHub owner and repository name from the origin URL.
// Handles both SSH (git@github.com:owner/repo.git) and HTTPS formats.
func OwnerAndRepo() (owner, repo string, err error) {
	url, err := GetOriginURL()
	if err != nil {
		return "", "", err
	}
	url = strings.TrimSuffix(url, ".git")

	if strings.HasPrefix(url, "git@") {
		// git@github.com:owner/repo
		colon := strings.LastIndex(url, ":")
		if colon < 0 {
			return "", "", errors.Errorf("unexpected SSH URL: %s", url)
		}
		parts := strings.SplitN(url[colon+1:], "/", 2)
		if len(parts) != 2 {
			return "", "", errors.Errorf("unexpected SSH URL: %s", url)
		}
		return parts[0], parts[1], nil
	}

	// https://github.com/owner/repo
	parts := strings.Split(url, "/")
	if len(parts) < 2 {
		return "", "", errors.Errorf("unexpected HTTPS URL: %s", url)
	}
	return parts[len(parts)-2], parts[len(parts)-1], nil
}

// CreateBranch creates and checks out a new local branch from HEAD using
// go-git. Use this for the workon flow where the branch starts locally and
// will be pushed later; no tracking reference is set up.
func CreateBranch(name string) error {
	repo, err := OpenRepo()
	if err != nil {
		return err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return err
	}
	return wt.Checkout(&gogit.CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName(name),
		Create: true,
	})
}

// LocalBranchExists reports whether a local branch with the given name exists.
func LocalBranchExists(name string) bool {
	repo, err := OpenRepo()
	if err != nil {
		return false
	}
	_, err = repo.Reference(plumbing.NewBranchReferenceName(name), true)
	return err == nil
}

// RemoteBranchExists reports whether origin has a branch with the given name.
func RemoteBranchExists(name string) bool {
	repo, err := OpenRepo()
	if err != nil {
		return false
	}
	_, err = repo.Reference(plumbing.NewRemoteReferenceName("origin", name), true)
	return err == nil
}

// IsDirty reports whether the working tree has uncommitted modifications.
func IsDirty() (bool, error) {
	repo, err := OpenRepo()
	if err != nil {
		return false, err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return false, err
	}
	status, err := wt.Status()
	if err != nil {
		return false, err
	}
	return !status.IsClean(), nil
}

// EnsureLocalBranchAbsent returns an error if a local branch with the given
// name already exists. It is a guard used at the start of branch-creation
// commands to give a clear, early error rather than failing mid-operation.
func EnsureLocalBranchAbsent(name string) error {
	if LocalBranchExists(name) {
		return errors.Errorf("branch %q already exists locally", name)
	}
	return nil
}

// GuardCleanWorkingTree checks the working tree for uncommitted changes and
// acts according to opt:
//   - AWNANever / AWNAAlways: proceed without prompting.
//   - AWNAWarn: print warnMsg to w and proceed.
//   - AWNAAsk (default): call confirmFn; return an error if it returns false.
//
// When yes is true and opt is AWNAAsk, a descriptive error is returned instead
// of calling confirmFn, because --yes cannot safely auto-accept a dangerous
// prompt with a false default.
//
// confirmFn may be nil when opt is not AWNAAsk.
// This keeps pkg/git free of UI dependencies; callers supply the confirm func.
func GuardCleanWorkingTree(
	opt config.AWNAOptions,
	yes bool,
	w io.Writer,
	warnMsg string,
	confirmFn func(prompt string, defaultYes bool) bool,
) error {
	dirty, err := IsDirty()
	if err != nil || !dirty {
		return nil //nolint:nilerr // dirty-check failure is non-fatal; let caller proceed
	}
	switch opt {
	case config.AWNANever, config.AWNAAlways:
		return nil
	case config.AWNAWarn:
		fmt.Fprintln(w, warnMsg)
		return nil
	default: // AWNAAsk
		if yes {
			return errors.New(
				"working tree has uncommitted changes — " +
					"use --on-dirty-git=always to proceed or --on-dirty-git=never to abort cleanly",
			)
		}
		if confirmFn != nil &&
			!confirmFn("Working tree has uncommitted changes. Continue anyway?", false) {
			return errors.New("aborted: uncommitted changes")
		}
		return nil
	}
}

// UserEmail returns the git user.email config value.
func UserEmail(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "config", "user.email").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// Push pushes branch to origin using the git CLI.
// If setUpstream is true, passes --set-upstream so the remote tracking branch is created.
func Push(ctx context.Context, branch string, setUpstream bool) error {
	slog.Debug("git push", "branch", branch, "set-upstream", setUpstream)
	args := []string{"push", "origin"}
	if setUpstream {
		args = append(args, "--set-upstream")
	}
	args = append(args, branch)
	out, err := exec.CommandContext(ctx, "git", args...).CombinedOutput()
	if err != nil {
		return errors.Errorf("git push: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// CommitLog returns the one-line subject of each commit reachable from head
// but not from base, newest first. Uses the git CLI for simplicity.
func CommitLog(ctx context.Context, base, head string) ([]string, error) {
	out, err := exec.CommandContext(
		ctx,
		"git", "log", "--oneline", "--no-merges",
		fmt.Sprintf("%s..%s", base, head),
	).Output()
	if err != nil {
		return nil, errors.Wrap(err, "git log")
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var subjects []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		// strip the short SHA prefix
		if idx := strings.Index(l, " "); idx >= 0 {
			l = l[idx+1:]
		}
		subjects = append(subjects, l)
	}
	return subjects, nil
}

// BranchNameFromIssue builds a branch name from a prefix, JIRA key, and issue summary.
// Example: ("feature/", "PROJ-1234", "Fix the login bug") → "feature/PROJ-1234-fix-the-login-bug"
func BranchNameFromIssue(prefix, issueKey, summary string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(summary) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			sb.WriteRune(r)
		case r == ' ', r == '-', r == '_', r == '/':
			sb.WriteRune('-')
		}
	}
	slug := strings.Trim(sb.String(), "-")
	for strings.Contains(slug, "--") {
		slug = strings.ReplaceAll(slug, "--", "-")
	}
	if len(slug) > maxBranchSlugLen {
		slug = strings.TrimRight(slug[:maxBranchSlugLen], "-")
	}

	name := issueKey
	if slug != "" {
		name = issueKey + "-" + slug
	}
	return prefix + name
}

// ValidateBranchName returns an error if name is not a legal git branch name.
// It enforces the subset of git-check-ref-format rules that are most likely
// to trip up users in practice.
func ValidateBranchName(name string) error {
	if name == "" {
		return errors.New("branch name must not be empty")
	}
	for _, ch := range []string{" ", "~", "^", ":", "?", "*", "[", "\\", ".."} {
		if strings.Contains(name, ch) {
			return errors.Errorf("branch name %q contains illegal character %q", name, ch)
		}
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return errors.Errorf("branch name %q must not start or end with '/'", name)
	}
	if strings.HasSuffix(name, ".lock") {
		return errors.Errorf("branch name %q must not end with '.lock'", name)
	}
	if strings.HasSuffix(name, ".") {
		return errors.Errorf("branch name %q must not end with '.'", name)
	}
	if name == "@" {
		return errors.New("branch name '@' is reserved")
	}
	return nil
}

// HeadSummary returns the abbreviated SHA and subject line of HEAD.
func HeadSummary(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "log", "-1", "--pretty=%h %s").Output()
	if err != nil {
		return "", errors.Wrap(err, "git log")
	}
	return strings.TrimSpace(string(out)), nil
}

// Fetch fetches from the named remote using the git CLI.
func Fetch(ctx context.Context, remote string) error {
	slog.Debug("git fetch", "remote", remote)
	out, err := exec.CommandContext(ctx, "git", "fetch", remote).CombinedOutput()
	if err != nil {
		return errors.Errorf("git fetch %s: %s", remote, strings.TrimSpace(string(out)))
	}
	return nil
}

// DefaultRemoteBranch resolves origin/HEAD to the short remote-tracking ref
// (e.g. "origin/main"). Returns an error if origin/HEAD is not set.
func DefaultRemoteBranch(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "symbolic-ref", "refs/remotes/origin/HEAD").Output()
	if err != nil {
		return "", errors.New(
			"could not resolve origin/HEAD — run: git remote set-head origin --auto",
		)
	}
	// "refs/remotes/origin/main" → "origin/main"
	ref := strings.TrimSpace(string(out))
	return strings.TrimPrefix(ref, "refs/remotes/"), nil
}

// CreateBranchFrom creates a new local branch at startPoint without setting up
// tracking, then checks it out. startPoint may be any revision (e.g. "origin/main").
// Use this for the deploy-branch flow where a known remote ref is the explicit
// parent and the caller will push immediately after.
func CreateBranchFrom(ctx context.Context, name, startPoint string) error {
	if out, err := exec.CommandContext(ctx, "git", "branch", "--no-track", name, startPoint).
		CombinedOutput(); err != nil {
		return errors.Errorf("git branch: %s", strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "git", "checkout", name).CombinedOutput(); err != nil {
		return errors.Errorf("git checkout: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// CheckoutExisting checks out an existing local branch by name.
func CheckoutExisting(ctx context.Context, name string) error {
	out, err := exec.CommandContext(ctx, "git", "checkout", name).CombinedOutput()
	if err != nil {
		return errors.Errorf("git checkout %s: %s", name, strings.TrimSpace(string(out)))
	}
	return nil
}

// Checkout runs a plain "git checkout <name>". Unlike CheckoutExisting it does
// not require the branch to already exist locally — git will automatically
// create a local tracking branch from origin/<name> if one exists on the
// remote. Use this when the caller is happy to let git resolve the ref.
func Checkout(ctx context.Context, name string) error {
	slog.Debug("git checkout", "name", name)
	out, err := exec.CommandContext(ctx, "git", "checkout", name).CombinedOutput()
	if err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	return nil
}

// SetUpstreamTracking sets the upstream tracking reference for branch to
// origin/<branch> without pushing.
func SetUpstreamTracking(ctx context.Context, branch string) error {
	upstream := "origin/" + branch
	out, err := exec.CommandContext(ctx, "git", "branch", "--set-upstream-to", upstream, branch).
		CombinedOutput()
	if err != nil {
		return errors.Errorf(
			"git branch --set-upstream-to %s: %s",
			upstream,
			strings.TrimSpace(string(out)),
		)
	}
	return nil
}

// CreateTrackingBranch creates and checks out a new local branch from HEAD,
// passing --track so git will set up remote tracking if a matching remote
// branch already exists (the normal case for review branches).
// Use this for the review-branch flow where an origin/<name> tracking
// reference is expected to exist (or be created on first push).
func CreateTrackingBranch(ctx context.Context, name string) error {
	out, err := exec.CommandContext(ctx, "git", "checkout", "--track", "-b", name).CombinedOutput()
	if err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	return nil
}

// RemoteURLContains reports whether any configured remote URL contains substr.
func RemoteURLContains(ctx context.Context, substr string) bool {
	out, err := exec.CommandContext(ctx, "git", "remote", "-v").Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), substr)
}

// Pull fast-forwards the current branch from origin/<branch> using `git pull`.
// It is a best-effort operation; callers should warn but not fatal on error.
func Pull(ctx context.Context, branch string) error {
	out, err := exec.CommandContext(ctx, "git", "pull", "--ff-only", "origin", branch).
		CombinedOutput()
	if err != nil {
		return errors.Errorf("git pull origin %s: %s", branch, strings.TrimSpace(string(out)))
	}
	return nil
}

// GitDir returns the path to the .git directory for the current repo.
func GitDir(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--git-dir").Output()
	if err != nil {
		return "", errors.Wrap(err, "git rev-parse --git-dir")
	}
	return strings.TrimSpace(string(out)), nil
}

// RevParse resolves ref to its full commit SHA.
func RevParse(ctx context.Context, ref string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "rev-parse", ref).Output()
	if err != nil {
		return "", errors.Wrapf(err, "git rev-parse %s", ref)
	}
	return strings.TrimSpace(string(out)), nil
}

// MergeBase returns the best common ancestor commit of the two refs.
func MergeBase(ctx context.Context, a, b string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "merge-base", a, b).Output()
	if err != nil {
		return "", errors.Wrapf(err, "git merge-base %s %s", a, b)
	}
	return strings.TrimSpace(string(out)), nil
}

// CountCommitsBehind returns how many commits b is behind a
// (i.e. commits in a not reachable from b).
func CountCommitsBehind(ctx context.Context, a, b string) (int, error) {
	out, err := exec.CommandContext(ctx, "git", "rev-list", "--count", b+".."+a).Output()
	if err != nil {
		return 0, errors.Wrap(err, "git rev-list")
	}
	var n int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &n); err != nil {
		return 0, err
	}
	return n, nil
}

// IsRebaseInProgress reports whether a rebase is currently underway.
func IsRebaseInProgress() bool {
	out, err := exec.Command("git", "rev-parse", "--git-dir").Output()
	if err != nil {
		return false
	}
	gitDir := strings.TrimSpace(string(out))
	if gitDir == "" {
		return false
	}
	for _, marker := range []string{"rebase-merge", "rebase-apply"} {
		if _, err := os.Stat(gitDir + "/" + marker); err == nil {
			return true
		}
	}
	return false
}

// RebaseContinue runs git rebase --continue.
func RebaseContinue(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "git", "rebase", "--continue").CombinedOutput()
	if err != nil {
		return errors.Errorf("git rebase --continue: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// RebaseAbort runs git rebase --abort.
func RebaseAbort(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "git", "rebase", "--abort").CombinedOutput()
	if err != nil {
		return errors.Errorf("git rebase --abort: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// Rebase runs git rebase [extraArgs...] <onto>.
// extraArgs may include options like "--empty", "drop".
func Rebase(ctx context.Context, onto string, extraArgs ...string) error {
	slog.Debug("git rebase", "onto", onto)
	args := append([]string{"rebase"}, extraArgs...)
	args = append(args, onto)
	out, err := exec.CommandContext(ctx, "git", args...).CombinedOutput()
	if err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	return nil
}

// RebaseOnto runs git rebase [extraArgs...] --onto <newBase> <forkPoint>
// to replay commits after forkPoint onto newBase.
// extraArgs may include options like "--empty", "drop".
func RebaseOnto(ctx context.Context, newBase, forkPoint string, extraArgs ...string) error {
	slog.Debug("git rebase --onto", "newBase", newBase, "forkPoint", forkPoint)
	args := append([]string{"rebase"}, extraArgs...)
	args = append(args, "--onto", newBase, forkPoint)
	out, err := exec.CommandContext(ctx, "git", args...).CombinedOutput()
	if err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	return nil
}

// Stash stashes uncommitted changes. Returns the stash ref (e.g. "stash@{0}")
// or "" if the working tree was clean.
func Stash(ctx context.Context, message string) (string, error) {
	args := []string{"stash", "push", "--include-untracked", "-m", message}
	out, err := exec.CommandContext(ctx, "git", args...).CombinedOutput()
	if err != nil {
		return "", errors.Errorf("git stash: %s", strings.TrimSpace(string(out)))
	}
	msg := strings.TrimSpace(string(out))
	if strings.Contains(msg, "No local changes") {
		return "", nil
	}
	// Return the top stash ref
	refOut, err := exec.CommandContext(ctx, "git", "stash", "list", "--format=%gd", "-1").Output()
	if err != nil {
		return "stash@{0}", nil //nolint:nilerr // fall back to canonical ref when listing fails
	}
	return strings.TrimSpace(string(refOut)), nil
}

// StashPop pops the given stash ref (e.g. "stash@{0}").
func StashPop(ctx context.Context, ref string) error {
	if ref == "" {
		return nil
	}
	out, err := exec.CommandContext(ctx, "git", "stash", "pop", ref).CombinedOutput()
	if err != nil {
		return errors.Errorf("git stash pop %s: %s", ref, strings.TrimSpace(string(out)))
	}
	return nil
}

// ForcePushWithLease pushes branch to origin using --force-with-lease.
// If noVerify is true, --no-verify is also passed to skip pre-push hooks.
func ForcePushWithLease(ctx context.Context, branch string, noVerify bool) error {
	slog.Debug("git push --force-with-lease", "branch", branch, "no-verify", noVerify)
	args := []string{"push", "--force-with-lease"}
	if noVerify {
		args = append(args, "--no-verify")
	}
	args = append(args, "origin", branch)
	out, err := exec.CommandContext(ctx, "git", args...).CombinedOutput()
	if err != nil {
		return errors.Errorf("git push --force-with-lease: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// FetchAndFastForward fetches branch from origin then fast-forwards the local
// branch to match. Returns an error if the local branch has diverged.
func FetchAndFastForward(ctx context.Context, branch string) error {
	if out, err := exec.CommandContext(ctx, "git", "fetch", "origin", branch).
		CombinedOutput(); err != nil {
		return errors.Errorf("git fetch origin %s: %s", branch, strings.TrimSpace(string(out)))
	}
	out, err := exec.CommandContext(ctx, "git", "merge", "--ff-only", "origin/"+branch).
		CombinedOutput()
	if err != nil {
		return errors.Errorf(
			"fast-forward failed for %s: %s",
			branch,
			strings.TrimSpace(string(out)),
		)
	}
	return nil
}

// ListRemoteCommitsNotLocal returns one-line subjects of commits that exist on
// origin/<branch> but are not reachable from the local <branch>.
// These would be overwritten by a force-push after a rebase.
func ListRemoteCommitsNotLocal(ctx context.Context, branch string) ([]string, error) {
	out, err := exec.CommandContext(
		ctx,
		"git", "log", "--oneline",
		branch+"..origin/"+branch,
	).Output()
	if err != nil {
		return nil, errors.Wrapf(err, "git log %s..origin/%s", branch, branch)
	}
	return parseOneline(strings.TrimSpace(string(out))), nil
}

func parseOneline(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// RebaseInteractive runs git rebase -i [extraArgs...] <onto> with the user's
// editor inherited so the rebase plan can be edited.
// extraArgs may include options like "--empty", "drop".
func RebaseInteractive(ctx context.Context, onto string, extraArgs ...string) error {
	args := append([]string{"rebase", "-i"}, extraArgs...)
	args = append(args, onto)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return errors.Wrapf(err, "git rebase -i %s", onto)
	}
	return nil
}

// RebaseInteractiveOnto runs git rebase -i [extraArgs...] --onto newBase forkPoint
// with the user's editor inherited so the rebase plan can be edited.
// extraArgs may include options like "--empty", "drop".
func RebaseInteractiveOnto(
	ctx context.Context,
	newBase, forkPoint string,
	extraArgs ...string,
) error {
	args := append([]string{"rebase", "-i"}, extraArgs...)
	args = append(args, "--onto", newBase, forkPoint)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return errors.Wrapf(err, "git rebase -i --onto %s %s", newBase, forkPoint)
	}
	return nil
}

// GetBranchUpstream returns the upstream tracking reference for branch,
// abbreviated to the short ref name (e.g. "origin/main" or a local branch name).
// Returns "" if no upstream is configured or the ref cannot be resolved.
func GetBranchUpstream(ctx context.Context, branch string) string {
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--abbrev-ref",
		branch+"@{upstream}").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// SetBranchUpstream sets the upstream tracking reference for branch to upstream.
// upstream may be a local branch name or a remote ref such as "origin/main".
func SetBranchUpstream(ctx context.Context, branch, upstream string) error {
	out, err := exec.CommandContext(ctx, "git", "branch", "-u", upstream, branch).CombinedOutput()
	if err != nil {
		return errors.Errorf("git branch -u %s %s: %s",
			upstream, branch, strings.TrimSpace(string(out)))
	}
	return nil
}

// Stack helpers (GetStackParent, SetStackParent, GetStackForkPoint,
// SetStackForkPoint, StackDescendants) live in stack.go.

// DeleteLocalBranch force-deletes the named local branch.
func DeleteLocalBranch(ctx context.Context, name string) error {
	out, err := exec.CommandContext(ctx, "git", "branch", "-D", name).CombinedOutput()
	if err != nil {
		return errors.Errorf("git branch -D %s: %s", name, strings.TrimSpace(string(out)))
	}
	return nil
}

// ListLocalBranches returns the short names of all local branches, sorted alphabetically.
func ListLocalBranches() ([]string, error) {
	repo, err := OpenRepo()
	if err != nil {
		return nil, errors.Wrap(err, "opening repo")
	}
	iter, err := repo.Branches()
	if err != nil {
		return nil, errors.Wrap(err, "listing branches")
	}
	var names []string
	_ = iter.ForEach(func(ref *plumbing.Reference) error {
		names = append(names, ref.Name().Short())
		return nil
	})
	sort.Strings(names)
	return names, nil
}

// DefaultBaseBranch returns the likely base branch (main or master).
func DefaultBaseBranch() string {
	for _, candidate := range []string{"main", "master"} {
		if LocalBranchExists(candidate) {
			return candidate
		}
		// Also check remote
		if RemoteBranchExists(candidate) {
			return candidate
		}
	}
	return "main"
}
