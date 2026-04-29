// Package github — GraphQL client for GitHub API v4 operations not available
// via the REST API (merge queue, auto-merge, rich PR state).
package github

import (
	"context"
	"slices"

	"github.com/cli/go-gh/v2/pkg/auth"
	"github.com/cockroachdb/errors"
	"github.com/shurcooL/githubv4"
	"golang.org/x/oauth2"
)

// PRMergeStatus holds merge-queue and merge-state information for a pull request.
// These fields are only available via GraphQL.
type PRMergeStatus struct {
	NodeID              string
	Title               string
	Number              int
	State               githubv4.PullRequestState
	IsDraft             bool
	IsInMergeQueue      bool
	IsMergeQueueEnabled bool
	AutoMergeEnabled    bool
	MergeStateStatus    githubv4.MergeStateStatus
	Merged              bool
	BaseRefName         string
	// BaseInMergeQueue is true when any PR whose base is the same branch is
	// currently in the merge queue (i.e. the base branch itself is being deployed).
	BaseInMergeQueue bool
}

// AuditPR holds the fields returned by the audit PR search query.
type AuditPR struct {
	Number      int
	Title       string
	URL         string
	Body        string
	Author      string // GitHub login, empty for bots
	HeadRefName string
	BaseRefName string
	Labels      []string // label names currently applied
	Owner       string   // repository owner login
	Repo        string   // repository name
}

// GraphQLClient is an authenticated GitHub GraphQL v4 client bound to an owner/repo.
type GraphQLClient struct {
	v4    *githubv4.Client
	Owner string
	Repo  string
}

// NewGraphQL creates a GraphQLClient using the token managed by the gh CLI.
func NewGraphQL(ctx context.Context, owner, repo string) (*GraphQLClient, error) {
	token, _ := auth.TokenForHost("github.com")
	if token == "" {
		return nil, errors.New("no GitHub token found; run `gh auth login` first")
	}
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})
	tc := oauth2.NewClient(ctx, ts)
	return &GraphQLClient{
		v4:    githubv4.NewClient(tc),
		Owner: owner,
		Repo:  repo,
	}, nil
}

// GetPRMergeStatus fetches GraphQL-only PR fields needed for merge/queue decisions.
func (c *GraphQLClient) GetPRMergeStatus(
	ctx context.Context,
	prNumber int,
) (*PRMergeStatus, error) {
	var q struct {
		Repository struct {
			PullRequest struct {
				ID                  githubv4.ID
				Number              githubv4.Int
				Title               githubv4.String
				State               githubv4.PullRequestState
				IsDraft             githubv4.Boolean
				IsInMergeQueue      githubv4.Boolean
				IsMergeQueueEnabled githubv4.Boolean
				Merged              githubv4.Boolean
				MergeStateStatus    githubv4.MergeStateStatus
				AutoMergeRequest    *struct {
					EnabledAt githubv4.DateTime
				}
				BaseRefName githubv4.String
				BaseRef     *struct {
					AssociatedPullRequests struct {
						Nodes []struct {
							IsInMergeQueue githubv4.Boolean
						}
					} `graphql:"associatedPullRequests(first: 100)"` // 100 is the GitHub GraphQL maximum for associatedPullRequests
				}
			} `graphql:"pullRequest(number: $prNumber)"`
		} `graphql:"repository(owner: $owner, name: $name)"`
	}

	vars := map[string]any{
		"owner":    githubv4.String(c.Owner),
		"name":     githubv4.String(c.Repo),
		"prNumber": githubv4.Int(prNumber),
	}

	if err := c.v4.Query(ctx, &q, vars); err != nil {
		return nil, errors.Wrap(err, "GraphQL query")
	}

	pr := q.Repository.PullRequest

	// githubv4.ID is any — the actual value returned by GitHub is a string.
	nodeID, _ := pr.ID.(string)
	if nodeID == "" {
		return nil, errors.New("could not read PR node ID from GraphQL response")
	}

	baseInQueue := false
	if pr.BaseRef != nil {
		for _, node := range pr.BaseRef.AssociatedPullRequests.Nodes {
			if bool(node.IsInMergeQueue) {
				baseInQueue = true
				break
			}
		}
	}

	return &PRMergeStatus{
		NodeID:              nodeID,
		Title:               string(pr.Title),
		Number:              int(pr.Number),
		State:               pr.State,
		IsDraft:             bool(pr.IsDraft),
		IsInMergeQueue:      bool(pr.IsInMergeQueue),
		IsMergeQueueEnabled: bool(pr.IsMergeQueueEnabled),
		AutoMergeEnabled:    pr.AutoMergeRequest != nil,
		MergeStateStatus:    pr.MergeStateStatus,
		Merged:              bool(pr.Merged),
		BaseRefName:         string(pr.BaseRefName),
		BaseInMergeQueue:    baseInQueue,
	}, nil
}

