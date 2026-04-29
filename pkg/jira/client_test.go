package jira

import "testing"

func TestParseFromBranchName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		branch string
		prefix string
		want   string
	}{
		{"feature-prefix", "feature/PROJ-1234-fix-bug", "feature/", "PROJ-1234"},
		{"no-prefix", "PROJ-1234-fix-bug", "", "PROJ-1234"},
		{"no-match", "fix-some-bug", "", ""},
		{"just-prefix", "feature/", "feature/", ""},
		{"short-project", "AB-99-thing", "", "AB-99"},
		{"long-project", "MYPROJECT-1-thing", "", "MYPROJECT-1"},
		{"lowercase-no-match", "proj-123-thing", "", ""},
		{"wrong-prefix-stripped", "other/PROJ-1234", "feature/", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := ParseFromBranchName(tt.branch, tt.prefix)
			if got != tt.want {
				t.Errorf("ParseFromBranchName(%q, %q) = %q, want %q",
					tt.branch, tt.prefix, got, tt.want)
			}
		})
	}
}

func TestNormalizeKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		input          string
		defaultProject string
		want           string
		wantErr        bool
	}{
		{"full-key", "PROJ-1234", "", "PROJ-1234", false},
		// NormalizeKey requires the project prefix to be uppercase already;
		// lowercase keys like "proj-1234" are rejected as unparseable.
		{"lowercase-key-rejected", "proj-1234", "", "", true},
		{"browse-url", "https://example.atlassian.net/browse/PROJ-1234", "", "PROJ-1234", false},
		{
			"browse-url-with-query",
			"https://example.atlassian.net/browse/PROJ-1234?foo=bar",
			"",
			"PROJ-1234",
			false,
		},
		{"bare-number-with-project", "42", "PROJ", "PROJ-42", false},
		{"bare-number-no-project", "42", "", "", true},
		{"empty", "", "", "", true},
		{"unparseable", "not-a-key", "", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := NormalizeKey(tt.input, tt.defaultProject)
			if (err != nil) != tt.wantErr {
				t.Errorf("NormalizeKey(%q, %q) error = %v, wantErr %v",
					tt.input, tt.defaultProject, err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Errorf("NormalizeKey(%q, %q) = %q, want %q",
					tt.input, tt.defaultProject, got, tt.want)
			}
		})
	}
}

func TestParsePriority(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{"P0-upper", "P0", "P0", false},
		{"P0-lower", "p0", "P0", false},
		{"P0-digit", "0", "P0", false},
		{"P1-upper", "P1", "P1", false},
		{"P1-digit", "1", "P1", false},
		{"P2", "P2", "P2", false},
		{"P3", "P3", "P3", false},
		{"P4-upper", "P4", "P4", false},
		{"P4-digit", "4", "P4", false},
		{"none-lower", "none", "Not Set", false},
		{"none-title", "None", "Not Set", false},
		{"not-set", "not set", "Not Set", false},
		{"null", "null", "Not Set", false},
		{"unset", "unset", "Not Set", false},
		{"invalid-5", "5", "", true},
		{"invalid-P5", "P5", "", true},
		{"invalid-word", "critical", "", true},
		{"empty", "", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParsePriority(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParsePriority(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Errorf("ParsePriority(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestJiraToMD(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "empty string",
			input: "",
			want:  "",
		},
		{
			name:  "plain text unchanged",
			input: "Hello, world!",
			want:  "Hello, world!",
		},
		{
			// Bold: *(\S.*)* → **$1**
			name:  "bold markup",
			input: "*bold text*",
			want:  "**bold text**",
		},
		{
			// Italic: _(\S.*)_ → *$1*
			name:  "italic markup",
			input: "_italic text_",
			want:  "*italic text*",
		},
		{
			// Monospace: {{code}} → `code`
			name:  "monospace markup",
			input: "{{monospace}}",
			want:  "`monospace`",
		},
		{
			// Ordered list: # item → 1. item (leading whitespace stripped)
			name:  "single ordered list item",
			input: "# first item",
			want:  "1. first item",
		},
		{
			// Nested ordered list: ## item → "  1. item"
			name:  "nested ordered list item",
			input: "## nested item",
			want:  "  1. nested item",
		},
		{
			// Unordered list: * item → * item
			name:  "single bullet list item",
			input: "* bullet item",
			want:  "* bullet item",
		},
		{
			// Nested unordered: ** item → "  * item"
			name:  "nested bullet list item",
			input: "** nested bullet",
			want:  "  * nested bullet",
		},
		{
			// Header h1: h1.Title → #Title (content includes any leading space)
			name:  "h1 header",
			input: "h1. Section Title",
			want:  "# Section Title",
		},
		{
			// Header h2
			name:  "h2 header",
			input: "h2. Sub Section",
			want:  "## Sub Section",
		},
		{
			// Header h3
			name:  "h3 header",
			input: "h3. Deep Section",
			want:  "### Deep Section",
		},
		{
			// Code block open with language: {code:java} → ```java
			name:  "code block open with language",
			input: "{code:java}",
			want:  "```java",
		},
		{
			// Code block open without language: {code} → ```
			// Note: the open-block regex requires a colon or attributes;
			// the bare {code} end-block regex handles the closing tag.
			// The open regex: {code(:lang)?(attrs)*} — without attrs, bare {code}
			// matches the end-block rule ({code} → ```) not the open rule.
			name:  "code block close",
			input: "{code}",
			want:  "```",
		},
		{
			// Noformat block
			name:  "noformat block",
			input: "{noformat}",
			want:  "```",
		},
		{
			// Un-named link: [url] → <url>
			name:  "unnamed link",
			input: "[http://example.com]",
			want:  "<http://example.com>",
		},
		{
			// Named link: [text|url] → [text](url)
			name:  "named link",
			input: "[Click here|http://example.com]",
			want:  "[Click here](http://example.com)",
		},
		{
			// Blockquote: bq. text → > text
			name:  "blockquote",
			input: "bq. some quoted text",
			want:  "> some quoted text",
		},
		{
			// Strikethrough: (whitespace)-word-(whitespace) → ~~word~~
			name:  "strikethrough",
			input: " -struck- ",
			want:  " ~~struck~~ ",
		},
		{
			// Multi-line: ordered list followed by text
			name:  "multiline ordered list",
			input: "# one\n# two\n# three",
			want:  "1. one\n1. two\n1. three",
		},
		{
			// Multi-line: unordered list
			name:  "multiline unordered list",
			input: "* alpha\n* beta\n* gamma",
			want:  "* alpha\n* beta\n* gamma",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := JiraToMD(tt.input)
			if got != tt.want {
				t.Errorf("JiraToMD(%q)\n got  %q\n want %q", tt.input, got, tt.want)
			}
		})
	}
}
