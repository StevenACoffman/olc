// Package pr implements the "pr" (pull-request) command.
// It pushes the current branch and creates a GitHub pull request, optionally
// triggering JIRA status transitions.
package pr

import (
	"context"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	"github.com/StevenACoffman/olc/cmd/version"
	"github.com/StevenACoffman/olc/pkg/config"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	ghpkg "github.com/StevenACoffman/olc/pkg/github"
	jirapkg "github.com/StevenACoffman/olc/pkg/jira"
	"github.com/StevenACoffman/olc/pkg/reviewers"
	"github.com/StevenACoffman/olc/pkg/tui"
)

const prLongHelp = `Pr pushes the current branch to origin and opens a pull request on GitHub.

Steps:
  1. Push branch to origin (timing controlled by ka.pr.pushFirst or --push-first)
  2. Prompt for PR title (pre-filled from recent commit subjects; skipped with --title)
  3. Prompt for PR body (pre-filled from commits when ka.prMessage.summaryFromCommits=true)
  4. Create or update pull request (use --update to non-interactively update an existing PR)
  5. Request reviews (--rr)
  6. Transition JIRA issue to "In Review" (unless --no-jira)
  7. Open browser (controlled by ka.pr.browse: always|never|ask)

Note: if an open PR already exists and --yes is passed without --update, the command
errors rather than silently doing nothing.

PR flows (mutually exclusive; auto-detected from branch name if no flag given):
  --feature-branch   Integration Branch flow — labels: integration-branch, feature-branch
  --deploy-branch    Deploy Branch flow     — labels: integration-branch, deploy-branch
  --queue / -q       Merge Queue flow       — labels: integration-branch, merge-queue
  (default)          Normal Development Branch flow — no integration-branch labels

Branch name auto-detection (when no flow flag is given):
  feature/* → feature-branch flow
  deploy/* or response/* → deploy-branch flow`

const (
	prFlowNormal        prFlow = "normal"
	prFlowFeatureBranch prFlow = "feature-branch"
	prFlowDeployBranch  prFlow = "deploy-branch"
	prFlowMergeQueue    prFlow = "merge-queue"
)

type prInput struct {
	title string
	body  string
}

// prFlow is the pull-request workflow, mirroring the TypeScript PullRequestFlow type.
type prFlow string

// Config holds the configuration for the pr command.
type Config struct {
	*root.Config
	Draft                       bool
	Base                        string
	Title                       string
	Body                        string
	Update                      bool
	Reviewers                   string
	Audit                       bool
	NoPush                      bool
	PushFirst                   string // --push-first  (ka.pr.pushFirst: always|never|ask)
	PreserveTracking            bool   // --preserve-tracking (ka.pr.preserveTracking)
	AllowRemotesAsBase          bool   // --allow-remotes-as-base (ka.pr.allowRemotesAsBase)
	Browse                      string // --browse (ka.pr.browse: always|never|ask)
	SummaryFromCommits          bool   // --summary-from-commits (ka.prMessage.summaryFromCommits)
	SummaryFromCommitsThreshold int    // --summary-from-commits-threshold (ka.prMessage.summaryFromCommitsThreshold)
	FeatureBranch               bool
	DeployBranch                bool
	Queue                       bool
	Flags                       *ff.FlagSet
	Command                     *ff.Command
}

// prGetterResult is the minimal interface satisfied by both gogithub.PullRequest
// (returned by CreatePR/GetOpenPRForBranch) and simplePR (update path).
type prGetterResult interface {
	GetNumber() int
	GetHTMLURL() string
	GetTitle() string
	GetBody() string
}

// simplePR is a minimal prGetterResult for the update-existing-PR path.
// GetTitle and GetBody return "" because they are never called on this type.
type simplePR struct {
	number  int
	htmlURL string
}

// prSetup holds the resolved state gathered before the push/TUI steps.
type prSetup struct {
	branch         string
	base           string
	flow           prFlow
	commits        []string
	suggestedTitle string
	existingPR     prGetterResult
}

