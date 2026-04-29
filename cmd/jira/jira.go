// Package jira implements the "jira" command with JIRA management subcommands.
package jira

import (
	"context"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	"github.com/StevenACoffman/olc/pkg/config"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	jirapkg "github.com/StevenACoffman/olc/pkg/jira"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// searchResultItem implements list.Item for a JIRA issue search result.
type searchResultItem struct {
	result jirapkg.SearchResult
}

// Config holds the configuration for the jira command group.
type Config struct {
	*root.Config
	AlwaysVerify bool // --jira-always-verify (ka.jiraTool.alwaysVerify)
	Flags        *ff.FlagSet
	Command      *ff.Command
}

// updateParams holds resolved, pre-validated data for execUpdate.
type updateParams struct {
	canonicalPriority string
	selfAccountID     string
	sprintID          int
	sprintName        string
	storyPoints       int
	comment           string
	olcCfg            *config.Config
}

// New creates and registers the jira command (and its subcommands) with parent.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("jira").SetParent(parent.Flags)
	cfg.Flags.BoolVar(&cfg.AlwaysVerify, 0, "jira-always-verify",
		"prompt for confirmation before every JIRA status transition (ka.jiraTool.alwaysVerify)")
	cfg.Command = &ff.Command{
		Name:      "jira",
		Usage:     "olc jira <SUBCOMMAND> [FLAGS] [issue-key ...]",
		ShortHelp: "manage JIRA issues",
		LongHelp: `Jira provides subcommands for viewing and updating JIRA issues.

Subcommands:
  show     [keys...]              display issue details
  new      <type> <summary...>   create new issue(s)  (types: bug/b, task/t, software/sw)
  comment  <text> [keys...]      add a comment to issue(s)
  start    [keys...]             assign to yourself and move to In Progress
  take     [keys...]             assign to yourself and add to active sprint
  review   [keys...]             transition to In Review
  qe       [keys...]             transition to Ready for QE
  accept   [keys...]             transition to QE Accepted
  reject   [keys...]             transition to QE Rejected
  todo     [keys...]             transition to To Do
  done     [keys...]             transition to Done
  finish   [keys...]             transition to Done (alias for done)
  land     [keys...]             transition to Landed
  update   [keys...] [FLAGS]     update issue fields
  open     [keys...]             open issue(s) in the default browser
  search   <jql>                 search issues with a JQL query

Issue keys can be PROJ-1234, bare numbers (with ka.olc.preferredJiraProjectKey set),
or full Atlassian browse URLs.  If no key is given the current branch is scanned.

update FLAGS:
  -p / --priority <level>    set priority (P0-P4, 0-4, or "none")
       --story-points <n>    set story points (integer > 0)
  -a / --assign              assign to yourself
  -s / --sprint <name>       add to sprint by name (fuzzy-matched)
  -m / --comment <text>      add a comment`,
		Flags:       cfg.Flags,
		Subcommands: []*ff.Command{},
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)

	cfg.registerSimpleSubcommands()
	cfg.registerSearchSubcommand()
	cfg.registerCreateSubcommand()
	cfg.registerUpdateSubcommand()

	return &cfg
}

func (cfg *Config) registerSimpleSubcommands() {
	cfg.addSubcmd("show", "display issue details", cfg.execShow)
	cfg.addSubcmd("start", "assign to yourself and move to In Progress", cfg.execStart)
	cfg.addSubcmd("take", "assign to yourself and add to active sprint", cfg.execTake)
	cfg.addSubcmd("review", "transition to In Review", cfg.makeTransition(jirapkg.StatusInReview))
	cfg.addSubcmd("qe", "transition to Ready for QE", cfg.makeTransition(jirapkg.StatusNeedsQE))
	cfg.addSubcmd(
		"accept",
		"transition to QE Accepted",
		cfg.makeTransition(jirapkg.StatusQEAccepted),
	)
	cfg.addSubcmd(
		"reject",
		"transition to QE Rejected",
		cfg.makeTransition(jirapkg.StatusQERejected),
	)
	cfg.addSubcmd("todo", "transition to To Do", cfg.makeTransition(jirapkg.StatusToDo))
	cfg.addSubcmd("done", "transition to Done", cfg.makeTransition(jirapkg.StatusDone))
	cfg.addSubcmd("finish", "transition to Done", cfg.makeTransition(jirapkg.StatusDone))
	cfg.addSubcmd("land", "transition to Landed", cfg.makeTransition(jirapkg.StatusLanded))
	cfg.addSubcmd("open", "open issue(s) in the default browser", cfg.execOpen)
	cfg.addSubcmd("comment", "add a comment to issue(s)", cfg.execComment)
}

