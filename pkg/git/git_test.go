package git

import "testing"

func TestValidateBranchName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		// Valid names
		{"simple", "main", false},
		{"feature-slash", "feature/my-branch", false},
		{"with-numbers", "PROJ-1234-fix-bug", false},
		{"nested-slashes", "feature/PROJ-123/some-work", false},

		// Empty
		{"empty", "", true},

		// Illegal characters
		{"space", "my branch", true},
		{"tilde", "my~branch", true},
		{"caret", "my^branch", true},
		{"colon", "my:branch", true},
		{"question", "my?branch", true},
		{"star", "my*branch", true},
		{"open-bracket", "my[branch", true},
		{"backslash", `my\branch`, true},
		{"double-dot", "my..branch", true},

		// Leading/trailing slash
		{"leading-slash", "/my-branch", true},
		{"trailing-slash", "my-branch/", true},

		// Forbidden suffixes
		{"dot-lock", "my-branch.lock", true},
		{"trailing-dot", "my-branch.", true},

		// Reserved name
		{"at-sign", "@", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateBranchName(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateBranchName(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
		})
	}
}

func TestBranchNameFromIssue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		prefix  string
		key     string
		summary string
		want    string
	}{
		{
			name:    "basic",
			prefix:  "feature/",
			key:     "PROJ-1234",
			summary: "Fix the login bug",
			want:    "feature/PROJ-1234-fix-the-login-bug",
		},
		{
			name:    "empty-summary",
			prefix:  "feature/",
			key:     "PROJ-1",
			summary: "",
			want:    "feature/PROJ-1",
		},
		{
			name:    "special-chars-stripped",
			prefix:  "feature/",
			key:     "PROJ-99",
			summary: "Fix: handle (parens) & symbols!",
			want:    "feature/PROJ-99-fix-handle-parens-symbols",
		},
		{
			// The slug (summary portion) is capped at 40 chars then trailing
			// dashes are stripped, so the 40th char here is a dash and the
			// result is the 39-char slug "this-is-a-very-long-summary-that-should".
			name:    "truncates-slug-at-40-chars",
			prefix:  "",
			key:     "PROJ-1",
			summary: "This is a very long summary that should be truncated at forty characters long",
			want:    "PROJ-1-this-is-a-very-long-summary-that-should",
		},
		{
			name:    "no-prefix",
			prefix:  "",
			key:     "ABC-1",
			summary: "do something",
			want:    "ABC-1-do-something",
		},
		{
			name:    "collapses-double-dashes",
			prefix:  "feature/",
			key:     "PROJ-5",
			summary: "fix  double  spaces",
			want:    "feature/PROJ-5-fix-double-spaces",
		},
		{
			name:    "uppercase-lowercased",
			prefix:  "feature/",
			key:     "PROJ-7",
			summary: "FIX THE BUG",
			want:    "feature/PROJ-7-fix-the-bug",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := BranchNameFromIssue(tt.prefix, tt.key, tt.summary)
			if got != tt.want {
				t.Errorf("BranchNameFromIssue(%q, %q, %q) = %q, want %q",
					tt.prefix, tt.key, tt.summary, got, tt.want)
			}
		})
	}
}