// DequeuePR removes a pull request from the GitHub merge queue.
func (c *GraphQLClient) DequeuePR(ctx context.Context, nodeID string) error {
	var m struct {
		DequeuePullRequest struct {
			MergeQueueEntry *struct {
				Solo githubv4.Boolean
			}
		} `graphql:"dequeuePullRequest(input: $input)"`
	}
	if err := c.v4.Mutate(ctx, &m, githubv4.DequeuePullRequestInput{
		ID:               githubv4.ID(nodeID),
		ClientMutationID: githubv4.NewString("olc"),
	}, nil); err != nil {
		return errors.Wrap(err, "dequeuePullRequest mutation")
	}
	return nil
}

// DisableAutoMerge disables auto-merge on a pull request.
func (c *GraphQLClient) DisableAutoMerge(ctx context.Context, nodeID string) error {
	var m struct {
		DisablePullRequestAutoMerge struct {
			ClientMutationID githubv4.String
		} `graphql:"disablePullRequestAutoMerge(input: $input)"`
	}
	if err := c.v4.Mutate(ctx, &m, githubv4.DisablePullRequestAutoMergeInput{
		PullRequestID:    githubv4.ID(nodeID),
		ClientMutationID: githubv4.NewString("olc"),
	}, nil); err != nil {
		return errors.Wrap(err, "disablePullRequestAutoMerge mutation")
	}
	return nil
}

// HasLabel reports whether the PR has the named label.
func (p AuditPR) HasLabel(name string) bool {
	return slices.Contains(p.Labels, name)
}

// SearchAuditPRs searches GitHub for merged PRs matching the given query and
// returns up to limit results. It uses the GraphQL search API.
func (c *GraphQLClient) SearchAuditPRs(
	ctx context.Context,
	query string,
	limit int,
) ([]AuditPR, error) {
	var q struct {
		Search struct {
			Nodes []struct {
				PullRequest struct {
					Number      githubv4.Int
					Title       githubv4.String
					URL         githubv4.String
					Body        githubv4.String
					HeadRefName githubv4.String
					BaseRefName githubv4.String
					Author      struct {
						Login githubv4.String
					}
					Labels struct {
						Nodes []struct {
							Name githubv4.String
						}
					} `graphql:"labels(first: 20)"`
					Repository struct {
						Name  githubv4.String
						Owner struct {
							Login githubv4.String
						}
					}
				} `graphql:"... on PullRequest"`
			}
		} `graphql:"search(query: $searchQuery, type: ISSUE, first: $first)"`
	}

	vars := map[string]any{
		"searchQuery": githubv4.String(query),
		"first":       githubv4.Int(limit),
	}

	if err := c.v4.Query(ctx, &q, vars); err != nil {
		return nil, errors.Wrap(err, "GraphQL search")
	}

	var results []AuditPR
	for _, node := range q.Search.Nodes {
		pr := node.PullRequest
		if pr.Number == 0 {
			continue // not a PR node
		}
		var labels []string
		for _, l := range pr.Labels.Nodes {
			labels = append(labels, string(l.Name))
		}
		results = append(results, AuditPR{
			Number:      int(pr.Number),
			Title:       string(pr.Title),
			URL:         string(pr.URL),
			Body:        string(pr.Body),
			Author:      string(pr.Author.Login),
			HeadRefName: string(pr.HeadRefName),
			BaseRefName: string(pr.BaseRefName),
			Labels:      labels,
			Owner:       string(pr.Repository.Owner.Login),
			Repo:        string(pr.Repository.Name),
		})
	}
	return results, nil
}

// EnableAutoMerge enables squash auto-merge on a pull request.
func (c *GraphQLClient) EnableAutoMerge(ctx context.Context, nodeID string) error {
	var m struct {
		EnablePullRequestAutoMerge struct {
			ClientMutationID githubv4.String
		} `graphql:"enablePullRequestAutoMerge(input: $input)"`
	}
	method := githubv4.PullRequestMergeMethodSquash
	if err := c.v4.Mutate(ctx, &m, githubv4.EnablePullRequestAutoMergeInput{
		PullRequestID:    githubv4.ID(nodeID),
		ClientMutationID: githubv4.NewString("olc"),
		MergeMethod:      &method,
	}, nil); err != nil {
		return errors.Wrap(err, "enablePullRequestAutoMerge mutation")
	}
	return nil
}