// New creates and registers the pr command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("pr").SetParent(parent.Flags)
	cfg.Flags.BoolVar(&cfg.Draft, 0, "draft", "create as a draft pull request")
	// Note: -b means --base (PR base branch) here; in restack -b means --branch (start branch).
	cfg.Flags.StringVar(&cfg.Base, 'b', "base", "", "base branch (default: repo default branch)")
	cfg.Flags.StringVar(
		&cfg.Title,
		't',
		"title",
		"",
		"PR title; skips the title prompt when provided",
	)
	cfg.Flags.StringVar(
		&cfg.Body,
		0,
		"body",
		"",
		"PR body; skips the body prompt when provided (use with --title)",
	)
	cfg.Flags.BoolVar(
		&cfg.Update,
		'u',
		"update",
		"update an existing PR's title and body without prompting; requires --title",
	)
	cfg.Flags.StringVar(
		&cfg.Reviewers,
		0,
		"rr",
		"",
		"comma-separated list of reviewer GitHub logins",
	)
	cfg.Flags.BoolVar(&cfg.Audit, 0, "audit", "mark pull request as an audit")
	cfg.Flags.BoolVar(&cfg.NoPush, 0, "no-push", "skip pushing the branch")
	cfg.Flags.StringVar(&cfg.PushFirst, 0, "push-first", "ask",
		"push branch before title/body prompt: always|never|ask (ka.pr.pushFirst)")
	cfg.Flags.BoolVar(&cfg.PreserveTracking, 0, "preserve-tracking",
		"do not set upstream tracking when pushing (ka.pr.preserveTracking)")
	cfg.Flags.BoolVar(&cfg.AllowRemotesAsBase, 0, "allow-remotes-as-base",
		"allow remote tracking branches as PR base (ka.pr.allowRemotesAsBase)")
	cfg.Flags.StringVar(&cfg.Browse, 0, "browse", "ask",
		"open PR in browser after creation: always|never|ask (ka.pr.browse)")
	cfg.SummaryFromCommits = true
	cfg.Flags.BoolVar(
		&cfg.SummaryFromCommits,
		0,
		"summary-from-commits",
		"populate PR body ## Summary: from commit subjects (ka.prMessage.summaryFromCommits; default: true)",
	)
	cfg.Flags.IntVar(
		&cfg.SummaryFromCommitsThreshold,
		0,
		"summary-from-commits-threshold",
		0,
		"min commit message length to include in summary (ka.prMessage.summaryFromCommitsThreshold)",
	)
	cfg.Flags.BoolVar(
		&cfg.FeatureBranch,
		0,
		"feature-branch",
		"use the integration-branch (🔶 feature branch) PR flow; conflicts with --deploy-branch, --queue, --audit",
	)
	cfg.Flags.BoolVar(
		&cfg.DeployBranch,
		0,
		"deploy-branch",
		"use the integration-branch (🔶 deploy branch) PR flow; conflicts with --feature-branch, --queue, --audit",
	)
	cfg.Flags.BoolVar(&cfg.Queue, 'q', "queue",
		"use the merge-queue PR flow; conflicts with --feature-branch, --deploy-branch, --audit")
	cfg.Command = &ff.Command{
		Name:      "pr",
		Usage:     "olc pr [FLAGS]",
		ShortHelp: "create a GitHub pull request for the current branch",
		LongHelp:  prLongHelp,
		Flags:     cfg.Flags,
		Exec:      cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (s *simplePR) GetNumber() int     { return s.number }
func (s *simplePR) GetHTMLURL() string { return s.htmlURL }
func (s *simplePR) GetTitle() string   { return "" }
func (s *simplePR) GetBody() string    { return "" }

// validateFlags checks ANA option values and mutually exclusive flow flags.
func (cfg *Config) validateFlags() error {
	if !config.ValidANA(cfg.PushFirst) {
		return fmt.Errorf("--push-first: invalid value %q (want always|never|ask)", cfg.PushFirst)
	}
	if !config.ValidANA(cfg.Browse) {
		return fmt.Errorf("--browse: invalid value %q (want always|never|ask)", cfg.Browse)
	}
	flowFlagCount := 0
	if cfg.FeatureBranch {
		flowFlagCount++
	}
	if cfg.DeployBranch {
		flowFlagCount++
	}
	if cfg.Queue {
		flowFlagCount++
	}
	if cfg.Audit {
		flowFlagCount++
	}
	if flowFlagCount > 1 {
		return errors.New(
			"--feature-branch, --deploy-branch, --queue, and --audit are mutually exclusive",
		)
	}
	return nil
}

// doPush pushes the current branch to origin, optionally setting upstream tracking.
func (cfg *Config) doPush(ctx context.Context, branch string) error {
	fmt.Fprintln(cfg.Stdout, "  Pushing branch…")
	setUpstream := !cfg.PreserveTracking && !gitpkg.RemoteBranchExists(branch)
	if err := gitpkg.Push(ctx, branch, setUpstream); err != nil {
		return errors.Wrap(err, "pushing branch")
	}
	fmt.Fprintln(cfg.Stdout, tui.Success("Pushed "+branch))
	return nil
}

// createOrUpdatePR creates a new PR or updates an existing one, returning a common interface.
// When existingNum > 0 the PR is updated; otherwise a new PR is created.
func (cfg *Config) createOrUpdatePR(
	ctx context.Context,
	ghClient *ghpkg.Client,
	existingNum int,
	existingURL string,
	input *prInput,
	body, branch, base string,
) (prGetterResult, error) {
	if existingNum > 0 {
		if err := ghClient.UpdatePR(ctx, existingNum, input.title, body); err != nil {
			return nil, errors.Wrap(err, "updating PR")
		}
		return &simplePR{number: existingNum, htmlURL: existingURL}, nil
	}
	created, err := ghClient.CreatePR(ctx, input.title, body, branch, base, cfg.Draft)
	if err != nil {
		return nil, errors.Wrap(err, "creating PR")
	}
	return created, nil
}

// handleReviewersAndLabels requests reviewers and applies labels to the PR.
func (cfg *Config) handleReviewersAndLabels(
	ctx context.Context,
	ghClient *ghpkg.Client,
	prNum int,
	flow prFlow,
) {
	if cfg.Reviewers != "" {
		logins, teams := reviewers.ResolveCSV(cfg.Reviewers)
		if err := ghClient.RequestReviewers(ctx, prNum, logins, teams); err != nil {
			fmt.Fprintln(cfg.Stderr, tui.Warn("Could not request reviewers: "+err.Error()))
		} else {
			fmt.Fprintln(cfg.Stdout, tui.Success("Requested review from "+cfg.Reviewers))
		}
	}

	labels := []string{"olc-" + version.Version}
	if cfg.Audit {
		labels = append(labels, "audit")
	}
	if flow != prFlowNormal {
		labels = append(labels, ghpkg.IntegrationBranchLabel, string(flow))
	}
	if err := ghClient.AddLabels(ctx, prNum, labels); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not add labels: "+err.Error()))
	}
}

