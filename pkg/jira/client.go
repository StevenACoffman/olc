// Package jira provides a lightweight JIRA Cloud client and helper functions.
// Credentials are read from environment variables (ATLASSIAN_HOST, ATLASSIAN_API_USER,
// ATLASSIAN_API_TOKEN) or from ~/.config/jira.
package jira

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	jira "github.com/andygrunwald/go-jira"
	"github.com/cockroachdb/errors"

	"github.com/StevenACoffman/olc/pkg/tui"
)

// Environment variable names for JIRA credentials, matching the TypeScript tool.
const (
	EnvAtlassianHost  = "ATLASSIAN_HOST"
	EnvAtlassianUser  = "ATLASSIAN_API_USER"
	EnvAtlassianToken = "ATLASSIAN_API_TOKEN"
)

// InProgressStatusID is the JIRA status ID for "In Progress".
const InProgressStatusID = "10105"

// Statuses used during the PR workflow.
const (
	StatusInProgress = "In Progress"
	StatusInReview   = "In Review"
	StatusNeedsQE    = "Ready for QE"
	StatusQEAccepted = "QE Accepted"
	StatusDone       = "Done"
	StatusLanded     = "Landed"
	StatusToDo       = "To Do"
	StatusQERejected = "QE Rejected"
)

// Package-level compiled regular expressions (compiled once at startup).
var (
	reBranchKey     = regexp.MustCompile(`^([A-Z]{2,})-(\d+)`)
	reUnorderedList = regexp.MustCompile(`(?m)^[ \t]*(\*+)\s+`)
	reOrderedList   = regexp.MustCompile(`(?m)^[ \t]*(#+)\s+`)
	reHeaders       = regexp.MustCompile(`(?m)^h([0-6])\.(.*)$`)
	reBold          = regexp.MustCompile(`\*(\S.*)\*`)
	reItalic        = regexp.MustCompile(`\_(\S.*)\_`)
	reMonospaced    = regexp.MustCompile(`\{\{([^}]+)\}\}`)
	reCitations     = regexp.MustCompile(`\?\?((?:.[^?]|[^?].)+)\?\?`)
	reInserts       = regexp.MustCompile(`\+([^+]*)\+`)
	reSuperscript   = regexp.MustCompile(`\^([^^]*)\^`)
	reSubscript     = regexp.MustCompile(`~([^~]*)~`)
	reStrikethrough = regexp.MustCompile(`(\s+)-(\S+.*?\S)-(\s+)`)
	reCodeBlock     = regexp.MustCompile(
		`\{code(:([a-z]+))?([:|]?(title|borderStyle|borderColor|borderWidth|bgColor|titleBGColor)=.+?)*\}`,
	)
	reCodeBlockEnd   = regexp.MustCompile(`\{code\}`)
	reNoformat       = regexp.MustCompile(`\{noformat\}`)
	reUnnamedLinks   = regexp.MustCompile(`(?U)\[([^|]+)\]`)
	reImages         = regexp.MustCompile(`!(.+)!`)
	reNamedLinks     = regexp.MustCompile(`\[(.+?)\|(.+)\]`)
	reBlockquote     = regexp.MustCompile(`(?m)^bq\.\s+`)
	reColor          = regexp.MustCompile(`(?m)\{color:[^}]+\}(.*)\{color\}`)
	rePanel          = regexp.MustCompile(`(?m)\{panel:title=([^}]*)\}\n?(.*?)\n?\{panel\}`)
	reTableHeader    = regexp.MustCompile(`(?m)^[ \t]*((?:\|\|.*?)+\|\|)[ \t]*$`)
	reTableBarred    = regexp.MustCompile(`\|\|`)
	reTableFiller    = regexp.MustCompile(`\|[^|]+`)
	reTableLeadSpace = regexp.MustCompile(`(?m)^[ \t]*\|`)
	reMentions       = regexp.MustCompile(`(?m)(\[~accountid:)([a-zA-Z0-9-:]+)(\])`)
)

