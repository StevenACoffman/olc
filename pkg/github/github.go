// Package github wraps go-github and go-gh to provide GitHub API operations.
// Authentication is handled by go-gh, which reads the token written by `gh auth login`.
package github

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/cli/go-gh/v2/pkg/auth"
	"github.com/cockroachdb/errors"
	gogithub "github.com/google/go-github/v84/github"
	"golang.org/x/oauth2"

	gitpkg "github.com/StevenACoffman/olc/pkg/git"
)

// ReviewPolicyApproved, ReviewPolicyChangesRequested, and ReviewPolicyNoApprovals
// enumerate the outcomes of CheckReviewPolicy.
const (
	ReviewPolicyApproved         ReviewPolicy = iota // approved; proceed normally
	ReviewPolicyChangesRequested                     // blocked; author must address
	ReviewPolicyNoApprovals                          // no review yet; caller should confirm
)

// IntegrationBranchLabel is the GitHub label applied to all non-normal PR flows
// (feature-branch, deploy-branch, merge-queue).
const IntegrationBranchLabel = "integration-branch"

// searchPageSize is the per-page limit used for all GitHub search/list calls.
// The GitHub API caps this at 100.
const searchPageSize = 100

// ErrUpdateBranchConflict is returned by UpdateBranch when GitHub reports that
// the merge would produce conflicts that must be resolved manually.
var ErrUpdateBranchConflict = errors.New("merge conflict: branch cannot be updated automatically")

// Client holds an authenticated go-github client bound to an owner/repo.
type Client struct {
	gh    *gogithub.Client
	Owner string
	Repo  string
}

// ReviewPolicy is the outcome of checking a PR's review state against the
// landing policy.
type ReviewPolicy int

// PRDetail holds the full data about a pull request needed for the prs report.
type PRDetail struct {
	Number             int
	Title              string
	HTMLURL            string
	Creator            string
	Branch             string
	Draft              bool
	RequestedReviewers []string
	Reviews            []PRReview
}

// PRReview holds a single reviewer's state on a pull request.
type PRReview struct {
	Reviewer string
	State    string
}

// IssueSearchResult holds the fields from a GitHub issue/PR search result that
// the tasks and marley commands need.
type IssueSearchResult struct {
	Number  int
	Title   string
	HTMLURL string
	Author  string
	RepoURL string // e.g. "https://api.github.com/repos/owner/repo"
}

// NewFromRepo creates a Client by reading the owner/repo from the current git
// repository's origin remote. It is the preferred constructor for commands
// that do not need a specific owner/repo override.
func NewFromRepo(ctx context.Context) (*Client, error) {
	owner, repo, err := gitpkg.OwnerAndRepo()
	if err != nil {
		return nil, errors.Wrap(err, "reading repo origin")
	}
	return New(ctx, owner, repo)
}

// New creates a Client from the token managed by gh CLI.
// Requires the user to have run `gh auth login` at least once.
func New(ctx context.Context, owner, repo string) (*Client, error) {
	token, _ := auth.TokenForHost("github.com")
	if token == "" {
		return nil, errors.New("no GitHub token found; run `gh auth login` first")
	}
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})
	tc := oauth2.NewClient(ctx, ts)
	return &Client{
		gh:    gogithub.NewClient(tc),
		Owner: owner,
		Repo:  repo,
	}, nil
}

// NewClients creates both a REST and GraphQL GitHub client from the current
// git repository's origin remote. It is the preferred constructor for commands
// that need both clients.
//
// Return semantics:
//   - (nil, nil, err)    — REST auth failed; err is wrapped "GitHub auth: ..."
//   - (rest, nil, err)   — REST succeeded, GraphQL failed; rest is valid,
//     err is wrapped "GitHub GraphQL auth: ...". Callers
//     that treat GraphQL as optional (e.g. land) may
//     proceed with rest alone and warn on the error.
//   - (rest, gql, nil)   — both clients ready
func NewClients(ctx context.Context) (*Client, *GraphQLClient, error) {
	rest, err := NewFromRepo(ctx)
	if err != nil {
		return nil, nil, errors.Wrap(err, "GitHub auth")
	}
	gql, err := NewGraphQL(ctx, rest.Owner, rest.Repo)
	if err != nil {
		return rest, nil, errors.Wrap(err, "GitHub GraphQL auth")
	}
	return rest, gql, nil
}

