// Package git – stack.go contains helpers for reading and writing the
// branch.<name>.stackParent and branch.<name>.stackForkPoint git-config keys
// that record stacked-PR relationships between local branches.
package git

import (
	"context"
	"os/exec"
	"strings"

	"github.com/cockroachdb/errors"
)

// GetStackParent returns the stacked parent branch recorded for branch in
// local git config as branch.<name>.stackParent. Returns "" when not set.
func GetStackParent(ctx context.Context, branch string) string {
	key := "branch." + branch + ".stackParent"
	out, err := exec.CommandContext(ctx, "git", "config", "--get", key).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// SetStackParent records parent as the stacked parent branch for branch in
// local git config as branch.<name>.stackParent. This is read by olc pr to
// determine the PR base when the branch was created off a non-default branch.
func SetStackParent(ctx context.Context, branch, parent string) error {
	key := "branch." + branch + ".stackParent"
	out, err := exec.CommandContext(ctx, "git", "config", key, parent).CombinedOutput()
	if err != nil {
		return errors.Errorf("git config %s: %s", key, strings.TrimSpace(string(out)))
	}
	return nil
}

// GetStackForkPoint returns the stored fork-point SHA for branch — the commit
// on the parent branch where branch was last rebased from. Used by restack to
// detect squash-merged parents and choose the correct rebase strategy.
func GetStackForkPoint(ctx context.Context, branch string) string {
	key := "branch." + branch + ".stackForkPoint"
	out, err := exec.CommandContext(ctx, "git", "config", "--get", key).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// SetStackForkPoint stores sha as the fork-point for branch. Called after a
// successful rebase so future restacks can detect squash-merged parents.
func SetStackForkPoint(ctx context.Context, branch, sha string) error {
	key := "branch." + branch + ".stackForkPoint"
	out, err := exec.CommandContext(ctx, "git", "config", key, sha).CombinedOutput()
	if err != nil {
		return errors.Errorf("git config %s: %s", key, strings.TrimSpace(string(out)))
	}
	return nil
}

// StackDescendants returns the ordered list of branches that transitively
// depend on root, breadth-first. It inspects all local branches' stackParent
// git config values to build the tree. root itself is not included.
func StackDescendants(ctx context.Context, root string) ([]string, error) {
	all, err := ListLocalBranches()
	if err != nil {
		return nil, err
	}
	children := make(map[string][]string)
	for _, b := range all {
		if p := GetStackParent(ctx, b); p != "" {
			children[p] = append(children[p], b)
		}
	}
	var result []string
	queue := children[root]
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		result = append(result, next)
		queue = append(queue, children[next]...)
	}
	return result, nil
}