// IssueTypeAliases maps short-form aliases to Jira issue type names.
var IssueTypeAliases = map[string]string{
	"b":        "Bug",
	"bug":      "Bug",
	"t":        "General Task",
	"task":     "General Task",
	"sw":       "Software Task",
	"software": "Software Task",
}

// Config holds JIRA connection settings.
type Config struct {
	Host  string // e.g. "https://yourco.atlassian.net"
	User  string // Atlassian account email
	Token string // Atlassian API token
}

// jiration is a Jira Markup to GitHub Markdown translation rule.
type jiration struct {
	re   *regexp.Regexp
	repl any
}

// jiraResolver resolves JIRA account mentions to display names.
type jiraResolver struct {
	client *jira.Client
}

// SearchResult holds the fields from a JQL search result needed for display.
type SearchResult struct {
	Key      string
	Summary  string
	Status   string
	Assignee string
	URL      string
}

// LoadConfig reads JIRA credentials from ~/.config/jira and env vars.
// Env vars take precedence over the file.
func LoadConfig() (*Config, error) {
	cfg := &Config{}

	// Read from ~/.config/jira (key=value per line)
	if home, err := os.UserHomeDir(); err == nil {
		if data, err := os.ReadFile(filepath.Join(home, ".config", "jira")); err == nil {
			scanner := bufio.NewScanner(bytes.NewReader(data))
			for scanner.Scan() {
				line := strings.TrimSpace(scanner.Text())
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				parts := strings.SplitN(line, "=", 2)
				if len(parts) != 2 {
					continue
				}
				k, v := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
				switch k {
				case "endpoint", "url", "host":
					cfg.Host = v
				case "user", "login":
					cfg.User = v
				case "password", "token":
					cfg.Token = v
				}
			}
		}
	}

	// Env vars override
	if v := os.Getenv(EnvAtlassianHost); v != "" {
		cfg.Host = v
	}
	if v := os.Getenv(EnvAtlassianUser); v != "" {
		cfg.User = v
	}
	if v := os.Getenv(EnvAtlassianToken); v != "" {
		cfg.Token = v
	}

	if cfg.Host == "" {
		return nil, errors.New(
			"JIRA host not configured; set " + EnvAtlassianHost + " or add host=... to ~/.config/jira",
		)
	}
	if cfg.User == "" || cfg.Token == "" {
		return nil, errors.New(
			"JIRA credentials not configured; set " + EnvAtlassianUser + " + " + EnvAtlassianToken,
		)
	}
	return cfg, nil
}

// NewClient creates an authenticated JIRA client.
func NewClient(cfg *Config) (*jira.Client, error) {
	tp := jira.BasicAuthTransport{
		Username: cfg.User,
		Password: cfg.Token, // Atlassian API token goes in the Password field for v1
	}
	return jira.NewClient(tp.Client(), cfg.Host)
}

// NormalizeKey normalises a raw JIRA identifier to PROJECT-NNNN.
// Accepts a full key ("PROJ-1234"), a bare number ("1234", requires defaultProject),
// or a URL ("https://....atlassian.net/browse/PROJ-1234").
func NormalizeKey(input, defaultProject string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", errors.New("JIRA issue key is empty")
	}

	// URL: extract key from /browse/PROJ-1234
	if strings.Contains(input, "/browse/") {
		parts := strings.Split(input, "/browse/")
		key := strings.SplitN(parts[len(parts)-1], "?", 2)[0]
		return strings.ToUpper(strings.TrimSpace(key)), nil
	}

	// Already in PROJECT-NNNN form
	if strings.Contains(input, "-") {
		parts := strings.SplitN(input, "-", 2)
		if parts[0] == strings.ToUpper(parts[0]) {
			return strings.ToUpper(input), nil
		}
	}

	// Bare number
	var n int
	if _, err := fmt.Sscanf(input, "%d", &n); err == nil {
		if defaultProject == "" {
			return "", errors.Errorf(
				"bare number %q given but no default JIRA project set; "+
					"run: git config --global ka.olc.preferredJiraProjectKey PROJ",
				input,
			)
		}
		return fmt.Sprintf("%s-%d", strings.ToUpper(defaultProject), n), nil
	}

	return "", errors.Errorf("cannot parse JIRA issue from %q", input)
}