// handleJIRAAndBrowse transitions the JIRA issue and optionally opens the browser.
func (cfg *Config) handleJIRAAndBrowse(
	ctx context.Context,
	jiraWC *jirapkg.WrappedClient,
	jiraKey, prURL string,
) {
	if jiraWC != nil {
		if err := jirapkg.TransitionTo(
			ctx,
			jiraWC.Client,
			jiraKey,
			jirapkg.StatusInReview,
		); err != nil {
			fmt.Fprintln(cfg.Stderr, tui.Warn("JIRA transition: "+err.Error()))
		} else {
			fmt.Fprintln(cfg.Stdout, tui.Success("Moved "+jiraKey+" → "+jirapkg.StatusInReview))
		}
	}

	switch config.ANAOptions(cfg.Browse) {
	case config.ANAAlways:
		if err := tui.OpenBrowser(prURL); err != nil {
			fmt.Fprintln(cfg.Stderr, tui.Warn("Could not open browser: "+err.Error()))
		}
	case config.ANANever:
		// never open
	default: // ANAAsk
		if cfg.Confirm("Open in browser?", true) {
			if err := tui.OpenBrowser(prURL); err != nil {
				fmt.Fprintln(cfg.Stderr, tui.Warn("Could not open browser: "+err.Error()))
			}
		}
	}
}

// resolveFlow determines the PR flow from flags, existing PR labels, and branch name.
// existingLabels contains the label names from any open PR for this branch (nil if none).
func (cfg *Config) resolveFlow(existingLabels []string, branch string) prFlow {
	hasLabel := func(label string) bool {
		for _, l := range existingLabels {
			if l == label {
				return true
			}
		}
		return false
	}
	switch {
	case cfg.FeatureBranch:
		return prFlowFeatureBranch
	case cfg.DeployBranch:
		return prFlowDeployBranch
	case cfg.Queue:
		return prFlowMergeQueue
	case hasLabel(string(prFlowFeatureBranch)):
		return prFlowFeatureBranch
	case hasLabel(string(prFlowDeployBranch)):
		return prFlowDeployBranch
	case hasLabel(string(prFlowMergeQueue)):
		return prFlowMergeQueue
	case strings.HasPrefix(branch, "feature/"):
		return prFlowFeatureBranch
	case strings.HasPrefix(branch, "deploy/"), strings.HasPrefix(branch, "response/"):
		return prFlowDeployBranch
	}
	return prFlowNormal
}

