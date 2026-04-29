// Package prs implements the "prs" (pull-requests) command.
// It shows a categorized view of open GitHub pull requests involving you,
// ported from the original our-lovely-cli-private cmd/pull-requests/.
package prs

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	ghpkg "github.com/StevenACoffman/olc/pkg/github"
	"github.com/StevenACoffman/olc/pkg/reviewers"
	"github.com/StevenACoffman/olc/pkg/tui"
)

const (
	rsWaitingForReviewers reviewStateKind = iota
	rsNoReviewersRequested
	rsCommented
	rsApproved
	rsChangesRequested
)

type reviewStateKind int

type prViewModel struct {
	idx         int // 1-based display index
	title       string
	webURL      string
	reviewState reviewStateKind
	branch      string
}

type prReport struct {
	needsMyReview   []prViewModel
	authoredByMe    []prViewModel
	waitingOnAuthor []prViewModel
	tagsGroupsImIn  []prViewModel
	drafts          []prViewModel
}

// prItem implements list.Item for a PR view model.
type prItem struct {
	vm prViewModel
}

// Config holds the configuration for the prs command.
type Config struct {
	*root.Config
	Org     string
	User    string
	Flags   *ff.FlagSet
	Command *ff.Command
}

// New creates and registers the prs command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("prs").SetParent(parent.Flags)
	cfg.Flags.StringVar(&cfg.Org, 0, "org", "", "GitHub org to search (default: repo owner)")
	cfg.Flags.StringVar(
		&cfg.User,
		0,
		"user",
		"",
		"show PRs for this user instead of yourself (nickname or login)",
	)
	cfg.Command = &ff.Command{
		Name:      "prs",
		Usage:     "olc prs [FLAGS]",
		ShortHelp: "show open pull requests involving you",
		LongHelp: `Prs fetches open GitHub pull requests that involve you and groups them into
five categories:

  NEEDS MY REVIEW    — you are a requested reviewer
  AUTHORED BY ME     — you created the PR
  WAITING ON AUTHOR  — you have already reviewed; ball is in the author's court
  TAGS GROUPS I'M IN — tagged via a team you belong to (not a direct request)
  DRAFTS             — draft PRs not authored by you

Review state indicators shown beside each title:
  ⏳ waiting for reviewers   ✅ approved   💬 commented
  ⛔ changes requested       👀 no reviewers requested

Arrow keys navigate the list, Enter opens a PR in the browser, / to filter,
q or Esc to quit.`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, _ []string) error {
	ghClient, err := ghpkg.NewFromRepo(ctx)
	if err != nil {
		return errors.Wrap(err, "GitHub auth")
	}
	owner := ghClient.Owner

	me, err := cfg.resolveUser(ctx, ghClient)
	if err != nil {
		return err
	}

	org := cfg.Org
	if org == "" {
		org = owner
	}

	fetchCmd := cfg.buildFetchCmd(ctx, ghClient, me, org, cfg.Stderr)

	label := fmt.Sprintf("Searching %s for @%s's open PRs…", org, me)
	m := tui.NewFetchListModel(
		"Open PRs  (↑↓ navigate · Enter open · / filter · q quit)",
		label,
		fetchCmd,
		func(item list.Item) {
			if pi, ok := item.(prItem); ok {
				_ = tui.OpenBrowser(pi.vm.webURL)
			}
		},
	)
	result, err := tea.NewProgram(m, tea.WithContext(ctx)).Run()
	if err != nil {
		return errors.Wrap(err, "running prs UI")
	}
	if final, ok := result.(tui.FetchListModel); ok && final.Err != nil {
		return final.Err
	}
	return nil
}

// resolveUser determines whose PRs to show: either the --user flag value or the
// authenticated GitHub user.
func (cfg *Config) resolveUser(ctx context.Context, ghClient *ghpkg.Client) (string, error) {
	if cfg.User != "" {
		logins, _ := reviewers.ResolveCSV(cfg.User)
		if len(logins) == 0 {
			return "", errors.Errorf("could not resolve user %q", cfg.User)
		}
		fmt.Fprintf(cfg.Stdout, "  Showing PRs for: %s\n", tui.Bold(logins[0]))
		return logins[0], nil
	}
	fmt.Fprint(cfg.Stdout, "  Authenticating… ")
	me, err := ghClient.GetAuthenticatedUser(ctx)
	if err != nil {
		return "", errors.Wrap(err, "getting authenticated user")
	}
	fmt.Fprintf(cfg.Stdout, "%s\n", tui.Bold(me))
	return me, nil
}