// ParseFromBranchName extracts a JIRA key from a branch name such as
// "feature/PROJ-1234-fix-the-bug". Returns "" if none found.
func ParseFromBranchName(branch, prefix string) string {
	s := strings.TrimPrefix(branch, prefix)
	m := reBranchKey.FindStringSubmatch(s)
	if len(m) < 3 {
		return ""
	}
	return m[1] + "-" + m[2]
}

// DisplayIssue prints a formatted summary of a JIRA issue to w.
func DisplayIssue(ctx context.Context, w io.Writer, client *jira.Client, key string) error {
	issue, _, err := client.Issue.GetWithContext(ctx, key, nil)
	if err != nil {
		return errors.Wrapf(err, "fetching %s", key)
	}

	fmt.Fprintf(w, "\n")
	fmt.Fprintf(w, "  %s: %s\n", tui.Bold(issue.Key), issue.Fields.Summary)
	fmt.Fprintf(w, "  Status:   %s\n", issue.Fields.Status.Name)
	fmt.Fprintf(w, "  Type:     %s\n", issue.Fields.Type.Name)
	if issue.Fields.Assignee != nil {
		fmt.Fprintf(w, "  Assignee: %s\n", issue.Fields.Assignee.DisplayName)
	}
	if issue.Fields.Priority != nil {
		fmt.Fprintf(w, "  Priority: %s\n", issue.Fields.Priority.Name)
	}
	if issue.Fields.Description != "" {
		desc := JiraMarkupToGithubMarkdown(ctx, client, issue.Fields.Description)
		if len(desc) > 600 {
			desc = desc[:600] + "…"
		}
		indented := "    " + strings.ReplaceAll(desc, "\n", "\n    ")
		fmt.Fprintf(w, "  Description:\n%s\n", indented)
	}
	// Build browse URL from host
	baseURL := client.GetBaseURL()
	fmt.Fprintf(w,
		"  URL: %s/browse/%s\n\n",
		strings.TrimSuffix(baseURL.String(), "/rest/api/2/"),
		issue.Key,
	)
	return nil
}

