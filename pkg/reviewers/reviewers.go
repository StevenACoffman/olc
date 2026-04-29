// Package reviewers provides nickname-to-GitHub-login resolution ported from
// the original our-lovely-cli config/reviewer-mapping.ts and
// cmd/shared/canonicalize-members-and-teams.ts.
//
// Resolution follows the same three-step priority order as the TypeScript
// implementation:
//
//  1. Pre-formatted token — "@login" passes through as a user login;
//     "#team-slug" passes through as a team slug.
//  2. Explicit alias lookup — the token (lowercased) is looked up in the
//     hard-coded mapping table ported from reviewer-mapping.ts.
//  3. Bare pass-through — unrecognised tokens are treated as literal GitHub
//     login names.
//
// The two exported entry points are [Resolve] (takes a []string) and
// [ResolveCSV] (splits a comma-or-space-separated string first).
package reviewers

import "strings"

// mapping mirrors config/reviewer-mapping.ts from the original TypeScript CLI.
// Keys are lowercase aliases; values are "@login" (user) or "#team-slug" (team).
var mapping = map[string]string{
	// Member (user) mappings
	// aric's GitHub full name is "A. Coady"
	"aric": "@coady",

	// david's GitHub full name is "David Braley"
	"dave": "@dbraley",

	// Drewbie is a nickname
	"drewbie": "@drewkiimon",

	// Danielle Whyte's nickname is "DW"
	"dw": "@daniellewhyte",

	// Emily's GitHub full name is just "Emily"
	"emilyjanzer": "@ejanzer",

	// Jason Chancey → hard-coded to jvoll
	"jason": "@jvoll",

	// Jeff Rockwell → hard-coded to jeff y
	"jeff": "@somewhatabstract",

	// Distinguish the two Jeffs on the mobile team
	"jeffl": "@jlauzy",
	"jeffw": "@jeffkhan",

	// "Jon" matches both "Jonathan" and "Jonah" as substrings
	"jon": "@jonmarkprice",

	// Kim's GitHub full name is "Kim Merrill"
	"kimberlymerrill": "@kmerrill27",

	"kphilip": "@kphilipkhan",

	// Matt's GitHub full name is "Matthew Morgan"
	"mattmorgan": "@matthewmorgan",

	// Sean McPherson's nickname is "mcp"
	"mcp": "@seanmcp",

	// Michael → mpolyak
	"michael": "@mpolyak",

	// Nicole's GitHub full name is "N"
	"nicole": "@nixterrimus",
	"nrowe":  "@nixterrimus",

	// "RJ" → rjcorwin, not rheajohnson
	"rj": "@rjcorwin",

	// Sean's GitHub full name is "Sean Driedger"
	"seandb": "@seandriedger",

	// Zaq is fairly unique
	"zaq": "@zaquestion",

	// Team mappings
	// Old name for #teacher-experience
	"class":     "#teacher-experience",
	"classroom": "#teacher-experience",

	// Districts team
	"dist":      "#districts",
	"districts": "#districts",

	// Infra platform team
	"platform": "#infra-platform",

	// Quality engineering team
	"qe-team": "#quality-engineering",

	// teacher-experience alias
	"tx": "#teacher-experience",
}

// Resolve takes a slice of reviewer tokens and returns separate slices of
// resolved user logins and team slugs, ready for the GitHub reviewer request
// API.
//
// Resolution priority (matching canonicalize-members-and-teams.ts):
//
//  1. Pre-formatted: "@login" → logins; "#team-slug" → teams.
//  2. Alias lookup: lowercased token found in the mapping table.
//  3. Pass-through: bare token treated as a literal GitHub login.
func Resolve(inputs []string) (logins, teams []string) {
	for _, raw := range inputs {
		token := strings.TrimSpace(raw)
		if token == "" {
			continue
		}

		// Step 1: pre-formatted tokens pass through directly.
		if after, ok := strings.CutPrefix(token, "@"); ok {
			logins = append(logins, after)
			continue
		}
		if after, ok := strings.CutPrefix(token, "#"); ok {
			teams = append(teams, after)
			continue
		}

		// Step 2: explicit alias lookup (case-insensitive).
		if mapped, ok := mapping[strings.ToLower(token)]; ok {
			if after, ok0 := strings.CutPrefix(mapped, "#"); ok0 {
				teams = append(teams, after)
			} else {
				logins = append(logins, strings.TrimPrefix(mapped, "@"))
			}
			continue
		}

		// Step 3: bare token treated as a literal GitHub login.
		logins = append(logins, token)
	}
	return logins, teams
}

// ResolveCSV splits a comma-or-space-separated string and calls [Resolve].
// Both "alice,bob" and "alice bob" and "alice, bob" are accepted, matching
// the original TypeScript --rr flag behaviour.
func ResolveCSV(s string) (logins, teams []string) {
	normalized := strings.ReplaceAll(s, ",", " ")
	var inputs []string
	inputs = append(inputs, strings.Fields(normalized)...)
	return Resolve(inputs)
}