// resolveBase determines base branch and prints the Base: line; returns base branch name.
func (cfg *Config) resolveBase(ctx context.Context, ghClient *ghpkg.Client, branch string) string {
	base := cfg.Base
	var stackParent string
	if base == "" {
		stackParent = gitpkg.GetStackParent(ctx, branch)
		if stackParent != "" {
			base = stackParent
		}
	}
	if base == "" {
		var err error
		base, err = ghClient.GetDefaultBranch(ctx)
		if err != nil {
			base = gitpkg.DefaultBaseBranch()
		}
	}
	if stackParent != "" {
		parentPR, _ := ghClient.GetOpenPRForBranch(ctx, stackParent)
		if parentPR != nil {
			fmt.Fprintf(cfg.Stdout, "  Base:   %s  %s stacked on %s\n\n",
				tui.Bold(base), tui.Subtle("↑"), tui.PRNum(parentPR.GetNumber()))
		} else {
			fmt.Fprintf(cfg.Stdout, "  Base:   %s  %s\n\n", tui.Bold(base), tui.Subtle("(stacked)"))
		}
	} else {
		fmt.Fprintf(cfg.Stdout, "  Base:   %s\n\n", tui.Bold(base))
	}
	return base
}

// handleExistingPR prints the existing PR info and asks whether to update it.
// Returns (proceed, error): proceed=false means the user cancelled.
func (cfg *Config) handleExistingPR(existing prGetterResult) (bool, error) {
	fmt.Fprintf(cfg.Stdout, "\n  %s  Open PR already exists: %s\n\n  %s\n\n",
		tui.PRNum(existing.GetNumber()),
		tui.Bold(existing.GetTitle()),
		tui.URL(existing.GetHTMLURL()),
	)
	switch {
	case cfg.Update:
		// --update explicitly requests an update; proceed.
	case cfg.Yes:
		return false, errors.New(
			"an open PR already exists — use --update to update it, or omit --yes to confirm interactively",
		)
	default:
		if !cfg.Confirm("Update this PR (title/body)?", false) {
			return false, nil
		}
	}
	return true, nil
}

// collectPRInput builds suggested body, shows the TUI or uses flags, prepends the
// JIRA issue line, and returns the final prInput + body string + jiraWC.
func (cfg *Config) collectPRInput(
	ctx context.Context,
	existing prGetterResult,
	commits []string,
	suggestedTitle string,
	branch string,
	olcCfg *config.Config,
) (*prInput, string, *jirapkg.WrappedClient, error) {
	var suggestedBody string
	if existing != nil {
		suggestedBody = existing.GetBody()
	} else {
		var sb strings.Builder
		sb.WriteString("## Summary:\n\n")
		sb.WriteString(
			buildSummaryFromCommits(
				commits,
				cfg.SummaryFromCommits,
				cfg.SummaryFromCommitsThreshold,
			),
		)
		sb.WriteString("\n## Test plan:\n\n<Add your test plan here>\n")
		suggestedBody = sb.String()
	}

	var input *prInput
	if cfg.Title != "" {
		input = &prInput{title: cfg.Title, body: cfg.Body}
	} else {
		var err error
		input, err = runPRForm(ctx, suggestedTitle, suggestedBody)
		if err != nil {
			return nil, "", nil, err
		}
		if input == nil {
			fmt.Fprintln(cfg.Stdout, "Cancelled.")
			return nil, "", nil, nil
		}
	}

	body := input.body
	jiraKey := jirapkg.ParseFromBranchName(branch, olcCfg.WorkonPrefix)
	var jiraWC *jirapkg.WrappedClient
	if jiraKey != "" && !cfg.NoJira {
		jiraWC = jirapkg.SafeConnect(cfg.Stderr)
		issueLine := "Issue: " + jiraKey
		if jiraWC != nil {
			jiraURL := jirapkg.BrowseURL(jiraWC.Host, jiraKey)
			issueLine = fmt.Sprintf("Issue: [%s](%s)", jiraKey, jiraURL)
		}
		body = issueLine + "\n\n" + body
	}
	return input, body, jiraWC, nil
}