// JiraToMD converts Jira wiki markup to GitHub-flavoured Markdown.
// Uses regular expressions to make a reasonable translation; not a complete
// PEG so complex nested formatting (lists inside lists) may break down.
//
//nolint:funlen // JiraToMD is a data table of regex transformations; splitting would not improve clarity
func JiraToMD(str string) string {
	jirations := []jiration{
		{ // UnOrdered Lists
			re: reUnorderedList,
			repl: func(groups []string) string {
				_, stars := groups[0], groups[1]
				return strings.Repeat("  ", len(stars)-1) + "* "
			},
		},
		{ // Ordered Lists
			re: reOrderedList,
			repl: func(groups []string) string {
				_, nums := groups[0], groups[1]
				return strings.Repeat("  ", len(nums)-1) + "1. "
			},
		},
		{ // Headers 1-6
			re: reHeaders,
			repl: func(groups []string) string {
				_, level, content := groups[0], groups[1], groups[2]
				i, _ := strconv.Atoi(level)
				return strings.Repeat("#", i) + content
			},
		},
		{ // Bold
			re:   reBold,
			repl: "**$1**",
		},
		{ // Italic
			re:   reItalic,
			repl: "*$1*",
		},
		{ // Monospaced text
			re:   reMonospaced,
			repl: "`$1`",
		},
		{ // Citations (buggy)
			re:   reCitations,
			repl: "<cite>$1</cite>",
		},
		{ // Inserts
			re:   reInserts,
			repl: "<ins>$1</ins>",
		},
		{ // Superscript
			re:   reSuperscript,
			repl: "<sup>$1</sup>",
		},
		{ // Subscript
			re:   reSubscript,
			repl: "<sub>$1</sub>",
		},
		{ // Strikethrough
			re:   reStrikethrough,
			repl: "$1~~$2~~$3",
		},
		{ // Code Block
			re:   reCodeBlock,
			repl: "```$2",
		},
		{ // Code Block End
			re:   reCodeBlockEnd,
			repl: "```",
		},
		{ // Pre-formatted text
			re:   reNoformat,
			repl: "```",
		},
		{ // Un-named Links
			re:   reUnnamedLinks,
			repl: "<$1>",
		},
		{ // Images
			re:   reImages,
			repl: "![]($1)",
		},
		{ // Named Links
			re:   reNamedLinks,
			repl: "[$1]($2)",
		},
		{ // Single Paragraph Blockquote
			re:   reBlockquote,
			repl: "> ",
		},
		{ // Remove color: unsupported in md
			re:   reColor,
			repl: "$1",
		},
		{ // panel into table
			re:   rePanel,
			repl: "\n| $1 |\n| --- |\n| $2 |",
		},
		{ // table header
			re: reTableHeader,
			repl: func(groups []string) string {
				_, headers := groups[0], groups[1]
				singleBarred := reTableBarred.ReplaceAllString(headers, "|")
				return "\n" + singleBarred + "\n" + reTableFiller.ReplaceAllString(
					singleBarred,
					"| --- ",
				)
			},
		},
		{ // remove leading-space of table headers and rows
			re:   reTableLeadSpace,
			repl: "|",
		},
	}
	for _, j := range jirations {
		switch v := j.repl.(type) {
		case string:
			str = j.re.ReplaceAllString(str, v)
		case func([]string) string:
			str = replaceAllStringSubmatchFunc(j.re, str, v)
		default:
			// This branch is unreachable: jirations contains only string and
			// func([]string) string values. A non-nil entry of any other type
			// is a programming error introduced during maintenance.
			panic(fmt.Sprintf("jirations: unsupported repl type %T", v))
		}
	}
	return str
}

// replaceAllStringSubmatchFunc invokes a callback for each regex match.
// groups[0] is the full match; groups[1..n] are capture groups.
func replaceAllStringSubmatchFunc(
	re *regexp.Regexp,
	str string,
	repl func([]string) string,
) string {
	var sb strings.Builder
	lastIndex := 0
	for _, v := range re.FindAllStringSubmatchIndex(str, -1) {
		groups := make([]string, len(v)/2)
		for i := range groups {
			if v[2*i] == -1 {
				groups[i] = ""
			} else {
				groups[i] = str[v[2*i]:v[2*i+1]]
			}
		}
		sb.WriteString(str[lastIndex:v[0]])
		sb.WriteString(repl(groups))
		lastIndex = v[1]
	}
	sb.WriteString(str[lastIndex:])
	return sb.String()
}

// resolveMentions replaces [~accountid:xxx] with "Display Name (email)".
func (r *jiraResolver) resolveMentions(ctx context.Context, str string) string {
	return replaceAllStringSubmatchFunc(reMentions, str, func(groups []string) string {
		accountID := groups[2]
		jiraUser, resp, err := r.client.User.GetWithContext(ctx, accountID)
		if err != nil || resp == nil {
			return groups[0]
		}
		if c := resp.StatusCode; c < 200 || c > 299 {
			return groups[0]
		}
		return jiraUser.DisplayName + " (" + jiraUser.EmailAddress + ")"
	})
}

// JiraMarkupToGithubMarkdown resolves account mentions then converts Jira markup to Markdown.
func JiraMarkupToGithubMarkdown(ctx context.Context, client *jira.Client, str string) string {
	r := &jiraResolver{client: client}
	return JiraToMD(r.resolveMentions(ctx, str))
}