func (cfg *Config) registerSearchSubcommand() {
	searchFlags := ff.NewFlagSet("jira search").SetParent(cfg.Flags)
	var searchLimit int
	searchFlags.IntVar(&searchLimit, 'n', "limit", 50, "maximum number of results to return")
	cfg.Command.Subcommands = append(cfg.Command.Subcommands, &ff.Command{
		Name:      "search",
		Usage:     "olc jira search [FLAGS] <jql>",
		ShortHelp: "search issues with a JQL query",
		LongHelp: `Search executes a JQL query and displays matching issues in an interactive list.

Press Enter on a result to open the issue in the default browser.
Press q or Esc to quit.

Examples:
  olc jira search "assignee = currentUser() AND status = 'In Progress'"
  olc jira search -n 100 "project = PROJ AND sprint in openSprints()"
  olc jira search "labels = tech-debt ORDER BY updated DESC"`,
		Flags: searchFlags,
		Exec: func(ctx context.Context, args []string) error {
			return cfg.execSearch(ctx, args, searchLimit)
		},
	})
}

func (cfg *Config) registerCreateSubcommand() {
	cfg.Command.Subcommands = append(cfg.Command.Subcommands, &ff.Command{
		Name:      "new",
		Usage:     "olc jira new <type> <summary> [summary2 ...]",
		ShortHelp: "create new issue(s)",
		LongHelp: `Create one or more Jira issues.

<type> aliases:
  bug / b          → Bug
  task / t         → General Task
  software / sw    → Software Task

Examples:
  olc jira new bug "Login page crashes on Safari"
  olc jira new b "Bug one" "Bug two" "Bug three"
  olc jira new sw "Refactor auth middleware"`,
		Exec: cfg.execNew,
	})
}

func (cfg *Config) registerUpdateSubcommand() {
	updateFlags := ff.NewFlagSet("jira update").SetParent(cfg.Flags)
	var (
		updatePriority    string
		updateStoryPoints int
		updateAssign      bool
		updateSprint      string
		updateComment     string
	)
	updateFlags.StringVar(
		&updatePriority,
		'p',
		"priority",
		"",
		`set priority: P0-P4, 0-4, or "none"`,
	)
	updateFlags.IntVar(&updateStoryPoints, 0, "story-points", 0, "set story points (integer > 0)")
	updateFlags.BoolVar(&updateAssign, 'a', "assign", "assign issue(s) to yourself")
	updateFlags.StringVar(&updateSprint, 's', "sprint", "", "add to sprint by name (fuzzy-matched)")
	updateFlags.StringVar(&updateComment, 'm', "comment", "", "add a comment")
	cfg.Command.Subcommands = append(cfg.Command.Subcommands, &ff.Command{
		Name:      "update",
		Usage:     "olc jira update [FLAGS] [issue-key ...]",
		ShortHelp: "update issue fields (priority, story points, sprint, assignee)",
		LongHelp: `Update one or more fields on Jira issue(s).

Flags:
  -p / --priority <level>    P0, P1, P2, P3, P4, or "none" to clear
       --story-points <n>    set story points (field configured via ka.olc.storyPointsField;
                             default: customfield_10105)
  -a / --assign              assign to yourself
  -s / --sprint <name>       add to sprint by fuzzy name match
  -m / --comment <text>      add a comment

All flags are optional and can be combined.  Issue keys follow the flags.
If no keys are given the current branch is scanned.

Examples:
  olc jira update --priority P1 --story-points 3 PROJ-1234
  olc jira update -p p2 --assign --sprint "FEI 11" PROJ-1234 PROJ-5678
  olc jira update --story-points 2`,
		Flags: updateFlags,
		Exec: func(ctx context.Context, args []string) error {
			return cfg.execUpdate(ctx, args, updatePriority, updateStoryPoints,
				updateAssign, updateSprint, updateComment)
		},
	})
}

