// Package auditor implements the "auditor" command.
// It searches GitHub for merged PRs that need code review and presents them
// interactively so the user can approve, reject, ping, or skip each one.
package auditor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	ghpkg "github.com/StevenACoffman/olc/pkg/github"
	"github.com/StevenACoffman/olc/pkg/tui"
)

const (
	labelReviewed     = "reviewed"
	labelToBeReviewed = "to-be-reviewed"
)

const (
	pickingAction actionPickState = iota
	enteringComment
)

type actionPickState int

// actionItem satisfies list.Item and list.DefaultItem.
type actionItem struct {
	title string
	desc  string
	value string
}

// actionModel is the bubbletea model for per-PR action selection + comment entry.
type actionModel struct {
	state    actionPickState
	list     list.Model
	input    textinput.Model
	action   string // result: "open"/"approve"/"reject"/"ping"/"skip"/"" (cancelled)
	comment  string // result: comment text
	done     bool
	prTitle  string
	prNumber int
}

// auditSearchedMsg carries the result of the background PR search.
type auditSearchedMsg struct {
	prs []ghpkg.AuditPR
	err error
}

// auditSearchModel shows a spinner while the GitHub search runs in the background.
type auditSearchModel struct {
	spinner  spinner.Model
	label    string
	fetchCmd tea.Cmd
	prs      []ghpkg.AuditPR
	err      error
	done     bool
}

// Config holds the configuration for the auditor command.
type Config struct {
	*root.Config
	All           bool
	AllRepos      bool
	AllUsers      bool
	AutoAction    string
	AutoComment   string
	Limit         int
	SkipRequested bool
	DateRange     string
	Summary       bool
	Flags         *ff.FlagSet
	Command       *ff.Command
}

// New creates and registers the auditor command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("auditor").SetParent(parent.Flags)
	cfg.Flags.BoolVar(&cfg.All, 0, "all", "search all repos and all users")
	cfg.Flags.BoolVar(&cfg.AllRepos, 0, "all-repos", "search all repos for the current user")
	cfg.Flags.BoolVar(&cfg.AllUsers, 0, "all-users", "search current repo for all users")
	cfg.Flags.StringVar(
		&cfg.AutoAction,
		0,
		"auto-action",
		"",
		"automatically take action for each PR (approve or ping)",
	)
	cfg.Flags.StringVar(
		&cfg.AutoComment,
		0,
		"comment",
		"",
		"comment text used with --auto-action approve or reject (default: :thumbsup: or :thumbsdown:)",
	)
	cfg.Flags.IntVar(&cfg.Limit, 0, "limit", 100, "maximum number of audits to process")
	cfg.Flags.BoolVar(
		&cfg.SkipRequested,
		0,
		"skip-requested",
		"skip PRs with the to-be-reviewed label",
	)
	cfg.Flags.StringVar(
		&cfg.DateRange,
		0,
		"date-range",
		"",
		"date range for merged PRs (YYYY-MM-DD..YYYY-MM-DD)",
	)
	cfg.Flags.BoolVar(
		&cfg.Summary,
		0,
		"summary",
		"show a list of matching PRs without processing them",
	)
	cfg.Command = &ff.Command{
		Name:      "auditor",
		Usage:     "olc auditor [FLAGS]",
		ShortHelp: "review merged PRs awaiting an audit review",
		LongHelp: `Auditor searches GitHub for merged pull requests that have not been reviewed yet.

Base search criteria:
  • is:merged, review:none, archived:false
  • not labeled "reviewed" or "integration-branch"
  • not authored by khan-actions-bot
  • merged within the past year (overridden by --date-range)

For each PR found you can: Open / Approve / Reject / Ping reviewers / Skip.

Approve and Reject both post a comment (you supply the text) and add the
"reviewed" label. Ping fetches requested reviewers and posts a ping comment,
adding the "to-be-reviewed" label.

If a PR already has any reviews it is automatically marked "reviewed" and skipped.

Scope flags (default: current repo, current user):
  --all              all repos, all users
  --all-repos        all repos for the current user
  --all-users        current repo, all users

Other flags:
  --auto-action      approve|ping — run this action for every PR without prompting
  --limit N          max PRs to load (default: 100)
  --skip-requested   skip PRs already labeled "to-be-reviewed"
  --date-range       override merged date range (YYYY-MM-DD..YYYY-MM-DD)
  --summary          print PR list only, no interactive actions`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, _ []string) error {
	if cfg.AutoAction != "" && cfg.AutoAction != "approve" && cfg.AutoAction != "ping" {
		return errors.New("--auto-action must be \"approve\" or \"ping\"")
	}

	restClient, gqlClient, err := ghpkg.NewClients(ctx)
	if err != nil {
		return err
	}
	owner, repo := restClient.Owner, restClient.Repo

	currentUser, err := restClient.GetAuthenticatedUser(ctx)
	if err != nil {
		return errors.Wrap(err, "getting GitHub user")
	}

	searchQuery := cfg.buildSearchQuery(owner, repo, currentUser)

	searchURL := "https://github.com/pulls?q=" + strings.ReplaceAll(searchQuery, " ", "+")
	fmt.Fprintf(cfg.Stdout, "%s\n\n", tui.Subtle("Search: "+searchURL))

	prs, err := cfg.runSearchPhase(ctx, gqlClient, searchQuery)
	if err != nil {
		return err
	}

	if len(prs) == 0 {
		fmt.Fprintln(cfg.Stdout, tui.Success("No audits found."))
		return nil
	}

	fmt.Fprintf(cfg.Stdout, "%s\n\n", tui.Success(fmt.Sprintf("Found %d audit(s).", len(prs))))

	return cfg.processPRList(ctx, restClient, prs, owner)
}

