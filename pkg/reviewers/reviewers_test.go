package reviewers

import (
	"reflect"
	"sort"
	"testing"
)

// sortedEqual compares two string slices without caring about order.
// Either both must be nil/empty or contain the same elements.
func sortedEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ac := append([]string(nil), a...)
	bc := append([]string(nil), b...)
	sort.Strings(ac)
	sort.Strings(bc)
	return reflect.DeepEqual(ac, bc)
}

func TestResolve(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		inputs     []string
		wantLogins []string
		wantTeams  []string
	}{
		{
			name:       "empty slice",
			inputs:     []string{},
			wantLogins: nil,
			wantTeams:  nil,
		},
		{
			name:       "nil slice",
			inputs:     nil,
			wantLogins: nil,
			wantTeams:  nil,
		},
		{
			name:       "blank tokens skipped",
			inputs:     []string{"", "  ", ""},
			wantLogins: nil,
			wantTeams:  nil,
		},
		{
			// Pre-formatted @login passes through as a login (without the @).
			name:       "pre-formatted @login",
			inputs:     []string{"@alice"},
			wantLogins: []string{"alice"},
			wantTeams:  nil,
		},
		{
			// Pre-formatted #team-slug passes through as a team (without the #).
			name:       "pre-formatted #team",
			inputs:     []string{"#my-team"},
			wantLogins: nil,
			wantTeams:  []string{"my-team"},
		},
		{
			// Known alias: "aric" → "@coady" → login "coady"
			name:       "alias aric",
			inputs:     []string{"aric"},
			wantLogins: []string{"coady"},
			wantTeams:  nil,
		},
		{
			// Known alias: "dave" → "@dbraley" → login "dbraley"
			name:       "alias dave",
			inputs:     []string{"dave"},
			wantLogins: []string{"dbraley"},
			wantTeams:  nil,
		},
		{
			// Alias lookup is case-insensitive.
			name:       "alias case-insensitive ARIC",
			inputs:     []string{"ARIC"},
			wantLogins: []string{"coady"},
			wantTeams:  nil,
		},
		{
			// Team alias: "platform" → "#infra-platform" → team "infra-platform"
			name:       "team alias platform",
			inputs:     []string{"platform"},
			wantLogins: nil,
			wantTeams:  []string{"infra-platform"},
		},
		{
			// Team alias: "tx" → "#teacher-experience"
			name:       "team alias tx",
			inputs:     []string{"tx"},
			wantLogins: nil,
			wantTeams:  []string{"teacher-experience"},
		},
		{
			// Unrecognised bare token treated as a literal login.
			name:       "bare unknown token as login",
			inputs:     []string{"unknownuser"},
			wantLogins: []string{"unknownuser"},
			wantTeams:  nil,
		},
		{
			// Multiple inputs — mix of user and team results.
			name:       "multiple mixed inputs",
			inputs:     []string{"aric", "platform", "@bob"},
			wantLogins: []string{"coady", "bob"},
			wantTeams:  []string{"infra-platform"},
		},
		{
			// Multiple logins from aliases.
			name:       "two aliases both users",
			inputs:     []string{"aric", "dave"},
			wantLogins: []string{"coady", "dbraley"},
			wantTeams:  nil,
		},
		{
			// Two team aliases.
			name:       "two team aliases",
			inputs:     []string{"tx", "districts"},
			wantLogins: nil,
			wantTeams:  []string{"teacher-experience", "districts"},
		},
		{
			// alias "class" and "classroom" both map to #teacher-experience.
			name:       "class alias",
			inputs:     []string{"class"},
			wantLogins: nil,
			wantTeams:  []string{"teacher-experience"},
		},
		{
			// alias "mcp" → "@seanmcp"
			name:       "mcp alias",
			inputs:     []string{"mcp"},
			wantLogins: []string{"seanmcp"},
			wantTeams:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotLogins, gotTeams := Resolve(tt.inputs)
			if !sortedEqual(gotLogins, tt.wantLogins) {
				t.Errorf("Resolve(%v) logins = %v, want %v", tt.inputs, gotLogins, tt.wantLogins)
			}
			if !sortedEqual(gotTeams, tt.wantTeams) {
				t.Errorf("Resolve(%v) teams = %v, want %v", tt.inputs, gotTeams, tt.wantTeams)
			}
		})
	}
}

func TestResolveCSV(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		input      string
		wantLogins []string
		wantTeams  []string
	}{
		{
			name:       "empty string",
			input:      "",
			wantLogins: nil,
			wantTeams:  nil,
		},
		{
			name:       "single login alias",
			input:      "aric",
			wantLogins: []string{"coady"},
			wantTeams:  nil,
		},
		{
			// Comma-separated.
			name:       "comma-separated logins",
			input:      "aric,dave",
			wantLogins: []string{"coady", "dbraley"},
			wantTeams:  nil,
		},
		{
			// Space-separated.
			name:       "space-separated logins",
			input:      "aric dave",
			wantLogins: []string{"coady", "dbraley"},
			wantTeams:  nil,
		},
		{
			// Comma-and-space-separated (original TypeScript --rr flag style).
			name:       "comma-space-separated",
			input:      "aric, dave",
			wantLogins: []string{"coady", "dbraley"},
			wantTeams:  nil,
		},
		{
			// Mix of user and team.
			name:       "user and team mixed",
			input:      "aric,platform",
			wantLogins: []string{"coady"},
			wantTeams:  []string{"infra-platform"},
		},
		{
			// Pre-formatted tokens via CSV.
			name:       "pre-formatted @login via csv",
			input:      "@bob,#my-team",
			wantLogins: []string{"bob"},
			wantTeams:  []string{"my-team"},
		},
		{
			// Bare unknown tokens.
			name:       "unknown bare tokens",
			input:      "alice,bob",
			wantLogins: []string{"alice", "bob"},
			wantTeams:  nil,
		},
		{
			// Extra spaces and commas are handled gracefully.
			name:       "extra spaces",
			input:      "  aric  ,  dave  ",
			wantLogins: []string{"coady", "dbraley"},
			wantTeams:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotLogins, gotTeams := ResolveCSV(tt.input)
			if !sortedEqual(gotLogins, tt.wantLogins) {
				t.Errorf("ResolveCSV(%q) logins = %v, want %v", tt.input, gotLogins, tt.wantLogins)
			}
			if !sortedEqual(gotTeams, tt.wantTeams) {
				t.Errorf("ResolveCSV(%q) teams = %v, want %v", tt.input, gotTeams, tt.wantTeams)
			}
		})
	}
}