func (cfg *Config) addSubcmd(name, shortHelp string, exec func(context.Context, []string) error) {
	cfg.Command.Subcommands = append(cfg.Command.Subcommands, &ff.Command{
		Name:      name,
		Usage:     fmt.Sprintf("olc jira %s [issue-key ...]", name),
		ShortHelp: shortHelp,
		Exec:      exec,
	})
}

// ─── show ─────────────────────────────────────────────────────────────────────

func (cfg *Config) execShow(ctx context.Context, args []string) error {
	wc, keys, _, err := cfg.resolveClientAndKeys(args)
	if err != nil {
		return err
	}
	var errs []error
	for _, k := range keys {
		if err := jirapkg.DisplayIssue(ctx, cfg.Stdout, wc.Client, k); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ─── new ──────────────────────────────────────────────────────────────────────

func (cfg *Config) execNew(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errors.New(
			"usage: olc jira new <type> <summary> [summary2 ...]\ntypes: bug/b, task/t, software/sw",
		)
	}
	issueType, ok := jirapkg.IssueTypeAliases[strings.ToLower(args[0])]
	if !ok {
		return errors.Errorf("unknown issue type %q; use bug/b, task/t, or software/sw", args[0])
	}
	summaries := args[1:]

	// Resolve project key from config before opening a JIRA connection.
	olcCfg := config.Load()
	projectKey := olcCfg.PreferredJiraProjectKey
	if projectKey == "" {
		if branch, err := gitpkg.CurrentBranch(); err == nil {
			projectKey = projectKeyFromBranch(branch, olcCfg.WorkonPrefix)
		}
	}
	if projectKey == "" {
		return errors.New(
			"no JIRA project key: set ka.olc.preferredJiraProjectKey or work on a branch containing a JIRA key",
		)
	}

	wc, err := jirapkg.Connect()
	if err != nil {
		return errors.Wrap(err, "JIRA client error")
	}

	var errs []error
	for _, summary := range summaries {
		issue, err := jirapkg.CreateIssue(ctx, wc.Client, projectKey, issueType, summary)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		url := jirapkg.BrowseURL(wc.Host, issue.Key)
		fmt.Fprintf(cfg.Stdout, "%s  %s\n  %s\n",
			tui.Success("Created "+issue.Key),
			summary,
			tui.URL(url),
		)
	}
	return errors.Join(errs...)
}

// ─── comment ──────────────────────────────────────────────────────────────────

func (cfg *Config) execComment(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: olc jira comment <text> [issue-key ...]")
	}
	text := args[0]
	wc, keys, _, err := cfg.resolveClientAndKeys(args[1:])
	if err != nil {
		return err
	}
	var errs []error
	for _, k := range keys {
		if err := jirapkg.AddComment(ctx, wc.Client, k, text); err != nil {
			errs = append(errs, err)
		} else {
			fmt.Fprintln(cfg.Stdout, tui.Success("Commented on "+k))
		}
	}
	return errors.Join(errs...)
}

// ─── start ────────────────────────────────────────────────────────────────────

func (cfg *Config) execStart(ctx context.Context, args []string) error {
	wc, keys, _, err := cfg.resolveClientAndKeys(args)
	if err != nil {
		return err
	}
	self, err := jirapkg.GetCurrentUser(ctx, wc.Client)
	if err != nil {
		return errors.Wrap(err, "getting current JIRA user")
	}
	var errs []error
	for _, k := range keys {
		if err := jirapkg.AssignToUser(ctx, wc.Client, k, self.AccountID); err != nil {
			errs = append(errs, fmt.Errorf("%s assign: %w", k, err))
			continue
		}
		fmt.Fprintln(cfg.Stdout, tui.Success("Assigned "+k+" to you"))
		if err := jirapkg.TransitionTo(ctx, wc.Client, k, jirapkg.StatusInProgress); err != nil {
			errs = append(errs, fmt.Errorf("%s transition: %w", k, err))
		} else {
			fmt.Fprintln(cfg.Stdout, tui.Success("Moved "+k+" → "+jirapkg.StatusInProgress))
		}
	}
	return errors.Join(errs...)
}