// buildSearchQuery constructs the GitHub search query based on scope flags.
func (cfg *Config) buildSearchQuery(owner, repo, currentUser string) string {
	dateFilter := cfg.dateRangeFilter()
	baseQuery := "is:pr is:merged review:none archived:false -label:reviewed -label:integration-branch -author:khan-actions-bot " + dateFilter
	if cfg.SkipRequested {
		baseQuery += " -label:to-be-reviewed"
	}

	switch {
	case cfg.All:
		return baseQuery
	case cfg.AllRepos:
		return baseQuery + " review-requested:" + currentUser
	case cfg.AllUsers:
		return fmt.Sprintf("repo:%s/%s %s", owner, repo, baseQuery)
	default:
		return fmt.Sprintf(
			"repo:%s/%s %s review-requested:%s",
			owner,
			repo,
			baseQuery,
			currentUser,
		)
	}
}

// runSearchPhase runs the bubbletea spinner while GitHub search executes in the background.
func (cfg *Config) runSearchPhase(
	ctx context.Context,
	gqlClient *ghpkg.GraphQLClient,
	searchQuery string,
) ([]ghpkg.AuditPR, error) {
	limit := cfg.Limit
	searchFetchCmd := func() tea.Msg {
		results, e := gqlClient.SearchAuditPRs(ctx, searchQuery, limit)
		return auditSearchedMsg{prs: results, err: e}
	}
	searchM := auditSearchModel{
		spinner:  tui.NewSpinner(),
		label:    "Searching for audits…",
		fetchCmd: searchFetchCmd,
	}
	searchResult, runErr := tea.NewProgram(searchM, tea.WithContext(ctx)).Run()
	if runErr != nil {
		return nil, errors.Wrap(runErr, "searching for audits")
	}
	finalSearch := searchResult.(auditSearchModel)
	if finalSearch.err != nil {
		return nil, errors.Wrap(finalSearch.err, "searching for audits")
	}
	return finalSearch.prs, nil
}