// buildFetchCmd returns the tea.Cmd that searches GitHub and builds the list items.
func (cfg *Config) buildFetchCmd(
	ctx context.Context,
	ghClient *ghpkg.Client,
	meLogin, orgName string,
	stderr io.Writer,
) tea.Cmd {
	return func() tea.Msg {
		prs, err := cfg.fetchPRDetails(ctx, ghClient, meLogin, orgName, stderr)
		if err != nil {
			return tui.FetchedMsg{Err: err}
		}

		rpt := buildReport(meLogin, prs)

		var flat []prViewModel
		counter := 1
		assignIndices(rpt.needsMyReview, &counter, &flat)
		assignIndices(rpt.authoredByMe, &counter, &flat)
		assignIndices(rpt.waitingOnAuthor, &counter, &flat)
		assignIndices(rpt.tagsGroupsImIn, &counter, &flat)
		assignIndices(rpt.drafts, &counter, &flat)

		listItems := make([]list.Item, len(flat))
		for i, vm := range flat {
			listItems[i] = prItem{vm: vm}
		}
		return tui.FetchedMsg{Items: listItems}
	}
}

// fetchPRDetails runs the two parallel GitHub searches, deduplicates results,
// fetches full PR details concurrently, and returns the merged slice.
func (cfg *Config) fetchPRDetails(
	ctx context.Context,
	ghClient *ghpkg.Client,
	meLogin, orgName string,
	stderr io.Writer,
) ([]*ghpkg.PRDetail, error) {
	searchCtx, cancelSearch := context.WithCancel(ctx)
	defer cancelSearch()

	type searchResult struct {
		items []ghpkg.IssueSearchResult
		total int
		err   error
	}
	ch1 := make(chan searchResult, 1)
	ch2 := make(chan searchResult, 1)

	go func() {
		q := fmt.Sprintf("org:%s is:open is:pr involves:%s archived:false", orgName, meLogin)
		items, total, err := ghClient.SearchOpenPRs(searchCtx, q)
		ch1 <- searchResult{items, total, err}
	}()
	go func() {
		q := fmt.Sprintf(
			"-involves:%s org:%s is:open is:pr review-requested:%s archived:false",
			meLogin, orgName, meLogin,
		)
		items, total, err := ghClient.SearchOpenPRs(searchCtx, q)
		ch2 <- searchResult{items, total, err}
	}()

	r1 := <-ch1
	r2 := <-ch2
	if r1.err != nil {
		cancelSearch()
		return nil, errors.Wrap(r1.err, "search (involves)")
	}
	if r2.err != nil {
		return nil, errors.Wrap(r2.err, "search (review-requested)")
	}
	for _, r := range []searchResult{r1, r2} {
		if r.total > len(r.items) {
			fmt.Fprintf(
				stderr,
				"%s\n",
				tui.Warn(fmt.Sprintf(
					"only showing first %d of %d results — use --org to narrow the search",
					len(r.items), r.total,
				)),
			)
		}
	}

	allItems := deduplicateByURL(r1.items, r2.items)
	return fetchConcurrentPRDetails(ctx, ghClient, allItems, stderr), nil
}

// deduplicateByURL merges two search result slices, removing duplicates by HTML URL.
func deduplicateByURL(
	a, b []ghpkg.IssueSearchResult,
) []ghpkg.IssueSearchResult {
	seen := map[string]bool{}
	var out []ghpkg.IssueSearchResult
	for _, items := range [][]ghpkg.IssueSearchResult{a, b} {
		for _, item := range items {
			if !seen[item.HTMLURL] {
				seen[item.HTMLURL] = true
				out = append(out, item)
			}
		}
	}
	return out
}

// fetchConcurrentPRDetails fetches full PR details for each item using a
// concurrency semaphore of 8, logging skipped items to stderr.
func fetchConcurrentPRDetails(
	ctx context.Context,
	ghClient *ghpkg.Client,
	allItems []ghpkg.IssueSearchResult,
	stderr io.Writer,
) []*ghpkg.PRDetail {
	type detailResult struct {
		idx    int
		detail *ghpkg.PRDetail
		err    error
	}
	const prFetchConcurrency = 8
	detResults := make([]detailResult, len(allItems))
	sem := make(chan struct{}, prFetchConcurrency)
	var wg sync.WaitGroup

	for i, item := range allItems {
		wg.Add(1)
		go func(i int, item ghpkg.IssueSearchResult) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			prOwner, prRepo := item.RepoOwnerName()
			detail, err := ghClient.GetPRDetail(ctx, prOwner, prRepo, item.Number)
			detResults[i] = detailResult{idx: i, detail: detail, err: err}
		}(i, item)
	}
	wg.Wait()

	var prs []*ghpkg.PRDetail
	for _, res := range detResults {
		if res.err != nil {
			fmt.Fprintln(stderr, tui.Warn("skipping PR: "+res.err.Error()))
			continue
		}
		prs = append(prs, res.detail)
	}
	return prs
}