// ResolvePR returns the open pull request identified by prNumber (if non-zero)
// or by the current git branch (if zero). Returns an error if no PR is found.
func (c *Client) ResolvePR(ctx context.Context, prNumber int) (*gogithub.PullRequest, error) {
	if prNumber != 0 {
		return c.GetPRByNumber(ctx, prNumber)
	}
	branch, err := gitpkg.CurrentBranch()
	if err != nil {
		return nil, errors.Wrap(err, "reading branch")
	}
	pr, err := c.GetOpenPRForBranch(ctx, branch)
	if err != nil {
		return nil, errors.Wrapf(err, "looking up PR for branch %q", branch)
	}
	if pr == nil {
		return nil, errors.Errorf(
			"no open PR found for branch %q; run `olc pr` to create one",
			branch,
		)
	}
	return pr, nil
}

// GetAuthenticatedUser returns the login of the currently authenticated user.
func (c *Client) GetAuthenticatedUser(ctx context.Context) (string, error) {
	u, _, err := c.gh.Users.Get(ctx, "")
	if err != nil {
		return "", err
	}
	return u.GetLogin(), nil
}

// GetDefaultBranch returns the repository's default branch (usually "main").
func (c *Client) GetDefaultBranch(ctx context.Context) (string, error) {
	repo, _, err := c.gh.Repositories.Get(ctx, c.Owner, c.Repo)
	if err != nil {
		return "", err
	}
	return repo.GetDefaultBranch(), nil
}

// GetOpenPRForBranch returns the first open pull request whose head matches branch,
// or nil if none exists.
func (c *Client) GetOpenPRForBranch(
	ctx context.Context,
	branch string,
) (*gogithub.PullRequest, error) {
	prs, _, err := c.gh.PullRequests.List(ctx, c.Owner, c.Repo, &gogithub.PullRequestListOptions{
		Head:  c.Owner + ":" + branch,
		State: "open",
	})
	if err != nil {
		return nil, err
	}
	if len(prs) == 0 {
		return nil, nil //nolint:nilnil // nil PR + nil error = "not found"; callers check pointer
	}
	return prs[0], nil
}

// GetPRByNumber fetches a specific pull request by its number.
func (c *Client) GetPRByNumber(ctx context.Context, number int) (*gogithub.PullRequest, error) {
	pr, _, err := c.gh.PullRequests.Get(ctx, c.Owner, c.Repo, number)
	if err != nil {
		return nil, err
	}
	return pr, nil
}

// CreatePR opens a new pull request.
func (c *Client) CreatePR(
	ctx context.Context,
	title, body, head, base string,
	draft bool,
) (*gogithub.PullRequest, error) {
	pr, _, err := c.gh.PullRequests.Create(ctx, c.Owner, c.Repo, &gogithub.NewPullRequest{
		Title: new(title),
		Body:  new(body),
		Head:  new(head),
		Base:  new(base),
		Draft: new(draft),
	})
	if err != nil {
		return nil, err
	}
	return pr, nil
}

// UpdatePR replaces the title and/or body of an existing pull request.
func (c *Client) UpdatePR(ctx context.Context, number int, title, body string) error {
	_, _, err := c.gh.PullRequests.Edit(ctx, c.Owner, c.Repo, number, &gogithub.PullRequest{
		Title: new(title),
		Body:  new(body),
	})
	return err
}