// processPRList iterates over all PRs, printing details and applying actions.
func (cfg *Config) processPRList(
	ctx context.Context,
	restClient *ghpkg.Client,
	prs []ghpkg.AuditPR,
	owner string,
) error {
	i := 0
	for i < len(prs) {
		pr := prs[i]

		if cfg.Summary {
			cfg.printPRSummary(ctx, restClient, pr)
			i++
			continue
		}

		cfg.printPRDetails(pr, i, len(prs))

		if cfg.checkAndMarkReviewed(ctx, restClient, pr) {
			i++
			continue
		}

		advanced, err := cfg.processPRAction(ctx, restClient, pr, owner)
		if err != nil {
			return err
		}
		if advanced {
			i++
		}

		if cfg.AutoAction != "" && i < len(prs) {
			fmt.Fprintln(cfg.Stdout, tui.Subtle("Pausing for 2 seconds…"))
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		fmt.Fprintln(cfg.Stdout)
	}

	if !cfg.Summary {
		fmt.Fprintln(cfg.Stdout, tui.Success("Audit review complete!"))
	}
	return nil
}

// printPRSummary prints a one-line summary view of a PR and auto-marks it if
// already reviewed.
func (cfg *Config) printPRSummary(ctx context.Context, c *ghpkg.Client, pr ghpkg.AuditPR) {
	fmt.Fprintf(cfg.Stdout, "  %s %s\n", tui.PRNum(pr.Number), tui.Bold(pr.Title))
	fmt.Fprintf(cfg.Stdout, "     %s\n", tui.URL(pr.URL))
	if len(pr.Labels) > 0 {
		fmt.Fprintf(
			cfg.Stdout,
			"     Labels: %s\n",
			tui.Subtle(strings.Join(pr.Labels, ", ")),
		)
	}
	cfg.checkAndMarkReviewed(ctx, c, pr)
	fmt.Fprintln(cfg.Stdout)
}

// printPRDetails prints the full detail view for a PR during interactive review.
func (cfg *Config) printPRDetails(pr ghpkg.AuditPR, idx, total int) {
	fmt.Fprintf(cfg.Stdout, "\n%s\n", tui.Divider(60))
	fmt.Fprintf(cfg.Stdout, "%s\n", tui.Info(fmt.Sprintf("Review %d of %d", idx+1, total)))
	fmt.Fprintf(cfg.Stdout, "  %s  %s\n", tui.PRNum(pr.Number), tui.Bold(pr.Title))
	fmt.Fprintf(cfg.Stdout, "  %s\n", tui.URL(pr.URL))
	if pr.Author != "" {
		fmt.Fprintf(cfg.Stdout, "  Author: %s\n", tui.Subtle(pr.Author))
	}
	fmt.Fprintf(cfg.Stdout, "  Branch: %s → %s\n",
		tui.Subtle(pr.HeadRefName), tui.Subtle(pr.BaseRefName))
	if len(pr.Labels) > 0 {
		fmt.Fprintf(cfg.Stdout, "  Labels: %s\n", tui.Subtle(strings.Join(pr.Labels, ", ")))
	}
	if pr.Body != "" {
		cfg.printPRBody(pr.Body)
	}
	fmt.Fprintln(cfg.Stdout)
}

// printPRBody prints the PR body, truncating to the first 20 lines.
func (cfg *Config) printPRBody(body string) {
	fmt.Fprintln(cfg.Stdout, "  Description:")
	wrapped := tui.WrapText(body, 72, 4)
	lines := strings.Split(wrapped, "\n")
	shown := lines
	truncated := 0
	if len(lines) > 20 {
		shown = lines[:20]
		truncated = len(lines) - 20
	}
	fmt.Fprintln(cfg.Stdout, strings.Join(shown, "\n"))
	if truncated > 0 {
		fmt.Fprintf(
			cfg.Stdout,
			"    %s\n",
			tui.Subtle(fmt.Sprintf("… (%d more lines)", truncated)),
		)
	}
}

// processPRAction picks and applies an action for a single PR. It returns true
// if the caller should advance to the next PR, false if the same PR should be
// shown again (e.g. "open in browser" was chosen).
func (cfg *Config) processPRAction(
	ctx context.Context,
	restClient *ghpkg.Client,
	pr ghpkg.AuditPR,
	owner string,
) (advanced bool, err error) {
	for {
		action, comment, e := cfg.pickAction(ctx, pr)
		if e != nil {
			return false, errors.Wrap(e, "action picker")
		}

		switch action {
		case "open":
			if e := tui.OpenBrowser(pr.URL); e != nil {
				fmt.Fprintln(cfg.Stderr, tui.Warn("Could not open browser: "+e.Error()))
				fmt.Fprintln(cfg.Stdout, tui.URL(pr.URL))
			}
			continue
		case "approve":
			cfg.approvePR(ctx, restClient, pr, comment)
		case "reject":
			cfg.rejectPR(ctx, restClient, pr, comment)
		case "ping":
			cfg.pingReviewers(ctx, restClient, pr, owner)
		default: // "skip" or cancelled
			fmt.Fprintln(cfg.Stdout, tui.Subtle("Skipping."))
		}
		return true, nil
	}
}

// pickAction returns the selected action and comment, either from the auto-action
// flag or from the interactive TUI picker.
func (cfg *Config) pickAction(
	ctx context.Context,
	pr ghpkg.AuditPR,
) (action, comment string, err error) {
	if cfg.AutoAction != "" {
		if cfg.AutoAction == "approve" {
			fmt.Fprintln(cfg.Stdout, "Auto-approving audit…")
		} else {
			fmt.Fprintln(cfg.Stdout, "Auto-pinging reviewers…")
		}
		return cfg.AutoAction, cfg.AutoComment, nil
	}
	return runActionPicker(ctx, pr.Title, pr.Number)
}

// dateRangeFilter returns the merged:... filter string for the search query.
func (cfg *Config) dateRangeFilter() string {
	if cfg.DateRange != "" {
		return "merged:" + cfg.DateRange
	}
	now := time.Now()
	start := time.Date(now.Year()-1, now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	end := now
	if cfg.AutoAction == "ping" {
		// Exclude the last 7 days to avoid pinging on very recent merges.
		end = now.AddDate(0, 0, -7)
	}
	return fmt.Sprintf("merged:%s..%s",
		start.Format("2006-01-02"),
		end.Format("2006-01-02"),
	)
}

// checkAndMarkReviewed returns true if the PR already has reviews, and if so
// adds the "reviewed" label and removes "to-be-reviewed".
func (cfg *Config) checkAndMarkReviewed(
	ctx context.Context,
	c *ghpkg.Client,
	pr ghpkg.AuditPR,
) bool {
	has, err := c.HasAnyReview(ctx, pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not check review status: "+err.Error()))
		return false
	}
	if !has {
		return false
	}
	fmt.Fprintln(cfg.Stdout, tui.Subtle("  PR already reviewed — marking as reviewed."))
	if err := c.AddIssueLabels(
		ctx,
		pr.Owner,
		pr.Repo,
		pr.Number,
		[]string{labelReviewed},
	); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not add reviewed label: "+err.Error()))
	}
	if err := c.RemoveIssueLabel(ctx, pr.Owner, pr.Repo, pr.Number, labelToBeReviewed); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not remove to-be-reviewed label: "+err.Error()))
	}
	return true
}

