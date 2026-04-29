// Package tasks implements the "tasks" command.
// It searches GitHub for open pull requests that involve the current user
// across four categories: created, assigned, mentioned, and review-requested.
// Originally a 2020 Hackathon project.
package tasks

import (
	"context"
	"fmt"
	"sync"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	ghpkg "github.com/StevenACoffman/olc/pkg/github"
	"github.com/StevenACoffman/olc/pkg/tui"
)

type category struct {
	key         string
	searchParam string // e.g. "author", "assignee", "mentions", "review-requested"
	items       []ghpkg.IssueSearchResult
}

// taskItem implements list.Item for a PR.
type taskItem struct {
	title string
	desc  string
	url   string
}

// flatEntry is a flat representation of a single PR search result.
type flatEntry struct {
	item ghpkg.IssueSearchResult
}

// Config holds the configuration for the tasks command.
type Config struct {
	*root.Config
	Org       string
	Repo      string
	Created   bool
	Assigned  bool
	Mentioned bool
	Reviewer  bool
	Extra     bool
	Flags     *ff.FlagSet
	Command   *ff.Command
}

// New creates and registers the tasks command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("tasks").SetParent(parent.Flags)
	cfg.Flags.StringVar(
		&cfg.Org,
		0,
		"org",
		"",
		"search a different org (default: owner from git remote)",
	)
	cfg.Flags.StringVar(&cfg.Repo, 0, "repo", "", "narrow search to a specific repo")
	cfg.Flags.BoolVar(&cfg.Created, 'C', "created", "show only PRs you created")
	cfg.Flags.BoolVar(&cfg.Assigned, 'A', "assigned", "show only PRs to which you are assigned")
	cfg.Flags.BoolVar(&cfg.Mentioned, 'M', "mentioned", "show only PRs in which you are mentioned")
	cfg.Flags.BoolVar(
		&cfg.Reviewer,
		'R',
		"reviewer",
		"show only PRs where you are a requested reviewer",
	)
	cfg.Flags.BoolVar(
		&cfg.Extra,
		'x',
		"extra",
		"fetch richer data (CI status + review state) — makes extra API calls",
	)
	cfg.Command = &ff.Command{
		Name:      "tasks",
		Usage:     "olc tasks [FLAGS]",
		ShortHelp: "show open GitHub PRs relevant to you",
		LongHelp: `Tasks searches GitHub for open pull requests that involve you:

  CREATED   — PRs you authored
  ASSIGNED  — PRs to which you are assigned
  MENTIONED — PRs where you are mentioned
  REVIEWER  — PRs where you are requested as a reviewer

Without filters all four categories are shown.  Use -C, -A, -M, -R to
limit output to specific categories.

Use --org to search a different GitHub organisation (default: the owner
from the current repo's git remote).  Use --repo to narrow the search
to one specific repository.

Use --extra to also display CI status (🟢/🟡/🔴/⚪) and review state
for each PR.  This makes many additional GitHub API calls and is slower.

Arrow keys navigate the list, Enter opens a PR in the browser, / to filter,
q or Esc to quit.

Originally a 2020 Hackathon project — expectations should be low!`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

// ── Domain types ──────────────────────────────────────────────────────────────

func (i taskItem) Title() string       { return i.title }
func (i taskItem) Description() string { return i.desc }
func (i taskItem) FilterValue() string { return i.title + " " + i.desc }

// ── exec ──────────────────────────────────────────────────────────────────────

func (cfg *Config) exec(ctx context.Context, _ []string) error {
	fmt.Fprintln(
		cfg.Stdout,
		tui.Subtle(
			"* * * * This was a 2020 Hackathon project, so don't set your expectations too high! * * * *",
		),
	)
	fmt.Fprintln(cfg.Stdout)

	org, ghClient, me, err := cfg.setupClient(ctx)
	if err != nil {
		return err
	}

	location := cfg.buildLocation(org)
	active := cfg.activeCategories()

	fetchCmd := cfg.buildFetchCmd(ctx, ghClient, me, location, active)

	label := fmt.Sprintf("Searching for @%s's open PRs in %s…", me, org)
	m := tui.NewFetchListModel(
		"Open PRs involving you  (↑↓ navigate · Enter open · / filter · q quit)",
		label,
		fetchCmd,
		func(item list.Item) {
			if ti, ok := item.(taskItem); ok {
				_ = tui.OpenBrowser(ti.url)
			}
		},
	)
	result, err := tea.NewProgram(m, tea.WithContext(ctx)).Run()
	if err != nil {
		return errors.Wrap(err, "running tasks UI")
	}
	if final, ok := result.(tui.FetchListModel); ok && final.Err != nil {
		return final.Err
	}
	return nil
}

// setupClient detects the org, creates the GitHub client, and returns the
// authenticated user login.
func (cfg *Config) setupClient(
	ctx context.Context,
) (org string, ghClient *ghpkg.Client, me string, err error) {
	org = cfg.Org
	if org == "" {
		owner, _, e := gitpkg.OwnerAndRepo()
		if e != nil {
			return "", nil, "", errors.Wrap(e, "could not detect org from git remote (use --org)")
		}
		org = owner
	}
	ghClient, err = ghpkg.New(ctx, org, cfg.Repo)
	if err != nil {
		return "", nil, "", errors.Wrap(err, "GitHub auth")
	}
	me, err = ghClient.GetAuthenticatedUser(ctx)
	if err != nil {
		return "", nil, "", errors.Wrap(err, "getting GitHub user")
	}
	return org, ghClient, me, nil
}

// buildLocation returns the GitHub search location qualifier (repo: or org:).
func (cfg *Config) buildLocation(org string) string {
	if cfg.Repo != "" {
		return fmt.Sprintf("repo:%s/%s", org, cfg.Repo)
	}
	return "org:" + org
}

// activeCategories returns the subset of categories that are enabled by flags.
func (cfg *Config) activeCategories() []*category {
	allCategories := []*category{
		{key: "created", searchParam: "author"},
		{key: "assigned", searchParam: "assignee"},
		{key: "mentioned", searchParam: "mentions"},
		{key: "reviewer", searchParam: "review-requested"},
	}
	enabled := map[string]bool{
		"created":   cfg.Created,
		"assigned":  cfg.Assigned,
		"mentioned": cfg.Mentioned,
		"reviewer":  cfg.Reviewer,
	}
	anyFilter := cfg.Created || cfg.Assigned || cfg.Mentioned || cfg.Reviewer
	var active []*category
	for _, cat := range allCategories {
		if !anyFilter || enabled[cat.key] {
			active = append(active, cat)
		}
	}
	return active
}

// buildFetchCmd returns the tea.Cmd that searches GitHub and builds the list items.
func (cfg *Config) buildFetchCmd(
	ctx context.Context,
	ghClient *ghpkg.Client,
	me, location string,
	active []*category,
) tea.Cmd {
	stderr := cfg.Stderr
	extra := cfg.Extra
	return func() tea.Msg {
		fetchCtx, cancelFetch := context.WithCancel(ctx)
		defer cancelFetch()

		if err := cfg.searchCategories(
			fetchCtx, cancelFetch, ghClient, me, location, active, stderr,
		); err != nil {
			return tui.FetchedMsg{Err: err}
		}

		flat := collectFlatEntries(active)

		if extra && len(flat) > 0 {
			cfg.enrichFlatEntries(ctx, ghClient, flat)
		}

		return tui.FetchedMsg{Items: buildListItems(flat)}
	}
}

// searchCategories runs a parallel GitHub search for each active category,
// populating cat.items and returning the first error encountered.
func (cfg *Config) searchCategories(
	fetchCtx context.Context,
	cancelFetch context.CancelFunc,
	ghClient *ghpkg.Client,
	me, location string,
	active []*category,
	stderr interface{ Write([]byte) (int, error) },
) error {
	var mu sync.Mutex
	var fetchErr error
	var wg sync.WaitGroup
	for _, cat := range active {
		wg.Go(func() {
			q := fmt.Sprintf(
				"%s+is:open+is:pr+%s:%s+archived:false",
				location, cat.searchParam, me,
			)
			items, total, err := ghClient.SearchOpenPRs(fetchCtx, q)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if fetchErr == nil {
					fetchErr = errors.Wrapf(err, "fetching %s PRs", cat.key)
				}
				cancelFetch()
				return
			}
			if total > len(items) {
				fmt.Fprintf(
					stderr,
					"%s\n",
					tui.Warn(fmt.Sprintf(
						"%s: only showing first %d of %d results — use --repo to narrow the search",
						cat.key,
						len(items),
						total,
					)),
				)
			}
			cat.items = items
		})
	}
	wg.Wait()
	return fetchErr
}

