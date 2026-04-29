// Package commitment implements the "commitment" CLI command.
// It guides the user through building a formatted git commit message
// with a gitmoji, JIRA issue reference, one-line summary, extended
// description, and test plan.
package commitment

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	"github.com/StevenACoffman/olc/pkg/config"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	"github.com/StevenACoffman/olc/pkg/gitmoji"
	jirapkg "github.com/StevenACoffman/olc/pkg/jira"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// commitResult holds the values collected during the interactive form.
type commitResult struct {
	Emoji    string
	Issue    string
	Summary  string
	Body     string
	TestPlan string
}

// emojiItem implements list.DefaultItem for gitmoji entries.
type emojiItem struct{ g gitmoji.Gitmoji }

// Config holds the configuration for the commitment command.
type Config struct {
	*root.Config
	Emoji    string
	Issue    string
	Summary  string
	Body     string
	TestPlan string
	Flags    *ff.FlagSet
	Command  *ff.Command
}

// formComponents holds all the interactive input components used in the form.
type formComponents struct {
	emojiList    list.Model
	issueInput   textinput.Model
	summaryInput textinput.Model
	bodyTA       textarea.Model
	testPlanTA   textarea.Model
}

// New creates and registers the commitment command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("commitment").SetParent(parent.Flags)
	cfg.Flags.StringVar(
		&cfg.Emoji,
		0,
		"emoji",
		"",
		"gitmoji emoji or code (e.g. ✨ or :sparkles:); skips emoji picker",
	)
	cfg.Flags.StringVar(
		&cfg.Issue,
		0,
		"issue",
		"",
		"JIRA issue key (e.g. PROJ-1234); skips issue prompt",
	)
	cfg.Flags.StringVar(
		&cfg.Summary,
		0,
		"summary",
		"",
		"one-line commit summary; skips TUI when provided",
	)
	cfg.Flags.StringVar(&cfg.Body, 0, "body", "", "extended description (optional)")
	cfg.Flags.StringVar(&cfg.TestPlan, 0, "test-plan", "", "test plan (optional)")
	cfg.Command = &ff.Command{
		Name:      "commitment",
		Usage:     "olc commitment [FLAGS] [-- git-commit-flags]",
		ShortHelp: "interactively build a formatted commit message",
		LongHelp: "Commitment guides you through selecting a gitmoji, entering a JIRA\n" +
			"issue reference, writing a one-line summary, an optional extended\n" +
			"description, and an optional test plan, then runs git commit.\n\n" +
			"When --summary is provided, the TUI is skipped entirely.\n\n" +
			"Any arguments after '--' are passed directly to git commit.",
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, args []string) error {
	olcCfg := config.Load()
	var result *commitResult
	if cfg.Summary != "" {
		// Non-interactive path: infer JIRA key from branch when not supplied via flag.
		issue := cfg.Issue
		if issue == "" {
			branch, branchErr := gitpkg.CurrentBranch()
			if branchErr != nil {
				fmt.Fprintln(
					cfg.Stderr,
					tui.Warn("Could not read branch for JIRA key: "+branchErr.Error()),
				)
			}
			issue = jirapkg.ParseFromBranchName(branch, olcCfg.WorkonPrefix)
		}
		result = &commitResult{
			Emoji:    cfg.Emoji,
			Issue:    issue,
			Summary:  cfg.Summary,
			Body:     cfg.Body,
			TestPlan: cfg.TestPlan,
		}
	} else {
		var err error
		result, err = runUI(ctx, cfg.Emoji, cfg.Issue, olcCfg.WorkonPrefix)
		if err != nil {
			return err
		}
		if result == nil {
			fmt.Fprintln(cfg.Stdout, "Cancelled.")
			return nil
		}
	}

	msg := buildMessage(result)

	gitArgs := append([]string{"commit"}, args...)
	gitArgs = append(gitArgs, "-m", msg)
	cmd := exec.CommandContext(ctx, "git", gitArgs...)
	cmd.Stdin = cfg.Stdin
	cmd.Stdout = cfg.Stdout
	cmd.Stderr = cfg.Stderr
	return errors.Wrap(cmd.Run(), "git commit")
}