// setupPR resolves branch, GitHub client, existing PR, flow, and base branch.
// It prints the Branch/Flow/Base lines and asks the user whether to proceed
// when an open PR already exists. Returns nil setup (no error) when the user
// cancels the "update existing PR?" prompt.
func (cfg *Config) setupPR(ctx context.Context) (*prSetup, *ghpkg.Client, error) {
	branch, err := gitpkg.CurrentBranch()
	if err != nil {
		return nil, nil, errors.Wrap(err, "reading current branch")
	}
	fmt.Fprintf(cfg.Stdout, "\n  Branch: %s\n", tui.Bold(branch))

	ghClient, err := ghpkg.NewFromRepo(ctx)
	if err != nil {
		return nil, nil, errors.Wrap(err, "GitHub auth")
	}

	existing, err := ghClient.GetOpenPRForBranch(ctx, branch)
	if err != nil {
		return nil, nil, errors.Wrap(err, "checking for existing PR")
	}

	var existingPR prGetterResult
	var existingLabels []string
	if existing != nil {
		existingPR = existing
		for _, l := range existing.Labels {
			existingLabels = append(existingLabels, l.GetName())
		}
		proceed, hErr := cfg.handleExistingPR(existingPR)
		if hErr != nil {
			return nil, nil, hErr
		}
		if !proceed {
			return nil, ghClient, nil // user cancelled
		}
	}

	flow := cfg.resolveFlow(existingLabels, branch)
	if flow != prFlowNormal {
		fmt.Fprintf(cfg.Stdout, "  Flow:   %s\n\n", tui.Subtle(string(flow)))
	}

	base := cfg.resolveBase(ctx, ghClient, branch)

	commits, err := gitpkg.CommitLog(ctx, base, branch)
	if err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not read commit log: "+err.Error()))
	}
	suggestedTitle := ""
	if len(commits) == 1 {
		suggestedTitle = commits[0]
	}

	return &prSetup{
		branch:         branch,
		base:           base,
		flow:           flow,
		commits:        commits,
		suggestedTitle: suggestedTitle,
		existingPR:     existingPR,
	}, ghClient, nil
}

// determinePushTiming decides whether to push early (before TUI) or late (before PR creation).
// Returns (earlyPush, latePush).
func (cfg *Config) determinePushTiming() (bool, bool) {
	if cfg.NoPush {
		return false, false
	}
	switch config.ANAOptions(cfg.PushFirst) {
	case config.ANAAlways:
		return true, false
	case config.ANANever:
		return false, true
	default: // ANAAsk
		if cfg.Confirm("Push branch to origin before editing title/body?", true) {
			return true, false
		}
		return false, true
	}
}

func (cfg *Config) exec(ctx context.Context, _ []string) error {
	if err := cfg.validateFlags(); err != nil {
		return err
	}
	olcCfg := config.Load()
	cfg.NoJira = cfg.NoJira || olcCfg.NoJira
	if err := cfg.ApplyFlagOverrides(olcCfg); err != nil {
		return err
	}

	setup, ghClient, err := cfg.setupPR(ctx)
	if err != nil {
		return err
	}
	if setup == nil {
		return nil // user cancelled update prompt
	}

	earlyPush, latePush := cfg.determinePushTiming()
	if earlyPush {
		if err := cfg.doPush(ctx, setup.branch); err != nil {
			return err
		}
	}

	input, body, jiraWC, err := cfg.collectPRInput(
		ctx, setup.existingPR, setup.commits, setup.suggestedTitle, setup.branch, olcCfg,
	)
	if err != nil {
		return err
	}
	if input == nil {
		return nil // user cancelled
	}

	if latePush {
		if err := cfg.doPush(ctx, setup.branch); err != nil {
			return err
		}
	}

	var existingNum int
	var existingURL string
	if setup.existingPR != nil {
		existingNum = setup.existingPR.GetNumber()
		existingURL = setup.existingPR.GetHTMLURL()
	}
	pr, err := cfg.createOrUpdatePR(
		ctx, ghClient, existingNum, existingURL, input, body, setup.branch, setup.base,
	)
	if err != nil {
		return err
	}
	tui.PrintPRHeader(
		cfg.Stdout,
		pr.GetNumber(),
		input.title,
		pr.GetHTMLURL(),
		setup.branch,
		setup.base,
	)

	jiraKey := jirapkg.ParseFromBranchName(setup.branch, olcCfg.WorkonPrefix)
	cfg.handleReviewersAndLabels(ctx, ghClient, pr.GetNumber(), setup.flow)
	cfg.handleJIRAAndBrowse(ctx, jiraWC, jiraKey, pr.GetHTMLURL())

	return nil
}