// collectFlatEntries merges all category items into a single flat slice.
func collectFlatEntries(active []*category) []flatEntry {
	var flat []flatEntry
	for _, cat := range active {
		for _, item := range cat.items {
			flat = append(flat, flatEntry{item: item})
		}
	}
	return flat
}

// enrichFlatEntries optionally fetches CI status and review state for each PR.
func (cfg *Config) enrichFlatEntries(
	ctx context.Context,
	ghClient *ghpkg.Client,
	flat []flatEntry,
) {
	for i := range flat {
		fi := &flat[i]
		owner, repo := fi.item.RepoOwnerName()
		if owner == "" || repo == "" {
			continue
		}
		sha, err := ghClient.GetPRHeadSHA(ctx, owner, repo, fi.item.Number)
		if err != nil {
			sha = ""
		}
		if sha != "" {
			_, _ = ghClient.CIStatus(ctx, owner, repo, sha)
		}
		_, _ = ghClient.ReviewStatusEmoji(ctx, owner, repo, fi.item.Number)
	}
}

// buildListItems converts flat PR entries into bubbletea list items.
func buildListItems(flat []flatEntry) []list.Item {
	listItems := make([]list.Item, 0, len(flat))
	for _, fi := range flat {
		owner, repo := fi.item.RepoOwnerName()
		listItems = append(listItems, taskItem{
			title: fmt.Sprintf("%s %s", tui.PRNum(fi.item.Number), fi.item.Title),
			desc:  fmt.Sprintf("  %s/%s · @%s", owner, repo, fi.item.Author),
			url:   fi.item.HTMLURL,
		})
	}
	return listItems
}
