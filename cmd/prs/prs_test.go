package prs

import (
	"testing"

	ghpkg "github.com/StevenACoffman/olc/pkg/github"
)

// pr is a convenience constructor for building a *ghpkg.PRDetail in tests.
func pr(
	title, creator string,
	draft bool,
	requestedReviewers []string,
	reviews []ghpkg.PRReview,
) *ghpkg.PRDetail {
	return &ghpkg.PRDetail{
		Title:              title,
		HTMLURL:            "https://github.com/example/repo/pull/1",
		Branch:             "feature/test",
		Creator:            creator,
		Draft:              draft,
		RequestedReviewers: requestedReviewers,
		Reviews:            reviews,
	}
}

func assertLen(t *testing.T, label string, got, want int) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %d PRs, want %d", label, got, want)
	}
}

// ── computeReviewState ────────────────────────────────────────────────────────

func TestComputeReviewState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		pr   *ghpkg.PRDetail
		want reviewStateKind
	}{
		{
			name: "no requested reviewers and no reviews returns rsNoReviewersRequested",
			pr: pr("No reviewers", "alice", false,
				nil,
				nil,
			),
			want: rsNoReviewersRequested,
		},
		{
			name: "non-creator still in requested reviewers returns rsWaitingForReviewers",
			pr: pr("Waiting", "alice", false,
				[]string{"bob"},
				nil,
			),
			want: rsWaitingForReviewers,
		},
		{
			name: "reviewer submitted CHANGES_REQUESTED returns rsChangesRequested",
			pr: pr("Changes requested", "alice", false,
				nil, // bob has submitted a review, so no longer in requestedReviewers
				[]ghpkg.PRReview{{Reviewer: "bob", State: "CHANGES_REQUESTED"}},
			),
			want: rsChangesRequested,
		},
		{
			name: "reviewer submitted APPROVED returns rsApproved",
			pr: pr("Approved", "alice", false,
				nil,
				[]ghpkg.PRReview{{Reviewer: "bob", State: "APPROVED"}},
			),
			want: rsApproved,
		},
		{
			name: "reviewer submitted COMMENTED returns rsCommented",
			pr: pr("Commented", "alice", false,
				nil,
				[]ghpkg.PRReview{{Reviewer: "bob", State: "COMMENTED"}},
			),
			want: rsCommented,
		},
		{
			name: "CHANGES_REQUESTED takes priority over APPROVED",
			pr: pr("Mixed reviews", "alice", false,
				nil,
				[]ghpkg.PRReview{
					{Reviewer: "bob", State: "APPROVED"},
					{Reviewer: "carol", State: "CHANGES_REQUESTED"},
				},
			),
			want: rsChangesRequested,
		},
		{
			name: "self-review by creator is excluded from inInbox",
			pr: pr("Self-reviewed", "alice", false,
				nil,
				[]ghpkg.PRReview{{Reviewer: "alice", State: "APPROVED"}},
			),
			// alice's own review is excluded; no other reviewers → rsNoReviewersRequested
			want: rsNoReviewersRequested,
		},
		{
			name: "reviewer still in requestedReviewers is excluded from inInbox",
			pr: pr("Still pending", "alice", false,
				[]string{"bob"},
				[]ghpkg.PRReview{{Reviewer: "bob", State: "COMMENTED"}},
			),
			// bob is still in requestedReviewers so comment is ignored; bob is pending →
			// rsWaitingForReviewers
			want: rsWaitingForReviewers,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := computeReviewState(tc.pr)
			if got != tc.want {
				t.Errorf("computeReviewState() = %v, want %v", got, tc.want)
			}
		})
	}
}

// ── buildReport ───────────────────────────────────────────────────────────────

func TestBuildReport(t *testing.T) {
	t.Parallel()

	const myLogin = "me"

	tests := []struct {
		name                string
		prs                 []*ghpkg.PRDetail
		wantNeedsMyReview   int
		wantAuthoredByMe    int
		wantWaitingOnAuthor int
		wantTagsGroupsImIn  int
		wantDrafts          int
	}{
		{
			name: "PR authored by myLogin goes into authoredByMe",
			prs: []*ghpkg.PRDetail{
				pr("My PR", myLogin, false, nil, nil),
			},
			wantAuthoredByMe: 1,
		},
		{
			name: "draft PR not authored by me goes into drafts",
			prs: []*ghpkg.PRDetail{
				pr("Draft PR", "alice", true, nil, nil),
			},
			wantDrafts: 1,
		},
		{
			name: "non-draft PR where myLogin is in RequestedReviewers goes into needsMyReview",
			prs: []*ghpkg.PRDetail{
				pr("Review me", "alice", false, []string{myLogin}, nil),
			},
			wantNeedsMyReview: 1,
		},
		{
			name: "non-draft PR where I have submitted a review goes into waitingOnAuthor",
			prs: []*ghpkg.PRDetail{
				pr("Reviewed by me", "alice", false,
					nil,
					[]ghpkg.PRReview{{Reviewer: myLogin, State: "APPROVED"}},
				),
			},
			wantWaitingOnAuthor: 1,
		},
		{
			name: "non-draft PR not authored by me, not in my reviewers, no review from me goes into tagsGroupsImIn",
			prs: []*ghpkg.PRDetail{
				pr("Tagged via team", "alice", false, nil, nil),
			},
			wantTagsGroupsImIn: 1,
		},
		{
			name: "multiple PRs land in correct buckets simultaneously",
			prs: []*ghpkg.PRDetail{
				pr("My own PR", myLogin, false, nil, nil),
				pr("Draft by alice", "alice", true, nil, nil),
				pr("Needs my review", "alice", false, []string{myLogin}, nil),
				pr("I already reviewed", "alice", false,
					nil,
					[]ghpkg.PRReview{{Reviewer: myLogin, State: "COMMENTED"}},
				),
				pr("Team tag PR", "alice", false, nil, nil),
			},
			wantNeedsMyReview:   1,
			wantAuthoredByMe:    1,
			wantWaitingOnAuthor: 1,
			wantTagsGroupsImIn:  1,
			wantDrafts:          1,
		},
		{
			name: "authored PR is not affected by draft flag (authored takes priority)",
			prs: []*ghpkg.PRDetail{
				pr("My draft PR", myLogin, true, nil, nil),
			},
			wantAuthoredByMe: 1,
		},
		{
			name: "multiple PRs all authored by me all land in authoredByMe",
			prs: []*ghpkg.PRDetail{
				pr("My PR 1", myLogin, false, nil, nil),
				pr("My PR 2", myLogin, false, nil, nil),
			},
			wantAuthoredByMe: 2,
		},
		{
			name: "empty PR list produces empty report",
			prs:  nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rpt := buildReport(myLogin, tc.prs)
			assertLen(t, "needsMyReview", len(rpt.needsMyReview), tc.wantNeedsMyReview)
			assertLen(t, "authoredByMe", len(rpt.authoredByMe), tc.wantAuthoredByMe)
			assertLen(t, "waitingOnAuthor", len(rpt.waitingOnAuthor), tc.wantWaitingOnAuthor)
			assertLen(t, "tagsGroupsImIn", len(rpt.tagsGroupsImIn), tc.wantTagsGroupsImIn)
			assertLen(t, "drafts", len(rpt.drafts), tc.wantDrafts)
		})
	}
}
