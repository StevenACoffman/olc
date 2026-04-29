// Package root defines the root configuration for the CLI.
package root

import (
	"fmt"
	"io"
	"os"

	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/pkg/config"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// Config holds shared I/O writers and the root ff.Command.
// All subcommand configs embed *Config to inherit these.
type Config struct {
	Stdout io.Writer
	Stderr io.Writer
	Stdin  io.Reader
	// NoJira skips JIRA status transitions. Set via --no-jira flag (inherited
	// by all subcommands) or by the ka.olc.noJira git config key. Commands
	// that read config.Load() should OR this with olcCfg.NoJira to honour the
	// git-config override:  cfg.Config.NoJira = cfg.Config.NoJira || olcCfg.NoJira
	NoJira bool
	// Yes auto-accepts all Confirm prompts, returning the default answer.
	// Set via --yes flag (inherited by all subcommands).
	Yes bool
	// Verbose enables debug-level logging (git commands, API calls, config
	// values resolved). Set via --verbose flag (inherited by all subcommands).
	Verbose                bool
	OnDirtyGit             string // --on-dirty-git       (ka.olc.abortOnDirtyGit)
	OnUntrackedFiles       string // --on-untracked-files  (ka.olc.abortOnUntrackedFiles)
	OnBehindUpstream       string // --on-behind-upstream  (ka.olc.abortOnBehindUpstream)
	Quiet                  bool   // --quiet               (ka.olc.quiet)
	JiraProject            string // --jira-project        (ka.olc.preferredJiraProjectKey)
	StoryPointsField       string // --story-points-field  (ka.olc.storyPointsField)
	SmartJiraSkipping      bool   // --smart-jira-skip     (ka.olc.smartJiraSkipping)
	WarnBeforeGitHubUpdate bool   // --warn-before-github-update (ka.olc.warnBeforeUpdatingGitHubMessage)
	ShowTips               bool   // --show-tips           (ka.olc.showTips)
	TargetBranches         string // --target-branches     (ka.olc.targetBranches, comma-separated)
	Flags                  *ff.FlagSet
	Command                *ff.Command
}

// Confirm prints prompt and returns the user's response.
// If --yes was passed, it returns defaultYes immediately without prompting.
// All commands should call cfg.Confirm instead of tui.ConfirmSimple directly
// so that --yes works uniformly.
func (cfg *Config) Confirm(prompt string, defaultYes bool) bool {
	if cfg.Yes {
		return defaultYes
	}
	r := cfg.Stdin
	if r == nil {
		r = os.Stdin
	}
	return tui.ConfirmSimple(cfg.Stdout, r, prompt, defaultYes)
}

// ApplyFlagOverrides patches olcCfg with any CLI flag overrides set on the root
// flagset. Call this after config.Load() in each command that uses olcCfg.
// Returns an error if any flag value is not a valid enum member.
func (cfg *Config) ApplyFlagOverrides(olcCfg *config.Config) error {
	if cfg.OnDirtyGit != "" {
		if !config.ValidAWNA(cfg.OnDirtyGit) {
			return fmt.Errorf(
				"--on-dirty-git: invalid value %q (want always|warn|never|ask)",
				cfg.OnDirtyGit,
			)
		}
		olcCfg.AbortOnDirtyGit = config.AWNAOptions(cfg.OnDirtyGit)
	}
	if cfg.OnUntrackedFiles != "" {
		if !config.ValidAWNA(cfg.OnUntrackedFiles) {
			return fmt.Errorf(
				"--on-untracked-files: invalid value %q (want always|warn|never|ask)",
				cfg.OnUntrackedFiles,
			)
		}
		olcCfg.AbortOnUntrackedFiles = config.AWNAOptions(cfg.OnUntrackedFiles)
	}
	if cfg.OnBehindUpstream != "" {
		if !config.ValidAWNA(cfg.OnBehindUpstream) {
			return fmt.Errorf(
				"--on-behind-upstream: invalid value %q (want always|warn|never|ask)",
				cfg.OnBehindUpstream,
			)
		}
		olcCfg.AbortOnBehindUpstream = config.AWNAOptions(cfg.OnBehindUpstream)
	}
	if cfg.JiraProject != "" {
		olcCfg.PreferredJiraProjectKey = cfg.JiraProject
	}
	if cfg.StoryPointsField != "" {
		olcCfg.StoryPointsField = cfg.StoryPointsField
	}
	if cfg.SmartJiraSkipping {
		olcCfg.SmartJiraSkipping = true
	}
	if cfg.WarnBeforeGitHubUpdate {
		olcCfg.WarnBeforeUpdatingGitHubMessage = true
	}
	if cfg.Quiet {
		olcCfg.Quiet = true
	}
	// ShowTips: ff-managed value is always authoritative (default true).
	olcCfg.ShowToolTips = cfg.ShowTips
	// TargetBranches: only override when the user explicitly set a non-default value.
	if cfg.TargetBranches != "" {
		if branches := config.SplitTrimCSV(cfg.TargetBranches); len(branches) > 0 {
			olcCfg.TargetBranches = branches
		}
	}
	return nil
}

// New returns a new root Config with the given I/O writers.
func New(stdout, stderr io.Writer) *Config {
	var cfg Config
	cfg.Stdout = stdout
	cfg.Stderr = stderr
	cfg.ShowTips = true // default: show tips (matches TypeScript default)
	cfg.Flags = ff.NewFlagSet("olc")
	cfg.Flags.BoolVar(&cfg.NoJira, 0, "no-jira",
		"skip JIRA status transitions (ka.olc.noJira)")
	cfg.Flags.BoolVar(&cfg.Yes, 0, "yes",
		"auto-accept all confirmation prompts (uses the default answer)")
	cfg.Flags.BoolVar(&cfg.Verbose, 0, "verbose",
		"enable debug-level output (git commands, API calls, config values)")
	cfg.Flags.StringVar(
		&cfg.OnDirtyGit,
		0,
		"on-dirty-git",
		"",
		"when working tree has uncommitted changes: always|warn|never|ask (ka.olc.abortOnDirtyGit; default: warn)",
	)
	cfg.Flags.StringVar(
		&cfg.OnUntrackedFiles,
		0,
		"on-untracked-files",
		"",
		"when working tree has untracked files: always|warn|never|ask (ka.olc.abortOnUntrackedFiles; default: warn)",
	)
	cfg.Flags.StringVar(
		&cfg.OnBehindUpstream,
		0,
		"on-behind-upstream",
		"",
		"when local branch is behind upstream: always|warn|never|ask (ka.olc.abortOnBehindUpstream; default: warn)",
	)
	cfg.Flags.BoolVar(&cfg.Quiet, 0, "quiet",
		"suppress informational output (ka.olc.quiet)")
	cfg.Flags.StringVar(&cfg.JiraProject, 0, "jira-project", "",
		"default JIRA project key for bare issue numbers (ka.olc.preferredJiraProjectKey)")
	cfg.Flags.StringVar(&cfg.StoryPointsField, 0, "story-points-field", "",
		"JIRA custom field name for story points (ka.olc.storyPointsField)")
	cfg.Flags.BoolVar(
		&cfg.SmartJiraSkipping,
		0,
		"smart-jira-skip",
		"skip JIRA operations when the issue is already in the target state (ka.olc.smartJiraSkipping)",
	)
	cfg.Flags.BoolVar(
		&cfg.WarnBeforeGitHubUpdate,
		0,
		"warn-before-github-update",
		"prompt before overwriting a PR title or body on GitHub (ka.olc.warnBeforeUpdatingGitHubMessage)",
	)
	cfg.Flags.BoolVar(&cfg.ShowTips, 0, "show-tips",
		"show a random tip at command startup (ka.olc.showTips; default: true)")
	cfg.Flags.StringVar(&cfg.TargetBranches, 0, "target-branches", "main,master",
		"comma-separated list of known valid PR base/land-target branches (ka.olc.targetBranches)")
	cfg.Command = &ff.Command{
		Name:      "olc",
		Usage:     "olc <SUBCOMMAND> ...",
		ShortHelp: "git workflow automation: branches, pull requests, and JIRA",
		LongHelp: "Olc (Our Lovely CLI) automates the day-to-day git workflow:\n" +
			"creating branches, writing commit messages, opening pull requests,\n" +
			"landing them, and keeping JIRA issues in sync throughout.",
		Flags: cfg.Flags,
	}
	return &cfg
}