// MergePR squash-merges a pull request.
func (c *Client) MergePR(ctx context.Context, number int, commitTitle, commitMsg string) error {
	_, _, err := c.gh.PullRequests.Merge(ctx, c.Owner, c.Repo, number, commitMsg,
		&gogithub.PullRequestOptions{
			CommitTitle: commitTitle,
			MergeMethod: "squash",
		},
	)
	return err
}

// AddLabels adds labels to a pull request (issues and PRs share the same endpoint).
func (c *Client) AddLabels(ctx context.Context, number int, labels []string) error {
	_, _, err := c.gh.Issues.AddLabelsToIssue(ctx, c.Owner, c.Repo, number, labels)
	return err
}

// RequestReviewers requests reviews from individual GitHub users (logins) and/or
// GitHub teams (slugs, without the org prefix). Either slice may be nil.
func (c *Client) RequestReviewers(ctx context.Context, number int, logins, teams []string) error {
	_, _, err := c.gh.PullRequests.RequestReviewers(ctx, c.Owner, c.Repo, number,
		gogithub.ReviewersRequest{Reviewers: logins, TeamReviewers: teams},
	)
	return err
}

// AddSubscribers adds users as assignees (approximating "CC" / subscribers).
func (c *Client) AddSubscribers(ctx context.Context, number int, logins []string) error {
	_, _, err := c.gh.Issues.AddAssignees(ctx, c.Owner, c.Repo, number, logins)
	return err
}

// ListRecentCommitSubjects returns the one-line subjects of commits in head that
// are not in base, using the GitHub compare endpoint.
func (c *Client) ListRecentCommitSubjects(
	ctx context.Context,
	base, head string,
) ([]string, error) {
	cmp, _, err := c.gh.Repositories.CompareCommits(ctx, c.Owner, c.Repo, base, head, nil)
	if err != nil {
		return nil, err
	}
	var subjects []string
	for _, commit := range cmp.Commits {
		msg := commit.GetCommit().GetMessage()
		if idx := strings.Index(msg, "\n"); idx >= 0 {
			msg = msg[:idx]
		}
		subjects = append(subjects, strings.TrimSpace(msg))
	}
	return subjects, nil
}

// PRReviewStatus returns "approved", "changes_requested", "pending", or "".
// ignoreBots is an optional list of bot logins whose reviews are excluded
// (e.g. from ka.land.ignoreBotComments). Pass nil to disable filtering.
func (c *Client) PRReviewStatus(
	ctx context.Context,
	number int,
	ignoreBots []string,
) (string, error) {
	reviews, _, err := c.gh.PullRequests.ListReviews(ctx, c.Owner, c.Repo, number, nil)
	if err != nil {
		return "", err
	}
	// Take the most recent review state per reviewer, skipping bots.
	latest := map[string]string{}
	for _, r := range reviews {
		login := r.GetUser().GetLogin()
		if r.GetUser().GetType() == "Bot" || containsString(ignoreBots, login) {
			continue
		}
		latest[login] = r.GetState()
	}
	for _, state := range latest {
		if state == "CHANGES_REQUESTED" {
			return "changes_requested", nil
		}
	}
	for _, state := range latest {
		if state == "APPROVED" {
			return "approved", nil
		}
	}
	if len(latest) > 0 {
		return "pending", nil
	}
	return "", nil
}

// containsString reports whether s is in the slice.
func containsString(slice []string, s string) bool {
	return slices.Contains(slice, s)
}

// CheckReviewPolicy fetches the review status for the given PR and maps it to
// a ReviewPolicy. A network error returns (ReviewPolicyApproved, err) so the
// caller can decide whether to treat it as blocking. ignoreBots filters
// reviews from specific bot accounts (see ka.land.ignoreBotComments).
func (c *Client) CheckReviewPolicy(
	ctx context.Context,
	number int,
	ignoreBots []string,
) (ReviewPolicy, error) {
	status, err := c.PRReviewStatus(ctx, number, ignoreBots)
	if err != nil {
		return ReviewPolicyApproved, err
	}
	switch status {
	case "changes_requested":
		return ReviewPolicyChangesRequested, nil
	case "", "pending":
		return ReviewPolicyNoApprovals, nil
	default:
		return ReviewPolicyApproved, nil
	}
}