// AssignToUser assigns a JIRA issue to the given account ID, skipping if already assigned.
func AssignToUser(ctx context.Context, client *jira.Client, key, accountID string) error {
	issue, _, err := client.Issue.GetWithContext(ctx, key, nil)
	if err != nil {
		return errors.Wrapf(err, "fetching %s", key)
	}
	if issue.Fields.Assignee != nil && issue.Fields.Assignee.AccountID == accountID {
		return nil // already assigned
	}
	_, err = client.Issue.UpdateAssigneeWithContext(ctx, key, &jira.User{AccountID: accountID})
	return err
}

// AssignIssueToSelf assigns a JIRA issue to the currently authenticated user,
// skipping the API call if already assigned.
func AssignIssueToSelf(
	ctx context.Context,
	w io.Writer,
	client *jira.Client,
	issue *jira.Issue,
	issueKey string,
) error {
	self, _, err := client.User.GetSelfWithContext(ctx)
	if err != nil {
		return errors.Wrap(err, "unable to get myself")
	}

	if issue.Fields.Assignee != nil && self.AccountID == issue.Fields.Assignee.AccountID {
		fmt.Fprintln(w, "Already assigned to you")
		return nil
	}
	_, assignErr := client.Issue.UpdateAssigneeWithContext(ctx, issueKey, self)
	if assignErr != nil {
		return errors.Wrapf(assignErr, "unable to assign %s to yourself", issueKey)
	}
	if issue.Fields.Assignee != nil {
		fmt.Fprintf(w, "Re-Assigned %s from %s (%s)\n",
			issueKey,
			issue.Fields.Assignee.DisplayName,
			issue.Fields.Assignee.EmailAddress,
		)
	}
	return nil
}

// MoveIssueToInProgress transitions a JIRA issue to In Progress if it isn't already.
func MoveIssueToInProgress(ctx context.Context,
	w io.Writer,
	client *jira.Client,
	issue *jira.Issue,
	issueKey string,
) error {
	originalStatus := issue.Fields.Status.Name
	if issue.Fields.Status.ID == InProgressStatusID {
		fmt.Fprintln(w, "Already In Progress")
		return nil
	}

	if err := startIssue(ctx, client, issueKey); err != nil {
		return err
	}

	updated, _, err := client.Issue.GetWithContext(ctx, issueKey, nil)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "Issue %s Status changed from: %s to: %s\n",
		issueKey, originalStatus, updated.Fields.Status.Name)
	return nil
}

func startIssue(ctx context.Context, client *jira.Client, issueKey string) error {
	transitions, _, err := client.Issue.GetTransitionsWithContext(ctx, issueKey)
	if err != nil {
		return err
	}

	var transitionID string
	for _, t := range transitions {
		if isInProgressTransition(t) {
			transitionID = t.ID
			break
		}
	}
	if transitionID == "" {
		return errors.Errorf("no In Progress transition found for %s (available: %s)",
			issueKey, listTransitions(transitions))
	}

	_, err = client.Issue.DoTransitionWithContext(ctx, issueKey, transitionID)
	return err
}

func isInProgressTransition(t jira.Transition) bool {
	for _, name := range []string{"In Progress", "Resume Development", "Start Development"} {
		if strings.EqualFold(t.Name, name) {
			return true
		}
	}
	return false
}

// TransitionTo transitions a JIRA issue to the named status (case-insensitive match).
func TransitionTo(ctx context.Context, client *jira.Client, key, statusName string) error {
	transitions, _, err := client.Issue.GetTransitionsWithContext(ctx, key)
	if err != nil {
		return errors.Wrapf(err, "listing transitions for %s", key)
	}
	for _, t := range transitions {
		if strings.EqualFold(t.Name, statusName) || strings.EqualFold(t.To.Name, statusName) {
			_, err = client.Issue.DoTransitionWithContext(ctx, key, t.ID)
			return err
		}
	}
	return errors.Errorf("no transition to %q found for %s (available: %s)",
		statusName, key, listTransitions(transitions))
}

func listTransitions(ts []jira.Transition) string {
	names := make([]string, len(ts))
	for i, t := range ts {
		names[i] = t.To.Name
	}
	return strings.Join(names, ", ")
}