func buildMessage(r *commitResult) string {
	var sb strings.Builder
	if r.Emoji != "" {
		sb.WriteString(r.Emoji)
		sb.WriteString(" ")
	}
	sb.WriteString(r.Summary)

	if r.Body != "" {
		sb.WriteString("\n\n")
		sb.WriteString(r.Body)
	}

	issue := r.Issue
	if issue == "" {
		issue = `"none"`
	}
	sb.WriteString("\n\nIssue: ")
	sb.WriteString(issue)

	if r.TestPlan != "" {
		sb.WriteString("\n\nTest plan:\n\n")
		sb.WriteString(r.TestPlan)
	}
	sb.WriteString("\n")
	return sb.String()
}

// ─── Bubbletea model ──────────────────────────────────────────────────────────

func (e emojiItem) FilterValue() string { return e.g.Description + " " + e.g.Code }

func (e emojiItem) Title() string {
	if e.g.Emoji == "" {
		return e.g.Description
	}
	return e.g.Emoji + "  " + e.g.Description
}
func (e emojiItem) Description() string { return e.g.Code }

// buildComponents initialises all the bubbletea input components.
func buildComponents() formComponents {
	items := make([]list.Item, len(gitmoji.Gitmojis))
	for i, g := range gitmoji.Gitmojis {
		items[i] = emojiItem{g: g}
	}
	delegate := list.NewDefaultDelegate()
	delegate.Styles.SelectedTitle = tui.SelectedItemStyle
	delegate.Styles.SelectedDesc = tui.SelectedItemStyle.
		Foreground(lipgloss.Color("244")).
		Bold(false)
	emojiList := list.New(items, delegate, 70, 16)
	emojiList.Title = "Select commit emoji  (/ to filter, ↑↓ to move, Enter to choose)"
	emojiList.SetShowStatusBar(true)
	emojiList.SetFilteringEnabled(true)
	emojiList.Styles.Title = tui.TitleStyle

	issueInput := textinput.New()
	issueInput.Placeholder = "e.g. PROJ-1234  (leave blank for none)"
	issueInput.CharLimit = 40

	summaryInput := textinput.New()
	summaryInput.Placeholder = "One-line commit summary (≤72 chars)"
	summaryInput.CharLimit = 72

	bodyTA := textarea.New()
	bodyTA.Placeholder = "Extended description (optional)"
	bodyTA.SetWidth(70)
	bodyTA.SetHeight(6)
	bodyTA.CharLimit = 4000

	testPlanTA := textarea.New()
	testPlanTA.Placeholder = "Test plan (optional)"
	testPlanTA.SetWidth(70)
	testPlanTA.SetHeight(6)
	testPlanTA.CharLimit = 4000

	return formComponents{
		emojiList:    emojiList,
		issueInput:   issueInput,
		summaryInput: summaryInput,
		bodyTA:       bodyTA,
		testPlanTA:   testPlanTA,
	}
}

// buildEmojiStep returns the emoji-picker FormStepDef (used when no default emoji is set).
func buildEmojiStep(c *formComponents, result *commitResult) tui.FormStepDef {
	return tui.FormStepDef{
		Focus: func() tea.Cmd { return nil },
		TryAdvance: func(key tea.KeyPressMsg) bool {
			if key.String() != "enter" {
				return false
			}
			if c.emojiList.FilterState() == list.Filtering {
				return false // let the list handle Enter during filtering
			}
			if item, ok := c.emojiList.SelectedItem().(emojiItem); ok {
				result.Emoji = item.g.Emoji
			}
			return true
		},
		Update: func(msg tea.Msg) tea.Cmd {
			var cmd tea.Cmd
			c.emojiList, cmd = c.emojiList.Update(msg)
			return cmd
		},
		Resize: func(w, h int) {
			c.emojiList.SetWidth(w - 4)
			c.emojiList.SetHeight(h - 8)
		},
		View: func() string { return "\n" + c.emojiList.View() + "\n" },
	}
}

// buildIssueStep returns the JIRA issue key FormStepDef.
func buildIssueStep(c *formComponents, result *commitResult) tui.FormStepDef {
	return tui.FormStepDef{
		Focus: c.issueInput.Focus,
		TryAdvance: func(key tea.KeyPressMsg) bool {
			if key.String() != "enter" {
				return false
			}
			result.Issue = strings.TrimSpace(c.issueInput.Value())
			return true
		},
		Update: func(msg tea.Msg) tea.Cmd {
			var cmd tea.Cmd
			c.issueInput, cmd = c.issueInput.Update(msg)
			return cmd
		},
		View: func() string {
			return fmt.Sprintf(
				"\n%s\n\n%s\n\n%s\n",
				tui.TitleStyle.Render("📝  JIRA issue"),
				tui.BoxStyle.Render(c.issueInput.View()),
				tui.SubtleStyle.Render("Enter to confirm · leave blank for none"),
			)
		},
	}
}