// assignIndices sets the 1-based display index on each prViewModel and appends to flat.
func assignIndices(vms []prViewModel, counter *int, flat *[]prViewModel) {
	for i := range vms {
		vms[i].idx = *counter
		*counter++
		*flat = append(*flat, vms[i])
	}
}

// ── PR list item ──────────────────────────────────────────────────────────────

func (i prItem) Title() string {
	return fmt.Sprintf("[%d] %s %s", i.vm.idx, reviewStateEmoji(i.vm.reviewState), i.vm.title)
}

func (i prItem) Description() string {
	return fmt.Sprintf("  %s · %s", i.vm.branch, i.vm.webURL)
}
func (i prItem) FilterValue() string { return i.vm.title }

// ── Business logic (ported from business-logic.ts) ───────────────────────────

func buildReport(myLogin string, prs []*ghpkg.PRDetail) prReport {
	var authoredByMe, rest1 []*ghpkg.PRDetail
	for _, pr := range prs {
		if pr.Creator == myLogin {
			authoredByMe = append(authoredByMe, pr)
		} else {
			rest1 = append(rest1, pr)
		}
	}

	var drafts, rest2 []*ghpkg.PRDetail
	for _, pr := range rest1 {
		if pr.Draft {
			drafts = append(drafts, pr)
		} else {
			rest2 = append(rest2, pr)
		}
	}

	var needsMyReview, rest3 []*ghpkg.PRDetail
	for _, pr := range rest2 {
		if slices.Contains(pr.RequestedReviewers, myLogin) {
			needsMyReview = append(needsMyReview, pr)
		} else {
			rest3 = append(rest3, pr)
		}
	}

	var waitingOnAuthor, tagsGroupsImIn []*ghpkg.PRDetail
	for _, pr := range rest3 {
		iReviewed := false
		for _, r := range pr.Reviews {
			if r.Reviewer == myLogin {
				iReviewed = true
				break
			}
		}
		if iReviewed {
			waitingOnAuthor = append(waitingOnAuthor, pr)
		} else {
			tagsGroupsImIn = append(tagsGroupsImIn, pr)
		}
	}

	return prReport{
		needsMyReview:   formatPRs(needsMyReview),
		authoredByMe:    formatPRs(authoredByMe),
		waitingOnAuthor: formatPRs(waitingOnAuthor),
		tagsGroupsImIn:  formatPRs(tagsGroupsImIn),
		drafts:          formatPRs(drafts),
	}
}

func formatPRs(prs []*ghpkg.PRDetail) []prViewModel {
	out := make([]prViewModel, len(prs))
	for i, pr := range prs {
		title := pr.Title
		if pr.Draft {
			title = "DRAFT · " + title
		}
		out[i] = prViewModel{
			title:       title,
			webURL:      pr.HTMLURL,
			reviewState: computeReviewState(pr),
			branch:      pr.Branch,
		}
	}
	return out
}

// computeReviewState mirrors the TypeScript reviewState() function exactly.
func computeReviewState(pr *ghpkg.PRDetail) reviewStateKind {
	// "In-inbox" reviews: not from the creator, and reviewer is no longer a
	// pending requestee (i.e. they have already submitted a review).
	var inInbox []ghpkg.PRReview
	for _, r := range pr.Reviews {
		if r.Reviewer == pr.Creator {
			continue
		}
		if slices.Contains(pr.RequestedReviewers, r.Reviewer) {
			continue
		}
		inInbox = append(inInbox, r)
	}

	if len(inInbox) > 0 {
		for _, r := range inInbox {
			if r.State == "CHANGES_REQUESTED" {
				return rsChangesRequested
			}
		}
		for _, r := range inInbox {
			if r.State == "APPROVED" {
				return rsApproved
			}
		}
		for _, r := range inInbox {
			if r.State == "COMMENTED" {
				return rsCommented
			}
		}
	}

	// Any non-creator requested reviewers still pending?
	for _, login := range pr.RequestedReviewers {
		if login != pr.Creator {
			return rsWaitingForReviewers
		}
	}
	return rsNoReviewersRequested
}

func reviewStateEmoji(rs reviewStateKind) string {
	switch rs {
	case rsWaitingForReviewers:
		return "⏳"
	case rsNoReviewersRequested:
		return "👀"
	case rsApproved:
		return "✅"
	case rsChangesRequested:
		return "⛔"
	case rsCommented:
		return "💬"
	default:
		return "?"
	}
}