// postReviewAction posts a comment, applies labelReviewed, removes
// labelToBeReviewed, then prints successMsg. It is the shared body of
// approvePR and rejectPR, which differ only in prompt text and outcome message.
func (cfg *Config) postReviewAction(
	ctx context.Context,
	c *ghpkg.Client,
	pr ghpkg.AuditPR,
	comment, successMsg string,
) {
	if err := c.CreateIssueComment(ctx, pr.Owner, pr.Repo, pr.Number, comment); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not post comment: "+err.Error()))
		return
	}
	if err := c.AddIssueLabels(
		ctx,
		pr.Owner,
		pr.Repo,
		pr.Number,
		[]string{labelReviewed},
	); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not add reviewed label: "+err.Error()))
	}
	if err := c.RemoveIssueLabel(ctx, pr.Owner, pr.Repo, pr.Number, labelToBeReviewed); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not remove to-be-reviewed label: "+err.Error()))
	}
	fmt.Fprintln(cfg.Stdout, tui.Success(successMsg))
}

// approvePR posts an approval comment and applies the reviewed label.
// comment comes from the bubbletea action picker.
func (cfg *Config) approvePR(
	ctx context.Context,
	c *ghpkg.Client,
	pr ghpkg.AuditPR,
	comment string,
) {
	if comment == "" {
		comment = ":thumbsup:"
	}
	cfg.postReviewAction(ctx, c, pr, comment, "Audit approved!")
}

