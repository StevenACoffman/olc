// Package workon implements the "workon" command.
// It creates a new git branch, derives the name from a JIRA issue summary,
// then assigns the issue to the current user and transitions it to In Progress.
package workon

import (
	"context"
	"fmt"
	"strings"

	gojira "github.com/andygrunwald/go-jira"
	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	"github.com/StevenACoffman/olc/pkg/config"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	jirapkg "github.com/StevenACoffman/olc/pkg/jira"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// Config holds the configuration for the workon command.
type Config struct {
	*root.Config
	Prefix  string
	Flags   *ff.FlagSet
	Command *ff.Command
}

// New creates and registers the workon command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("workon").SetParent(parent.Flags)
	cfg.Flags.StringVar(
		&cfg.Prefix,
		0,
		"prefix",
		"",
		"branch prefix override (default from ka.olc.workonPrefix or 'feature/')",
	)
	cfg.Command = &ff.Command{
		Name:      "workon",
		Usage:     "olc workon [issue-key-or-branch]",
		ShortHelp: "create a branch and start working on a JIRA issue",
		LongHelp: `Workon creates a new local branch and prepares a JIRA issue for work.

The argument can be:
  PROJ-1234    JIRA key — branch name derived from issue summary
  1234         bare number (requires ka.olc.preferredJiraProjectKey)
  https://...  JIRA URL

If no argument is given you will be prompted.

After creating the branch, workon:
  • Assigns the JIRA issue to you
  • Transitions the issue to "In Progress"`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, args []string) error {
	olcCfg := config.Load()
	cfg.NoJira = cfg.NoJira || olcCfg.NoJira
	if err := cfg.ApplyFlagOverrides(olcCfg); err != nil {
		return err
	}
	prefix := olcCfg.WorkonPrefix
	if cfg.Prefix != "" {
		prefix = cfg.Prefix
	}

	if err := gitpkg.GuardCleanWorkingTree(
		olcCfg.AbortOnDirtyGit,
		cfg.Yes,
		cfg.Stderr,
		tui.Warn("Working tree has uncommitted changes."),
		cfg.Confirm,
	); err != nil {
		return err
	}

	rawInput, err := cfg.getRawInput(args)
	if err != nil {
		return err
	}

	branchName, wc, issue, jiraKey := cfg.resolveBranchName(ctx, rawInput, prefix, olcCfg)

	fmt.Fprintf(cfg.Stdout, "  Branch: %s\n\n", tui.HighlightStyle.Render(branchName))
	if !cfg.Confirm("Create this branch?", true) {
		return errors.New("aborted")
	}

	if err := gitpkg.EnsureLocalBranchAbsent(branchName); err != nil {
		return err
	}

	if err := gitpkg.CreateBranch(branchName); err != nil {
		return errors.Wrap(err, "creating branch")
	}
	fmt.Fprintln(cfg.Stdout, tui.Success("Created branch "+branchName))

	cfg.handleJiraSideEffects(ctx, wc, issue, jiraKey)

	return nil
}

// getRawInput returns the raw user input from args or an interactive prompt.
func (cfg *Config) getRawInput(args []string) (string, error) {
	if len(args) > 0 {
		return strings.TrimSpace(strings.Join(args, " ")), nil
	}
	rawInput, err := tui.RunInputPrompt("🔍  JIRA issue key or URL", "")
	if err != nil {
		return "", errors.Wrap(err, "prompt")
	}
	if rawInput == "" {
		return "", errors.New("no issue provided")
	}
	return rawInput, nil
}

// resolveBranchName determines the branch name from the raw input, optionally
// fetching the JIRA issue summary to build a descriptive name. It returns the
// branch name, the wrapped JIRA client (nil if unavailable/skipped), the
// fetched issue (nil if not fetched), and the resolved JIRA key.
func (cfg *Config) resolveBranchName(
	ctx context.Context,
	rawInput, prefix string,
	olcCfg *config.Config,
) (branchName string, wc *jirapkg.WrappedClient, issue *gojira.Issue, jiraKey string) {
	key, jiraErr := jirapkg.NormalizeKey(rawInput, olcCfg.PreferredJiraProjectKey)

	var client *jirapkg.WrappedClient
	if jiraErr == nil && !cfg.NoJira {
		client = jirapkg.SafeConnect(cfg.Stderr)
	}

	switch {
	case jiraErr != nil:
		branchName = rawInput
		fmt.Fprintln(cfg.Stdout, tui.Info("Using as branch name directly: "+branchName))
	case cfg.NoJira:
		branchName = gitpkg.BranchNameFromIssue(prefix, key, "")
	default:
		branchName, issue = cfg.branchNameFromJira(ctx, client, prefix, key)
	}
	return branchName, client, issue, key
}

// branchNameFromJira fetches the JIRA issue and derives the branch name from
// its summary. Falls back to a key-only name if the client is nil or the fetch
// fails.
func (cfg *Config) branchNameFromJira(
	ctx context.Context,
	wc *jirapkg.WrappedClient,
	prefix, jiraKey string,
) (branchName string, issue *gojira.Issue) {
	if wc == nil {
		return gitpkg.BranchNameFromIssue(prefix, jiraKey, ""), nil
	}
	var err error
	issue, _, err = wc.Client.Issue.GetWithContext(ctx, jiraKey, nil)
	if err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not fetch issue: "+err.Error()))
		return gitpkg.BranchNameFromIssue(prefix, jiraKey, ""), nil
	}
	fmt.Fprintf(cfg.Stdout, "\n  %s  %s\n\n", tui.Bold(issue.Key), issue.Fields.Summary)
	return gitpkg.BranchNameFromIssue(prefix, jiraKey, issue.Fields.Summary), issue
}

// handleJiraSideEffects assigns the issue to the current user and transitions
// it to In Progress. Errors are logged as warnings; they do not abort the command.
func (cfg *Config) handleJiraSideEffects(
	ctx context.Context,
	wc *jirapkg.WrappedClient,
	issue *gojira.Issue,
	jiraKey string,
) {
	if wc == nil || issue == nil {
		return
	}
	if err := jirapkg.AssignIssueToSelf(
		ctx,
		cfg.Stdout,
		wc.Client,
		issue,
		jiraKey,
	); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not assign issue: "+err.Error()))
	}
	if err := jirapkg.MoveIssueToInProgress(
		ctx,
		cfg.Stdout,
		wc.Client,
		issue,
		jiraKey,
	); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not transition issue: "+err.Error()))
	}
}