// GetCurrentUser returns the authenticated user's JIRA account.
func GetCurrentUser(ctx context.Context, client *jira.Client) (*jira.User, error) {
	user, _, err := client.User.GetSelfWithContext(ctx)
	if err != nil {
		return nil, err
	}
	return user, nil
}

// BrowseURL returns the Jira issue browse URL for the given host and key.
func BrowseURL(host, key string) string {
	return strings.TrimSuffix(host, "/") + "/browse/" + key
}

// ParsePriority normalises priority strings (P1, 1, p1, none…) to
// the canonical Jira priority names (P0–P4 / "Not Set").
func ParsePriority(s string) (string, error) {
	lower := strings.ToLower(strings.TrimSpace(s))
	switch lower {
	case "p0", "0":
		return "P0", nil
	case "p1", "1":
		return "P1", nil
	case "p2", "2":
		return "P2", nil
	case "p3", "3":
		return "P3", nil
	case "p4", "4":
		return "P4", nil
	case "none", "unset", "not set", "null", "notset":
		return "Not Set", nil
	}
	return "", errors.Errorf("priority must be P0–P4, 0–4, or 'none'; got %q", s)
}

// CreateIssue creates a new Jira issue and returns it.
// issueType is the Jira issue type name (e.g. "Bug", "Software Task").
func CreateIssue(
	ctx context.Context,
	client *jira.Client,
	projectKey, issueType, summary string,
) (*jira.Issue, error) {
	issue := &jira.Issue{
		Fields: &jira.IssueFields{
			Project: jira.Project{Key: projectKey},
			Summary: summary,
			Type:    jira.IssueType{Name: issueType},
		},
	}
	created, _, err := client.Issue.CreateWithContext(ctx, issue)
	if err != nil {
		return nil, errors.Wrapf(err, "create issue in %s", projectKey)
	}
	return created, nil
}

// AddComment adds a plain-text comment to a Jira issue.
func AddComment(ctx context.Context, client *jira.Client, key, text string) error {
	_, _, err := client.Issue.AddCommentWithContext(ctx, key, &jira.Comment{Body: text})
	if err != nil {
		return errors.Wrapf(err, "add comment to %s", key)
	}
	return nil
}

// putFields sends a partial-update PUT for the given Jira issue key.
func putFields(ctx context.Context, client *jira.Client, key string, fields map[string]any) error {
	payload := struct {
		Fields map[string]any `json:"fields"`
	}{Fields: fields}
	req, err := client.NewRequestWithContext(ctx, "PUT", "rest/api/2/issue/"+key, payload)
	if err != nil {
		return err
	}
	_, err = client.Do(req, nil)
	return err
}

// SetPriority updates the priority of a Jira issue.
// priority should be a canonical name such as "P0", "P1", … or "Not Set".
func SetPriority(ctx context.Context, client *jira.Client, key, priority string) error {
	if err := putFields(ctx, client, key, map[string]any{
		"priority": map[string]string{"name": priority},
	}); err != nil {
		return errors.Wrapf(err, "set priority on %s", key)
	}
	return nil
}

// SetStoryPoints updates a numeric custom field (typically story points) on a
// Jira issue. fieldID is the Jira custom field ID (e.g. "customfield_10105").
func SetStoryPoints(
	ctx context.Context,
	client *jira.Client,
	key string,
	points int,
	fieldID string,
) error {
	if err := putFields(ctx, client, key, map[string]any{
		fieldID: float64(points),
	}); err != nil {
		return errors.Wrapf(err, "set story points on %s", key)
	}
	return nil
}