// PRURL returns the HTML URL of a pull request.
func PRURL(owner, repo string, number int) string {
	return fmt.Sprintf("https://github.com/%s/%s/pull/%d", owner, repo, number)
}

// PRHasLabel reports whether the given pull request has the named label.
// Returns false if pr is nil.
func PRHasLabel(pr *gogithub.PullRequest, label string) bool {
	if pr == nil {
		return false
	}
	for _, l := range pr.Labels {
		if l.GetName() == label {
			return true
		}
	}
	return false
}

// GetPRDetail fetches full PR metadata plus the list of submitted reviews.
func (c *Client) GetPRDetail(
	ctx context.Context,
	owner, repo string,
	number int,
) (*PRDetail, error) {
	pr, _, err := c.gh.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return nil, err
	}
	reviews, _, err := c.gh.PullRequests.ListReviews(ctx, owner, repo, number, nil)
	if err != nil {
		return nil, err
	}

	var requestedReviewers []string
	for _, u := range pr.RequestedReviewers {
		requestedReviewers = append(requestedReviewers, u.GetLogin())
	}
	var prReviews []PRReview
	for _, r := range reviews {
		prReviews = append(prReviews, PRReview{
			Reviewer: r.GetUser().GetLogin(),
			State:    r.GetState(),
		})
	}

	return &PRDetail{
		Number:             pr.GetNumber(),
		Title:              pr.GetTitle(),
		HTMLURL:            pr.GetHTMLURL(),
		Creator:            pr.GetUser().GetLogin(),
		Branch:             pr.GetHead().GetRef(),
		Draft:              pr.GetDraft(),
		RequestedReviewers: requestedReviewers,
		Reviews:            prReviews,
	}, nil
}

// RepoOwnerName parses the owner and repository name from the IssueSearchResult's
// repository URL.
func (r IssueSearchResult) RepoOwnerName() (owner, repo string) {
	parts := strings.Split(strings.TrimRight(r.RepoURL, "/"), "/")
	if len(parts) < 2 {
		return "", ""
	}
	return parts[len(parts)-2], parts[len(parts)-1]
}

// SearchOpenPRs searches GitHub open pull requests matching the given query and
// returns the matching items together with the total result count.
func (c *Client) SearchOpenPRs(
	ctx context.Context,
	query string,
) ([]IssueSearchResult, int, error) {
	result, _, err := c.gh.Search.Issues(ctx, query, &gogithub.SearchOptions{
		ListOptions: gogithub.ListOptions{PerPage: searchPageSize},
	})
	if err != nil {
		return nil, 0, err
	}
	var items []IssueSearchResult
	for _, issue := range result.Issues {
		items = append(items, IssueSearchResult{
			Number:  issue.GetNumber(),
			Title:   issue.GetTitle(),
			HTMLURL: issue.GetHTMLURL(),
			Author:  issue.GetUser().GetLogin(),
			RepoURL: issue.GetRepositoryURL(),
		})
	}
	return items, result.GetTotal(), nil
}

// SearchInvolves searches GitHub issues/PRs involving the given user (mentions,
// comments, assignments) on the specified date string "YYYY-MM-DD".
func (c *Client) SearchInvolves(
	ctx context.Context,
	org, user, date string,
) ([]IssueSearchResult, error) {
	query := fmt.Sprintf("org:%s+involves:%s+updated:%s", org, user, date)
	result, _, err := c.gh.Search.Issues(ctx, query, &gogithub.SearchOptions{
		ListOptions: gogithub.ListOptions{PerPage: 5},
	})
	if err != nil {
		return nil, err
	}
	var items []IssueSearchResult
	for _, issue := range result.Issues {
		items = append(items, IssueSearchResult{
			Number:  issue.GetNumber(),
			Title:   issue.GetTitle(),
			HTMLURL: issue.GetHTMLURL(),
			Author:  issue.GetUser().GetLogin(),
			RepoURL: issue.GetRepositoryURL(),
		})
	}
	return items, nil
}