// buildTextSteps returns the summary, body, and test-plan FormStepDefs.
func buildTextSteps(c *formComponents, result *commitResult) []tui.FormStepDef {
	summaryStep := tui.FormStepDef{
		Focus: c.summaryInput.Focus,
		TryAdvance: func(key tea.KeyPressMsg) bool {
			if key.String() != "enter" {
				return false
			}
			s := strings.TrimSpace(c.summaryInput.Value())
			if s == "" {
				return false // require a non-empty summary
			}
			result.Summary = s
			return true
		},
		Update: func(msg tea.Msg) tea.Cmd {
			var cmd tea.Cmd
			c.summaryInput, cmd = c.summaryInput.Update(msg)
			return cmd
		},
		View: func() string {
			return fmt.Sprintf(
				"\n%s\n\n%s\n\n%s\n",
				tui.TitleStyle.Render("🤔  One-line summary"),
				tui.BoxStyle.Render(c.summaryInput.View()),
				tui.SubtleStyle.Render("Enter to confirm (required)"),
			)
		},
	}

	bodyStep := tui.FormStepDef{
		Focus: c.bodyTA.Focus,
		TryAdvance: func(key tea.KeyPressMsg) bool {
			switch key.String() {
			case "ctrl+d", "esc":
				result.Body = strings.TrimSpace(c.bodyTA.Value())
				return true
			}
			return false
		},
		Update: func(msg tea.Msg) tea.Cmd {
			var cmd tea.Cmd
			c.bodyTA, cmd = c.bodyTA.Update(msg)
			return cmd
		},
		Resize: func(w, _ int) { c.bodyTA.SetWidth(w - 6) },
		View: func() string {
			return fmt.Sprintf(
				"\n%s\n\n%s\n\n%s\n",
				tui.TitleStyle.Render("✍️   Extended description  (optional)"),
				tui.BoxStyle.Render(c.bodyTA.View()),
				tui.SubtleStyle.Render("Ctrl+D or Esc when done · or just skip"),
			)
		},
	}

	testPlanStep := tui.FormStepDef{
		Focus: c.testPlanTA.Focus,
		TryAdvance: func(key tea.KeyPressMsg) bool {
			switch key.String() {
			case "ctrl+d", "esc":
				result.TestPlan = strings.TrimSpace(c.testPlanTA.Value())
				return true
			}
			return false
		},
		Update: func(msg tea.Msg) tea.Cmd {
			var cmd tea.Cmd
			c.testPlanTA, cmd = c.testPlanTA.Update(msg)
			return cmd
		},
		Resize: func(w, _ int) { c.testPlanTA.SetWidth(w - 6) },
		View: func() string {
			return fmt.Sprintf(
				"\n%s\n\n%s\n\n%s\n",
				tui.TitleStyle.Render("⚗️   Test plan  (optional)"),
				tui.BoxStyle.Render(c.testPlanTA.View()),
				tui.SubtleStyle.Render("Ctrl+D or Esc when done · or just skip"),
			)
		},
	}

	return []tui.FormStepDef{summaryStep, bodyStep, testPlanStep}
}

func runUI(
	ctx context.Context,
	defaultEmoji, defaultIssue, workonPrefix string,
) (*commitResult, error) {
	branch, _ := gitpkg.CurrentBranch()
	if defaultIssue == "" {
		defaultIssue = jirapkg.ParseFromBranchName(branch, workonPrefix)
	}

	var result commitResult

	c := buildComponents()
	c.issueInput.SetValue(defaultIssue)

	if defaultEmoji != "" {
		result.Emoji = defaultEmoji
	}

	var steps []tui.FormStepDef
	if defaultEmoji == "" {
		steps = append(steps, buildEmojiStep(&c, &result))
	}
	if defaultIssue == "" {
		steps = append(steps, buildIssueStep(&c, &result))
	} else {
		result.Issue = defaultIssue
	}
	steps = append(steps, buildTextSteps(&c, &result)...)

	m := tui.NewFormModel(steps)
	p := tea.NewProgram(m, tea.WithContext(ctx))
	res, err := p.Run()
	if err != nil {
		return nil, errors.Wrap(err, "running commitment UI")
	}
	final := res.(tui.FormModel)
	if final.Cancelled {
		return nil, nil //nolint:nilnil // nil + nil = user cancelled; callers check pointer
	}
	return &result, nil
}
