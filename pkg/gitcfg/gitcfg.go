// Package gitcfg provides an ff/v4-compatible config file parser that reads
// git config files (.git/config, ~/.gitconfig) and maps known ka.* keys to
// their corresponding olc flag names.
package gitcfg

import (
	"io"
	"strings"

	gogitcfg "github.com/go-git/go-git/v5/plumbing/format/config"
)

// flagNames maps lowercase "section[.subsection].key" git config paths to
// the registered ff flag names they correspond to.
var flagNames = map[string]string{
	// global / root flags
	"ka.olc.nojira":                          "no-jira",
	"ka.olc.quiet":                           "quiet",
	"ka.olc.preferredjiraprojectkey":         "jira-project",
	"ka.olc.storypointsfield":                "story-points-field",
	"ka.olc.smartjiraskipping":               "smart-jira-skip",
	"ka.olc.warnbeforeupdatinggithubmessage": "warn-before-github-update",
	"ka.olc.abortondirtygit":                 "on-dirty-git",
	"ka.olc.abortonuntrackedfiles":           "on-untracked-files",
	"ka.olc.abortonbehindupstream":           "on-behind-upstream",
	"ka.olc.showtips":                        "show-tips",
	"ka.olc.targetbranches":                  "target-branches",

	// pr flags
	"ka.pr.draftasdefault":     "draft",
	"ka.pr.preservetracking":   "preserve-tracking",
	"ka.pr.browse":             "browse",
	"ka.pr.pushfirst":          "push-first",
	"ka.pr.allowremotesasbase": "allow-remotes-as-base",

	// prMessage flags
	"ka.prmessage.summaryfromcommits":          "summary-from-commits",
	"ka.prmessage.summaryfromcommitsthreshold": "summary-from-commits-threshold",

	// land flags
	"ka.land.mergebaseintochildren": "merge-base-into-children",
	"ka.land.ignorebotcomments":     "ignore-bot-comments",

	// jira flags
	"ka.jiratool.alwaysverify": "jira-always-verify",
}

// Parser is an ff/v4 ConfigFileParseFunc that reads a git config file and
// calls set for each key that maps to a known olc flag.
func Parser(r io.Reader, set func(name, value string) error) error {
	cfg := gogitcfg.New()
	if err := gogitcfg.NewDecoder(r).Decode(cfg); err != nil {
		return err
	}
	for _, section := range cfg.Sections {
		// Keys directly under [section] (no subsection).
		for _, opt := range section.Options {
			key := strings.ToLower(section.Name + "." + opt.Key)
			if flagName, ok := flagNames[key]; ok {
				if err := set(flagName, opt.Value); err != nil {
					return err
				}
			}
		}
		// Keys under [section "subsection"].
		for _, sub := range section.Subsections {
			for _, opt := range sub.Options {
				key := strings.ToLower(section.Name + "." + sub.Name + "." + opt.Key)
				if flagName, ok := flagNames[key]; ok {
					if err := set(flagName, opt.Value); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}