// buildSummaryFromCommits returns the ## Summary: body text based on commit
// subjects and the prMessage config options. It mirrors the TypeScript
// constructBodyFromCommits logic:
//   - summaryFromCommits=false → always return the placeholder
//   - threshold=0              → include all commits (as bullet points)
//   - threshold>0              → filter to commits >= threshold chars; fall back
//     to placeholder if none pass
func buildSummaryFromCommits(commits []string, summaryFromCommits bool, threshold int) string {
	const placeholder = "<Add your summary here>\n"
	// Skip single commits: the title is already pre-filled from it.
	if !summaryFromCommits || len(commits) <= 1 {
		return placeholder
	}
	src := commits
	if threshold > 0 {
		var filtered []string
		for _, c := range commits {
			if len(c) >= threshold {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) == 0 {
			return placeholder
		}
		src = filtered
	}
	var sb strings.Builder
	for _, c := range src {
		sb.WriteString("- ")
		sb.WriteString(c)
		sb.WriteString("\n")
	}
	return sb.String()
}

// ─── PR form TUI ─────────────────────────────────────────────────────────────

// titleFormStep builds the form step definition for the PR title prompt.
func titleFormStep(titleInput *textinput.Model, result *prInput) tui.FormStepDef {
	return tui.FormStepDef{
		Focus: titleInput.Focus,
		TryAdvance: func(key tea.KeyPressMsg) bool {
			if key.String() != "enter" {
				return false
			}
			t := strings.TrimSpace(titleInput.Value())
			if t == "" {
				return false
			}
			result.title = t
			titleInput.Blur()
			return true
		},
		Update: func(msg tea.Msg) tea.Cmd {
			var cmd tea.Cmd
			*titleInput, cmd = titleInput.Update(msg)
			return cmd
		},
		Resize: func(w, _ int) {
			titleInput.SetWidth(w - 8)
		},
		View: func() string {
			return fmt.Sprintf(
				"\n%s\n\n%s\n\n%s\n",
				tui.TitleStyle.Render("📋  Pull request title"),
				tui.BoxStyle.Render(titleInput.View()),
				tui.SubtleStyle.Render("Enter to confirm"),
			)
		},
	}
}

func runPRForm(ctx context.Context, suggestedTitle, suggestedBody string) (*prInput, error) {
	var result prInput

	titleInput := textinput.New()
	titleInput.Placeholder = "PR title"
	titleInput.SetValue(suggestedTitle)
	titleInput.CharLimit = 200
	titleInput.SetWidth(70)

	bodyInput := textarea.New()
	bodyInput.SetValue(suggestedBody)
	bodyInput.SetWidth(70)
	bodyInput.SetHeight(14)
	bodyInput.CharLimit = 16000

	steps := []tui.FormStepDef{
		titleFormStep(&titleInput, &result),
		{
			Focus:  bodyInput.Focus,
			Resize: func(w, _ int) { bodyInput.SetWidth(w - 8) },
			TryAdvance: func(key tea.KeyPressMsg) bool {
				switch key.String() {
				case "ctrl+d", "esc":
					result.body = strings.TrimSpace(bodyInput.Value())
					return true
				}
				return false
			},
			Update: func(msg tea.Msg) tea.Cmd {
				var cmd tea.Cmd
				bodyInput, cmd = bodyInput.Update(msg)
				return cmd
			},
			View: func() string {
				return fmt.Sprintf(
					"\n%s\n\n%s\n\n%s\n",
					tui.TitleStyle.Render("📝  Pull request body  (Markdown)"),
					tui.BoxStyle.Render(bodyInput.View()),
					tui.SubtleStyle.Render(
						"Fill in ## Summary: and ## Test plan: · Ctrl+D or Esc when done",
					),
				)
			},
		},
	}

	p := tea.NewProgram(tui.NewFormModel(steps), tea.WithContext(ctx))
	res, err := p.Run()
	if err != nil {
		return nil, errors.Wrap(err, "PR form")
	}
	final := res.(tui.FormModel)
	if final.Cancelled {
		return nil, nil //nolint:nilnil // nil + nil = user cancelled; callers check pointer
	}
	return &result, nil
}