// ─── take ─────────────────────────────────────────────────────────────────────

func (cfg *Config) execTake(ctx context.Context, args []string) error {
	wc, keys, _, err := cfg.resolveClientAndKeys(args)
	if err != nil {
		return err
	}
	self, err := jirapkg.GetCurrentUser(ctx, wc.Client)
	if err != nil {
		return errors.Wrap(err, "getting current JIRA user")
	}
	var errs []error
	for _, k := range keys {
		if err := jirapkg.AssignToUser(ctx, wc.Client, k, self.AccountID); err != nil {
			errs = append(errs, fmt.Errorf("%s assign: %w", k, err))
			continue
		}
		fmt.Fprintln(cfg.Stdout, tui.Success("Assigned "+k+" to you"))

		projectKey := projectKeyFromIssueKey(k)
		if projectKey == "" {
			continue
		}
		sprints, err := jirapkg.ActiveSprintsForProject(ctx, wc.Client, projectKey)
		if err != nil {
			fmt.Fprintln(cfg.Stderr, tui.Warn(k+": listing sprints: "+err.Error()))
			continue
		}
		if len(sprints) == 0 {
			fmt.Fprintln(cfg.Stderr, tui.Warn(k+": no active sprint found"))
			continue
		}
		// Prefer an actively-running sprint; fall back to the first future sprint.
		sprint := &sprints[0]
		for i := range sprints {
			if sprints[i].State == "active" {
				sprint = &sprints[i]
				break
			}
		}
		if err := jirapkg.MoveToSprint(ctx, wc.Client, sprint.ID, k); err != nil {
			errs = append(errs, fmt.Errorf("%s sprint: %w", k, err))
		} else {
			fmt.Fprintln(cfg.Stdout, tui.Success("Added "+k+" to sprint "+sprint.Name))
		}
	}
	return errors.Join(errs...)
}

// ─── update ───────────────────────────────────────────────────────────────────

func (cfg *Config) resolveUpdateParams(
	ctx context.Context,
	wc *jirapkg.WrappedClient,
	keys []string,
	olcCfg *config.Config,
	priority string,
	storyPoints int,
	assign bool,
	sprint string,
	comment string,
) (updateParams, error) {
	p := updateParams{storyPoints: storyPoints, comment: comment, olcCfg: olcCfg}
	if priority != "" {
		cp, err := jirapkg.ParsePriority(priority)
		if err != nil {
			return p, err
		}
		p.canonicalPriority = cp
	}
	if assign {
		self, err := jirapkg.GetCurrentUser(ctx, wc.Client)
		if err != nil {
			return p, errors.Wrap(err, "getting current JIRA user")
		}
		p.selfAccountID = self.AccountID
	}
	if sprint != "" && len(keys) > 0 {
		if pk := projectKeyFromIssueKey(keys[0]); pk != "" {
			sprints, err := jirapkg.ActiveSprintsForProject(ctx, wc.Client, pk)
			if err != nil {
				fmt.Fprintln(cfg.Stderr, tui.Warn("could not list sprints: "+err.Error()))
			} else if match := jirapkg.FindSprintMatch(sprints, sprint); match == nil {
				fmt.Fprintln(cfg.Stderr, tui.Warn("no sprint matched "+strQuote(sprint)))
			} else {
				p.sprintID = match.ID
				p.sprintName = match.Name
			}
		}
	}
	return p, nil
}