// ActiveSprintsForProject returns active and upcoming sprints across all scrum
// boards for the given project key.
func ActiveSprintsForProject(
	ctx context.Context,
	client *jira.Client,
	projectKey string,
) ([]jira.Sprint, error) {
	// go-jira v1 has no context variant for GetAllBoards.
	boards, _, err := client.Board.GetAllBoards(&jira.BoardListOptions{
		ProjectKeyOrID: projectKey,
		BoardType:      "scrum",
	})
	if err != nil {
		return nil, errors.Wrapf(err, "listing boards for %s", projectKey)
	}
	var sprints []jira.Sprint
	for _, b := range boards.Values {
		sl, _, err := client.Board.GetAllSprintsWithOptionsWithContext(
			ctx,
			b.ID,
			&jira.GetAllSprintsOptions{
				State: "active,future",
			},
		)
		if err != nil {
			slog.Debug("skipping board", "boardID", b.ID, "err", err)
			continue
		}
		sprints = append(sprints, sl.Values...)
	}
	return sprints, nil
}

// FindSprintMatch picks the best sprint from a slice by fuzzy-matching the
// query string against sprint names (case-insensitive, Levenshtein distance).
// Returns nil if sprints is empty.
func FindSprintMatch(sprints []jira.Sprint, query string) *jira.Sprint {
	if len(sprints) == 0 {
		return nil
	}
	lower := strings.ToLower(query)
	// Exact name match.
	for i := range sprints {
		if strings.EqualFold(sprints[i].Name, lower) {
			return &sprints[i]
		}
	}
	// All query terms present in name.
	terms := strings.Fields(lower)
	var candidates []int
	for i := range sprints {
		n := strings.ToLower(sprints[i].Name)
		all := true
		for _, t := range terms {
			if !strings.Contains(n, t) {
				all = false
				break
			}
		}
		if all {
			candidates = append(candidates, i)
		}
	}
	if len(candidates) == 1 {
		return &sprints[candidates[0]]
	}
	// Levenshtein distance across candidates (or all sprints if none qualify).
	pool := candidates
	if len(pool) == 0 {
		for i := range sprints {
			pool = append(pool, i)
		}
	}
	best, bestDist := -1, int(^uint(0)>>1)
	for _, i := range pool {
		d := levenshtein(lower, strings.ToLower(sprints[i].Name))
		if d < bestDist {
			bestDist, best = d, i
		}
	}
	if best < 0 {
		return nil
	}
	return &sprints[best]
}

func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	row := make([]int, lb+1)
	for j := range row {
		row[j] = j
	}
	for i := 1; i <= la; i++ {
		prev := i
		for j := 1; j <= lb; j++ {
			sub := row[j-1]
			if ra[i-1] != rb[j-1] {
				sub++
			}
			cur := min(sub, row[j]+1, prev+1)
			row[j-1] = prev
			prev = cur
		}
		row[lb] = prev
	}
	return row[lb]
}

// MoveToSprint moves a Jira issue to the sprint with the given ID.
func MoveToSprint(ctx context.Context, client *jira.Client, sprintID int, key string) error {
	_, err := client.Sprint.MoveIssuesToSprintWithContext(ctx, sprintID, []string{key})
	if err != nil {
		return errors.Wrapf(err, "move %s to sprint %d", key, sprintID)
	}
	return nil
}

// SearchIssues executes a JQL query and returns up to maxResults issues as SearchResult values.
// Pass maxResults=0 to use the server default (typically 50).
func SearchIssues(
	ctx context.Context,
	client *jira.Client,
	host, jql string,
	maxResults int,
) ([]SearchResult, error) {
	opts := &jira.SearchOptions{
		MaxResults: maxResults,
		Fields:     []string{"summary", "status", "assignee", "priority", "issuetype"},
	}
	issues, _, err := client.Issue.SearchWithContext(ctx, jql, opts)
	if err != nil {
		return nil, errors.Wrapf(err, "JQL search: %s", jql)
	}
	results := make([]SearchResult, len(issues))
	for i, issue := range issues {
		r := SearchResult{
			Key:     issue.Key,
			Summary: issue.Fields.Summary,
			URL:     BrowseURL(host, issue.Key),
		}
		if issue.Fields.Status != nil {
			r.Status = issue.Fields.Status.Name
		}
		if issue.Fields.Assignee != nil {
			r.Assignee = issue.Fields.Assignee.DisplayName
		}
		results[i] = r
	}
	return results, nil
}