// GetPRHeadSHA returns the head commit SHA for the given pull request number.
func (c *Client) GetPRHeadSHA(ctx context.Context, owner, repo string, number int) (string, error) {
	pr, _, err := c.gh.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return "", err
	}
	return pr.GetHead().GetSHA(), nil
}

// CIStatus returns an emoji representing the overall CI check run status for
// the given git ref (usually a commit SHA).
// 🟡 = in progress, 🔴 = failed, 🟢 = success, ⚪ = no checks / neutral.
func (c *Client) CIStatus(ctx context.Context, owner, repo, ref string) (string, error) {
	runs, _, err := c.gh.Checks.ListCheckRunsForRef(
		ctx,
		owner,
		repo,
		ref,
		&gogithub.ListCheckRunsOptions{
			ListOptions: gogithub.ListOptions{PerPage: searchPageSize},
		},
	)
	if err != nil {
		return "?", err
	}
	for _, r := range runs.CheckRuns {
		if r.GetStatus() != "completed" {
			return "🟡", nil
		}
	}
	for _, r := range runs.CheckRuns {
		switch r.GetConclusion() {
		case "failure", "cancelled", "timed_out", "action_required":
			return "🔴", nil
		}
	}
	for _, r := range runs.CheckRuns {
		if r.GetConclusion() == "success" {
			return "🟢", nil
		}
	}
	return "⚪", nil
}

// ReviewStatusEmoji returns an emoji+login string summarising the review state
// of the given pull request.
func (c *Client) ReviewStatusEmoji(
	ctx context.Context,
	owner, repo string,
	number int,
) (string, error) {
	reviews, _, err := c.gh.PullRequests.ListReviews(ctx, owner, repo, number, nil)
	if err != nil {
		return "", err
	}
	var approved, rejected, commented []string
	for _, r := range reviews {
		login := r.GetUser().GetLogin()
		switch r.GetState() {
		case "APPROVED":
			approved = append(approved, login)
		case "CHANGES_REQUESTED":
			rejected = append(rejected, login)
		case "COMMENTED":
			commented = append(commented, login)
		}
	}
	if len(approved) > 0 && len(rejected) > 0 {
		return "🔄 ✅ (mixed)", nil
	}
	if len(rejected) > 0 {
		return "🔄 " + strings.Join(rejected, ", "), nil
	}
	if len(approved) > 1 {
		return "✅ (multiple)", nil
	}
	if len(approved) == 1 {
		return "✅ " + approved[0], nil
	}
	if len(commented) > 1 {
		return "🗣 (multiple)", nil
	}
	if len(commented) == 1 {
		return "🗣 " + commented[0], nil
	}
	return "(needs review)", nil
}

// AuditQueueURL returns the GitHub search URL for closed PRs awaiting your review
// that have the "audit" label but no review yet.
func AuditQueueURL(login string) string {
	return fmt.Sprintf(
		"https://github.com/pulls?q=is%%3Apr+archived%%3Afalse+sort%%3Aupdated-desc"+
			"+review-requested%%3A%s+is%%3Aclosed+review%%3Anone+label%%3Aaudit",
		login,
	)
}

// CreateIssueComment posts a comment on a pull request or issue.
func (c *Client) CreateIssueComment(
	ctx context.Context,
	owner, repo string,
	number int,
	body string,
) error {
	_, _, err := c.gh.Issues.CreateComment(ctx, owner, repo, number, &gogithub.IssueComment{
		Body: new(body),
	})
	return err
}