// rejectPR posts a rejection comment and applies the reviewed label.
// comment comes from the bubbletea action picker.
func (cfg *Config) rejectPR(
	ctx context.Context,
	c *ghpkg.Client,
	pr ghpkg.AuditPR,
	comment string,
) {
	if comment == "" {
		comment = ":thumbsdown:"
	}
	cfg.postReviewAction(ctx, c, pr, comment, "Audit rejected.")
}

// pingReviewers fetches requested reviewers and posts a ping comment.
func (cfg *Config) pingReviewers(
	ctx context.Context,
	c *ghpkg.Client,
	pr ghpkg.AuditPR,
	repoOwner string,
) {
	users, teams, err := c.ListReviewRequests(ctx, pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not list reviewers: "+err.Error()))
		return
	}

	var mentions []string
	for _, u := range users {
		mentions = append(mentions, "@"+u)
	}
	for _, t := range teams {
		mentions = append(mentions, "@"+repoOwner+"/"+t)
	}

	var body string
	if len(mentions) == 0 {
		if pr.Author == "" {
			fmt.Fprintln(cfg.Stderr, tui.Warn("No reviewers or author to ping."))
			return
		}
		body = fmt.Sprintf(
			"Hey @%s, could you please find a reviewer for this audit? Thanks!",
			pr.Author,
		)
		fmt.Fprintf(
			cfg.Stdout,
			"%s\n",
			tui.Subtle(fmt.Sprintf("No reviewers found — pinging author @%s", pr.Author)),
		)
	} else {
		body = fmt.Sprintf(
			"Hey %s, could you please review this audit? Thanks!",
			strings.Join(mentions, " "),
		)
	}

	if err := c.CreateIssueComment(ctx, pr.Owner, pr.Repo, pr.Number, body); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not post comment: "+err.Error()))
		return
	}
	if err := c.AddIssueLabels(
		ctx,
		pr.Owner,
		pr.Repo,
		pr.Number,
		[]string{labelToBeReviewed},
	); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not add to-be-reviewed label: "+err.Error()))
	}
	fmt.Fprintln(cfg.Stdout, tui.Success("Reviewers pinged."))
}

// ---------------------------------------------------------------------------
// Bubbletea action picker
// ---------------------------------------------------------------------------

func (a actionItem) Title() string       { return a.title }
func (a actionItem) Description() string { return a.desc }
func (a actionItem) FilterValue() string { return a.title }

func (m actionModel) Init() tea.Cmd {
	return nil
}