func (cfg *Config) applyUpdateToKey(
	ctx context.Context,
	wc *jirapkg.WrappedClient,
	k string,
	p updateParams,
) []error {
	var errs []error
	if p.canonicalPriority != "" {
		if err := jirapkg.SetPriority(ctx, wc.Client, k, p.canonicalPriority); err != nil {
			errs = append(errs, err)
		} else {
			fmt.Fprintln(cfg.Stdout, tui.Success(k+": priority → "+p.canonicalPriority))
		}
	}
	if p.storyPoints > 0 {
		if err := jirapkg.SetStoryPoints(
			ctx, wc.Client, k, p.storyPoints, p.olcCfg.StoryPointsField,
		); err != nil {
			errs = append(errs, err)
		} else {
			fmt.Fprintf(
				cfg.Stdout,
				"%s\n",
				tui.Success(fmt.Sprintf("%s: story points → %d", k, p.storyPoints)),
			)
		}
	}
	if p.selfAccountID != "" {
		if err := jirapkg.AssignToUser(ctx, wc.Client, k, p.selfAccountID); err != nil {
			errs = append(errs, err)
		} else {
			fmt.Fprintln(cfg.Stdout, tui.Success(k+": assigned to you"))
		}
	}
	if p.sprintID != 0 {
		if err := jirapkg.MoveToSprint(ctx, wc.Client, p.sprintID, k); err != nil {
			errs = append(errs, err)
		} else {
			fmt.Fprintln(cfg.Stdout, tui.Success(k+": added to sprint "+p.sprintName))
		}
	}
	if p.comment != "" {
		if err := jirapkg.AddComment(ctx, wc.Client, k, p.comment); err != nil {
			errs = append(errs, err)
		} else {
			fmt.Fprintln(cfg.Stdout, tui.Success(k+": comment added"))
		}
	}
	return errs
}

func (cfg *Config) execUpdate(
	ctx context.Context,
	args []string,
	priority string,
	storyPoints int,
	assign bool,
	sprint string,
	comment string,
) error {
	if priority == "" && storyPoints == 0 && !assign && sprint == "" && comment == "" {
		return errors.New(
			"update: specify at least one of --priority, --story-points, --assign, --sprint, --comment",
		)
	}
	wc, keys, olcCfg, err := cfg.resolveClientAndKeys(args)
	if err != nil {
		return err
	}
	p, err := cfg.resolveUpdateParams(
		ctx, wc, keys, olcCfg, priority, storyPoints, assign, sprint, comment,
	)
	if err != nil {
		return err
	}
	var errs []error
	for _, k := range keys {
		errs = append(errs, cfg.applyUpdateToKey(ctx, wc, k, p)...)
	}
	return errors.Join(errs...)
}

// ─── transition factory ───────────────────────────────────────────────────────

func (cfg *Config) makeTransition(status string) func(context.Context, []string) error {
	return func(ctx context.Context, args []string) error {
		wc, keys, _, err := cfg.resolveClientAndKeys(args)
		if err != nil {
			return err
		}
		var errs []error
		for _, k := range keys {
			if cfg.AlwaysVerify {
				if !cfg.Confirm(fmt.Sprintf("Transition %s → %s?", k, status), false) {
					fmt.Fprintln(cfg.Stdout, tui.Subtle("Skipped "+k))
					continue
				}
			}
			if err := jirapkg.TransitionTo(ctx, wc.Client, k, status); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", k, err))
			} else {
				fmt.Fprintln(cfg.Stdout, tui.Success("Moved "+k+" → "+status))
			}
		}
		return errors.Join(errs...)
	}
}

// ─── open ─────────────────────────────────────────────────────────────────────

func (cfg *Config) execOpen(_ context.Context, args []string) error {
	wc, keys, _, err := cfg.resolveClientAndKeys(args)
	if err != nil {
		return err
	}
	for _, k := range keys {
		url := jirapkg.BrowseURL(wc.Host, k)
		fmt.Fprintln(cfg.Stdout, tui.Info("Opening "+url))
		if err := tui.OpenBrowser(url); err != nil {
			fmt.Fprintln(cfg.Stderr, tui.Warn("Could not open browser: "+err.Error()))
			fmt.Fprintln(cfg.Stdout, "  "+url)
		}
	}
	return nil
}