// AddIssueLabels adds labels to a pull request or issue in any repo.
func (c *Client) AddIssueLabels(
	ctx context.Context,
	owner, repo string,
	number int,
	labels []string,
) error {
	_, _, err := c.gh.Issues.AddLabelsToIssue(ctx, owner, repo, number, labels)
	return err
}

// RemoveIssueLabel removes a label from a pull request or issue, ignoring 404.
func (c *Client) RemoveIssueLabel(
	ctx context.Context,
	owner, repo string,
	number int,
	label string,
) error {
	_, err := c.gh.Issues.RemoveLabelForIssue(ctx, owner, repo, number, label)
	if err != nil {
		var errResp *gogithub.ErrorResponse
		if errors.As(err, &errResp) && errResp.Response.StatusCode == http.StatusNotFound {
			return nil
		}
		return err
	}
	return nil
}

// HasAnyReview returns true if the pull request has at least one review.
func (c *Client) HasAnyReview(ctx context.Context, owner, repo string, number int) (bool, error) {
	reviews, _, err := c.gh.PullRequests.ListReviews(ctx, owner, repo, number, nil)
	if err != nil {
		return false, err
	}
	return len(reviews) > 0, nil
}

// ListChildPRs returns all open pull requests whose base branch equals
// baseBranch — i.e. PRs that are stacked on top of baseBranch.
func (c *Client) ListChildPRs(
	ctx context.Context,
	baseBranch string,
) ([]*gogithub.PullRequest, error) {
	prs, _, err := c.gh.PullRequests.List(ctx, c.Owner, c.Repo, &gogithub.PullRequestListOptions{
		State:       "open",
		Base:        baseBranch,
		ListOptions: gogithub.ListOptions{PerPage: searchPageSize},
	})
	return prs, err
}

// UpdatePRBase changes the base branch of an existing pull request.
// GitHub's PATCH /pulls endpoint expects {"base": "branch-name"} as a plain
// string, which go-github's Edit method does not produce for the Base field,
// so we build the request manually using the authenticated client.
func (c *Client) UpdatePRBase(ctx context.Context, number int, newBase string) error {
	body := struct {
		Base string `json:"base"`
	}{Base: newBase}
	url := fmt.Sprintf("repos/%s/%s/pulls/%d", c.Owner, c.Repo, number)
	req, err := c.gh.NewRequest("PATCH", url, body)
	if err != nil {
		return err
	}
	_, err = c.gh.Do(ctx, req, nil)
	return err
}

// UpdateBranch asks GitHub to merge the PR's current base branch into its head
// branch (the "Update branch" button in the GitHub UI). Returns
// ErrUpdateBranchConflict when GitHub reports a merge conflict (HTTP 422).
func (c *Client) UpdateBranch(ctx context.Context, number int) error {
	_, _, err := c.gh.PullRequests.UpdateBranch(ctx, c.Owner, c.Repo, number, nil)
	if err != nil {
		var errResp *gogithub.ErrorResponse
		if errors.As(err, &errResp) &&
			errResp.Response.StatusCode == http.StatusUnprocessableEntity {
			return ErrUpdateBranchConflict
		}
		return err
	}
	return nil
}

// ListReviewRequests returns the logins of requested user reviewers and slugs of
// requested team reviewers for the given pull request.
func (c *Client) ListReviewRequests(
	ctx context.Context,
	owner, repo string,
	number int,
) (userLogins, teamSlugs []string, err error) {
	reviewers, _, err := c.gh.PullRequests.ListReviewers(ctx, owner, repo, number)
	if err != nil {
		return nil, nil, err
	}
	for _, u := range reviewers.Users {
		userLogins = append(userLogins, u.GetLogin())
	}
	for _, t := range reviewers.Teams {
		teamSlugs = append(teamSlugs, t.GetSlug())
	}
	return userLogins, teamSlugs, nil
}