func (m actionModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch m.state {
	case pickingAction:
		if msg, ok := msg.(tea.KeyPressMsg); ok {
			switch msg.String() {
			case "ctrl+c", "q":
				m.action = "skip"
				m.done = true
				return m, tea.Quit
			case "enter":
				if item, ok := m.list.SelectedItem().(actionItem); ok {
					return m.selectAction(item.value)
				}
			case "o":
				return m.selectAction("open")
			case "a":
				return m.selectAction("approve")
			case "r":
				return m.selectAction("reject")
			case "p":
				return m.selectAction("ping")
			case "s":
				return m.selectAction("skip")
			}
		}
		var cmd tea.Cmd
		m.list, cmd = m.list.Update(msg)
		return m, cmd

	case enteringComment:
		if msg, ok := msg.(tea.KeyPressMsg); ok {
			switch msg.String() {
			case "enter":
				m.comment = strings.TrimSpace(m.input.Value())
				m.done = true
				return m, tea.Quit
			case "esc":
				// Return to action selection
				m.state = pickingAction
				m.action = ""
				return m, nil
			case "ctrl+c":
				m.action = "skip"
				m.done = true
				return m, tea.Quit
			}
		}
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m actionModel) View() tea.View {
	if m.done {
		return tea.NewView("")
	}
	switch m.state {
	case pickingAction:
		header := tui.TitleStyle.Render(
			fmt.Sprintf("PR #%d: %s", m.prNumber, m.prTitle),
		)
		return tea.NewView(fmt.Sprintf("\n%s\n\n%s\n", header, tui.BoxStyle.Render(m.list.View())))

	case enteringComment:
		label := "Approval comment:"
		if m.action == "reject" {
			label = "Rejection context:"
		}
		return tea.NewView(fmt.Sprintf("\n%s\n\n  %s\n\n%s\n",
			tui.TitleStyle.Render(label),
			m.input.View(),
			tui.SubtleStyle.Render("  Enter to confirm · Esc to go back"),
		))
	}
	return tea.NewView("")
}

// selectAction transitions to the next state based on the chosen action.
func (m actionModel) selectAction(action string) (tea.Model, tea.Cmd) {
	m.action = action
	if action == "approve" || action == "reject" {
		m.state = enteringComment
		label := "Approval comment:"
		placeholder := ":thumbsup:"
		if action == "reject" {
			label = "Rejection context:"
			placeholder = ":thumbsdown:"
		}
		m.input.Placeholder = placeholder
		m.input.SetValue("")
		// We re-derive the label from m.action in View rather than storing it separately.
		_ = label
		return m, m.input.Focus()
	}
	m.done = true
	return m, tea.Quit
}

// runActionPicker runs the bubbletea action picker for a single PR and returns
// the selected action and optional comment.
func runActionPicker(
	ctx context.Context,
	prTitle string,
	prNumber int,
) (action, comment string, err error) {
	items := []list.Item{
		actionItem{title: "Open in browser", desc: "o", value: "open"},
		actionItem{title: "Approve", desc: "a", value: "approve"},
		actionItem{title: "Reject", desc: "r", value: "reject"},
		actionItem{title: "Ping reviewers", desc: "p", value: "ping"},
		actionItem{title: "Skip", desc: "s", value: "skip"},
	}

	delegate := list.NewDefaultDelegate()
	delegate.ShowDescription = true

	const listWidth = 40
	const listHeight = 14
	l := list.New(items, delegate, listWidth, listHeight)
	l.Title = "Choose an action"
	l.SetShowStatusBar(false)
	l.SetFilteringEnabled(false)
	l.SetShowHelp(true)

	ti := textinput.New()
	ti.CharLimit = 500
	ti.SetWidth(60)

	m := actionModel{
		state:    pickingAction,
		list:     l,
		input:    ti,
		prTitle:  prTitle,
		prNumber: prNumber,
	}

	p := tea.NewProgram(m, tea.WithContext(ctx))
	result, runErr := p.Run()
	if runErr != nil {
		return "", "", errors.Wrap(runErr, "action picker TUI")
	}

	final := result.(actionModel)
	return final.action, final.comment, nil
}

// ---------------------------------------------------------------------------
// Search-phase bubbletea spinner
// ---------------------------------------------------------------------------

func (m auditSearchModel) Init() tea.Cmd {
	return tea.Batch(m.spinner.Tick, m.fetchCmd)
}

func (m auditSearchModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case spinner.TickMsg:
		if !m.done {
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			return m, cmd
		}
	case auditSearchedMsg:
		m.prs = msg.prs
		m.err = msg.err
		m.done = true
		return m, tea.Quit
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			m.err = errors.New("cancelled")
			m.done = true
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m auditSearchModel) View() tea.View {
	if m.done {
		return tea.NewView("")
	}
	return tea.NewView(fmt.Sprintf("\n  %s %s\n", m.spinner.View(), m.label))
}
