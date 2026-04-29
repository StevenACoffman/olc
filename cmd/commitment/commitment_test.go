package commitment

import (
	"strings"
	"testing"
)

func TestBuildMessage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		input  *commitResult
		checks []func(t *testing.T, got string)
	}{
		{
			name: "emoji and summary only no issue no body",
			input: &commitResult{
				Emoji:   "✨",
				Summary: "add sparkle feature",
			},
			checks: []func(t *testing.T, got string){
				func(t *testing.T, got string) {
					t.Helper()
					if !strings.HasPrefix(got, "✨ add sparkle feature") {
						t.Errorf("expected prefix %q, got %q", "✨ add sparkle feature", got)
					}
				},
				func(t *testing.T, got string) {
					t.Helper()
					if !strings.Contains(got, `Issue: "none"`) {
						t.Errorf("expected Issue: \"none\" when no issue provided, got %q", got)
					}
				},
				func(t *testing.T, got string) {
					t.Helper()
					if strings.Contains(got, "Test plan:") {
						t.Errorf("expected no test plan section, got %q", got)
					}
				},
			},
		},
		{
			name: "no emoji summary only",
			input: &commitResult{
				Summary: "fix the bug",
			},
			checks: []func(t *testing.T, got string){
				func(t *testing.T, got string) {
					t.Helper()
					if !strings.HasPrefix(got, "fix the bug") {
						t.Errorf("expected message to start with summary, got %q", got)
					}
				},
			},
		},
		{
			name: "with issue",
			input: &commitResult{
				Emoji:   "🐛",
				Summary: "fix crash on startup",
				Issue:   "PROJ-1234",
			},
			checks: []func(t *testing.T, got string){
				func(t *testing.T, got string) {
					t.Helper()
					if !strings.Contains(got, "Issue: PROJ-1234") {
						t.Errorf("expected Issue: PROJ-1234, got %q", got)
					}
				},
				func(t *testing.T, got string) {
					t.Helper()
					if strings.Contains(got, `"none"`) {
						t.Errorf("expected no 'none' placeholder when issue is set, got %q", got)
					}
				},
			},
		},
		{
			name: "with body",
			input: &commitResult{
				Emoji:   "♻️",
				Summary: "refactor auth module",
				Body:    "Extracted auth logic into its own package.",
			},
			checks: []func(t *testing.T, got string){
				func(t *testing.T, got string) {
					t.Helper()
					if !strings.Contains(got, "\n\nExtracted auth logic into its own package.") {
						t.Errorf("expected body after double newline, got %q", got)
					}
				},
			},
		},
		{
			name: "with test plan",
			input: &commitResult{
				Emoji:    "✅",
				Summary:  "add integration tests",
				TestPlan: "Run go test ./...",
			},
			checks: []func(t *testing.T, got string){
				func(t *testing.T, got string) {
					t.Helper()
					if !strings.Contains(got, "Test plan:\n\nRun go test ./...") {
						t.Errorf("expected test plan section, got %q", got)
					}
				},
			},
		},
		{
			name: "with body and test plan",
			input: &commitResult{
				Emoji:    "🚀",
				Summary:  "deploy to prod",
				Body:     "Bumps the deploy pipeline.",
				TestPlan: "Smoke test after deploy.",
			},
			checks: []func(t *testing.T, got string){
				func(t *testing.T, got string) {
					t.Helper()
					if !strings.Contains(got, "Bumps the deploy pipeline.") {
						t.Errorf("expected body in message, got %q", got)
					}
				},
				func(t *testing.T, got string) {
					t.Helper()
					if !strings.Contains(got, "Test plan:\n\nSmoke test after deploy.") {
						t.Errorf("expected test plan in message, got %q", got)
					}
				},
			},
		},
		{
			name: "message ends with newline",
			input: &commitResult{
				Summary: "any change",
			},
			checks: []func(t *testing.T, got string){
				func(t *testing.T, got string) {
					t.Helper()
					if !strings.HasSuffix(got, "\n") {
						t.Errorf("expected message to end with newline, got %q", got)
					}
				},
			},
		},
		{
			name: "different gitmoji bug type",
			input: &commitResult{
				Emoji:   "🐛",
				Summary: "fix nil dereference",
				Issue:   "BUG-99",
			},
			checks: []func(t *testing.T, got string){
				func(t *testing.T, got string) {
					t.Helper()
					if !strings.HasPrefix(got, "🐛 fix nil dereference") {
						t.Errorf("expected bug emoji prefix, got %q", got)
					}
				},
			},
		},
		{
			name: "full message structure order",
			input: &commitResult{
				Emoji:    "✨",
				Summary:  "new feature",
				Body:     "Details here.",
				Issue:    "FEAT-42",
				TestPlan: "Manual test.",
			},
			checks: []func(t *testing.T, got string){
				func(t *testing.T, got string) {
					t.Helper()
					summaryPos := strings.Index(got, "new feature")
					bodyPos := strings.Index(got, "Details here.")
					issuePos := strings.Index(got, "Issue:")
					testPos := strings.Index(got, "Test plan:")
					if summaryPos >= bodyPos || bodyPos >= issuePos || issuePos >= testPos {
						t.Errorf(
							"expected order: summary < body < issue < test plan, got %q",
							got,
						)
					}
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := buildMessage(tt.input)
			for _, check := range tt.checks {
				check(t, got)
			}
		})
	}
}