// ─── helpers ──────────────────────────────────────────────────────────────────

func (cfg *Config) resolveClientAndKeys(
	args []string,
) (*jirapkg.WrappedClient, []string, *config.Config, error) {
	wc, err := jirapkg.Connect()
	if err != nil {
		if errors.Is(err, jirapkg.ErrNotConfigured) {
			return nil, nil, nil, err
		}
		return nil, nil, nil, errors.Wrap(err, "JIRA client error")
	}

	olcCfg := config.Load()
	keys, err := resolveKeys(args, olcCfg.WorkonPrefix, olcCfg.PreferredJiraProjectKey)
	if err != nil {
		return nil, nil, nil, err
	}
	return wc, keys, olcCfg, nil
}

func resolveKeys(args []string, workonPrefix, defaultProject string) ([]string, error) {
	if len(args) == 0 {
		branch, err := gitpkg.CurrentBranch()
		if err != nil {
			return nil, errors.Wrap(err, "no key provided and couldn't read branch")
		}
		k := jirapkg.ParseFromBranchName(branch, workonPrefix)
		if k == "" {
			return nil, errors.Errorf(
				"no JIRA key found in branch %q; provide one explicitly",
				branch,
			)
		}
		return []string{k}, nil
	}
	var keys []string
	for _, raw := range args {
		k, err := jirapkg.NormalizeKey(raw, defaultProject)
		if err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// projectKeyFromIssueKey returns the project portion of "PROJ-1234" → "PROJ".
func projectKeyFromIssueKey(key string) string {
	if idx := strings.Index(key, "-"); idx > 0 {
		return key[:idx]
	}
	return ""
}

// projectKeyFromBranch extracts a project key from a branch name.
func projectKeyFromBranch(branch, prefix string) string {
	return projectKeyFromIssueKey(jirapkg.ParseFromBranchName(branch, prefix))
}

func strQuote(s string) string { return `"` + s + `"` }

// ─── search ───────────────────────────────────────────────────────────────────

func (s searchResultItem) FilterValue() string { return s.result.Key + " " + s.result.Summary }
func (s searchResultItem) Title() string       { return s.result.Key + "  " + s.result.Summary }
func (s searchResultItem) Description() string {
	assignee := s.result.Assignee
	if assignee == "" {
		assignee = "unassigned"
	}
	return s.result.Status + " · " + assignee
}

func (cfg *Config) execSearch(ctx context.Context, args []string, limit int) error {
	if len(args) == 0 {
		return errors.New("usage: olc jira search <jql>")
	}
	jql := strings.Join(args, " ")

	wc, err := jirapkg.Connect()
	if err != nil {
		return errors.Wrap(err, "JIRA client error")
	}

	fetchCmd := func() tea.Msg {
		results, err := jirapkg.SearchIssues(ctx, wc.Client, wc.Host, jql, limit)
		if err != nil {
			return tui.FetchedMsg{Err: err}
		}
		items := make([]list.Item, len(results))
		for i, r := range results {
			items[i] = searchResultItem{result: r}
		}
		return tui.FetchedMsg{Items: items}
	}

	onEnter := func(item list.Item) {
		r := item.(searchResultItem)
		fmt.Fprintln(cfg.Stdout, tui.Info("Opening "+r.result.URL))
		if err := tui.OpenBrowser(r.result.URL); err != nil {
			fmt.Fprintln(cfg.Stderr, tui.Warn("Could not open browser: "+err.Error()))
			fmt.Fprintln(cfg.Stdout, "  "+r.result.URL)
		}
	}

	model := tui.NewFetchListModel(
		"JIRA search: "+jql,
		"Searching…",
		fetchCmd,
		onEnter,
	)
	p := tea.NewProgram(model, tea.WithContext(ctx))
	result, err := p.Run()
	if err != nil {
		return errors.Wrap(err, "search UI")
	}
	if final := result.(tui.FetchListModel); final.Err != nil {
		return final.Err
	}
	return nil
}
