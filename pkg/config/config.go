// Package config manages olc settings stored in git config under the "ka.olc.*" namespace.
package config

import (
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"
)

// ANAAlways, ANANever, and ANAAsk are the valid string values for ANAOptions.
const (
	ANAAlways ANAOptions = "always"
	ANANever  ANAOptions = "never"
	ANAAsk    ANAOptions = "ask"
)

// AWNAAlways, AWNAWarn, AWNANever, and AWNAAsk are the valid string values for AWNAOptions.
const (
	AWNAAlways AWNAOptions = "always"
	AWNAWarn   AWNAOptions = "warn"
	AWNANever  AWNAOptions = "never"
	AWNAAsk    AWNAOptions = "ask"
)

// Keys maps Config field names to their git config key paths.
var Keys = map[string]string{
	"AbortOnDirtyGit":                      "ka.olc.abortOnDirtyGit",
	"AbortOnUntrackedFiles":                "ka.olc.abortOnUntrackedFiles",
	"AbortOnBehindUpstream":                "ka.olc.abortOnBehindUpstream",
	"PreferredJiraProjectKey":              "ka.olc.preferredJiraProjectKey",
	"TargetBranches":                       "ka.olc.targetBranches",
	"ShowToolTips":                         "ka.olc.showToolTips",
	"Quiet":                                "ka.olc.quiet",
	"NoJira":                               "ka.olc.noJira",
	"SmartJiraSkipping":                    "ka.olc.smartJiraSkipping",
	"PRDraft":                              "ka.pr.draftAsDefault",
	"PRBrowse":                             "ka.pr.browse",
	"PRPushFirst":                          "ka.pr.pushFirst",
	"PRAllowRemotesAsBase":                 "ka.pr.allowRemotesAsBase",
	"PRPreserveTracking":                   "ka.pr.preserveTracking",
	"PRMessageSummaryFromCommits":          "ka.prMessage.summaryFromCommits",
	"PRMessageSummaryFromCommitsThreshold": "ka.prMessage.summaryFromCommitsThreshold",
	"LandIgnoreBotComments":                "ka.land.ignoreBotComments",
	"LandMergeBaseIntoChildren":            "ka.land.mergeBaseIntoChildren",
	"JiraToolAlwaysVerify":                 "ka.jiraTool.alwaysVerify",
	"WarnBeforeUpdatingGitHubMessage":      "ka.olc.warnBeforeUpdatingGitHubMessage",
	"WorkonPrefix":                         "ka.olc.workonPrefix",
	"StoryPointsField":                     "ka.olc.storyPointsField",
}

// ANAOptions controls always/never/ask behaviour for a feature.
type ANAOptions string

// AWNAOptions controls always/warn/never/ask behaviour for a feature.
type AWNAOptions string

// Config holds all olc runtime options read from git config.
type Config struct {
	AbortOnDirtyGit                      AWNAOptions
	AbortOnUntrackedFiles                AWNAOptions
	AbortOnBehindUpstream                AWNAOptions
	PreferredJiraProjectKey              string
	TargetBranches                       []string
	ShowToolTips                         bool
	Quiet                                bool
	NoJira                               bool
	SmartJiraSkipping                    bool
	PRDraft                              bool
	PRBrowse                             ANAOptions
	PRPushFirst                          ANAOptions
	PRAllowRemotesAsBase                 bool
	PRPreserveTracking                   bool
	PRMessageSummaryFromCommits          bool
	PRMessageSummaryFromCommitsThreshold int
	LandIgnoreBotComments                []string
	LandMergeBaseIntoChildren            ANAOptions
	JiraToolAlwaysVerify                 bool
	WarnBeforeUpdatingGitHubMessage      bool
	WorkonPrefix                         string
	StoryPointsField                     string
}

// SplitTrimCSV splits a comma-separated string, trims whitespace from each
// element, and drops empty elements. Used to parse list-valued config flags
// such as --target-branches and --ignore-bot-comments.
func SplitTrimCSV(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if t := strings.TrimSpace(part); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// ValidANA reports whether s is a valid ANAOptions value.
func ValidANA(s string) bool {
	switch ANAOptions(s) {
	case ANAAlways, ANANever, ANAAsk:
		return true
	}
	return false
}

// ValidAWNA reports whether s is a valid AWNAOptions value.
func ValidAWNA(s string) bool {
	switch AWNAOptions(s) {
	case AWNAAlways, AWNAWarn, AWNANever, AWNAAsk:
		return true
	}
	return false
}

// Get reads a single git config value. Returns ("", error) if not set.
func Get(key string) (string, error) {
	out, err := exec.Command("git", "config", "--get", key).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// Set writes a git config value at global scope.
func Set(key, value string) error {
	return exec.Command("git", "config", "--global", key, value).Run()
}

// applyAWNA reads key from git config and, if valid, sets *dest; otherwise logs
// a warning. It is a no-op when the key is not present in git config.
func applyAWNA(key string, dest *AWNAOptions) {
	v, err := Get(key)
	if err != nil {
		return
	}
	if ValidAWNA(v) {
		*dest = AWNAOptions(v)
	} else {
		slog.Warn("invalid git config value; keeping default",
			"key", key, "value", v, "valid", "always|warn|never|ask")
	}
}

// applyANA reads key from git config and, if valid, sets *dest; otherwise logs
// a warning. It is a no-op when the key is not present in git config.
func applyANA(key string, dest *ANAOptions) {
	v, err := Get(key)
	if err != nil {
		return
	}
	if ValidANA(v) {
		*dest = ANAOptions(v)
	} else {
		slog.Warn("invalid git config value; keeping default",
			"key", key, "value", v, "valid", "always|never|ask")
	}
}

// applyBool reads key from git config and sets *dest to (v == "true").
// It is a no-op when the key is not present in git config.
func applyBool(key string, dest *bool) {
	v, err := Get(key)
	if err != nil {
		return
	}
	*dest = v == "true"
}

// applyString reads key from git config and sets *dest when the value is
// non-empty. It is a no-op when the key is not present in git config.
func applyString(key string, dest *string) {
	v, err := Get(key)
	if err != nil || v == "" {
		return
	}
	*dest = v
}

// Load reads all olc config values from git config, applying defaults for
// anything not set.
func Load() *Config {
	cfg := &Config{
		AbortOnDirtyGit:             AWNAWarn,
		AbortOnUntrackedFiles:       AWNAWarn,
		AbortOnBehindUpstream:       AWNAWarn,
		TargetBranches:              []string{"main", "master"},
		ShowToolTips:                true,
		PRBrowse:                    ANAAsk,
		PRPushFirst:                 ANAAsk,
		PRMessageSummaryFromCommits: true,
		LandIgnoreBotComments:       []string{"khan-actions-bot"},
		LandMergeBaseIntoChildren:   ANAAsk,
		WorkonPrefix:                "feature/",
		StoryPointsField:            "customfield_10105",
	}

	applyAWNA(Keys["AbortOnDirtyGit"], &cfg.AbortOnDirtyGit)
	applyAWNA(Keys["AbortOnUntrackedFiles"], &cfg.AbortOnUntrackedFiles)
	applyAWNA(Keys["AbortOnBehindUpstream"], &cfg.AbortOnBehindUpstream)
	applyString(Keys["PreferredJiraProjectKey"], &cfg.PreferredJiraProjectKey)
	if v, err := Get(Keys["TargetBranches"]); err == nil && v != "" {
		cfg.TargetBranches = SplitTrimCSV(v)
	}
	if v, err := Get(Keys["ShowToolTips"]); err == nil {
		cfg.ShowToolTips = v != "false"
	}
	applyBool(Keys["Quiet"], &cfg.Quiet)
	applyBool(Keys["NoJira"], &cfg.NoJira)
	applyBool(Keys["SmartJiraSkipping"], &cfg.SmartJiraSkipping)
	applyBool(Keys["PRDraft"], &cfg.PRDraft)
	applyANA(Keys["PRBrowse"], &cfg.PRBrowse)
	applyANA(Keys["PRPushFirst"], &cfg.PRPushFirst)
	applyBool(Keys["PRAllowRemotesAsBase"], &cfg.PRAllowRemotesAsBase)
	applyBool(Keys["PRPreserveTracking"], &cfg.PRPreserveTracking)
	applyBool(Keys["PRMessageSummaryFromCommits"], &cfg.PRMessageSummaryFromCommits)
	if v, err := Get(Keys["PRMessageSummaryFromCommitsThreshold"]); err == nil {
		if n, err2 := fmt.Sscan(
			v,
			&cfg.PRMessageSummaryFromCommitsThreshold,
		); err2 != nil ||
			n == 0 {
			slog.Warn(
				"invalid PRMessageSummaryFromCommitsThreshold in git config; ignoring",
				"value",
				v,
			)
			cfg.PRMessageSummaryFromCommitsThreshold = 0
		}
	}
	if v, err := Get(Keys["LandIgnoreBotComments"]); err == nil && v != "" {
		cfg.LandIgnoreBotComments = SplitTrimCSV(v)
	}
	applyBool(Keys["JiraToolAlwaysVerify"], &cfg.JiraToolAlwaysVerify)
	applyBool(Keys["WarnBeforeUpdatingGitHubMessage"], &cfg.WarnBeforeUpdatingGitHubMessage)
	applyANA(Keys["LandMergeBaseIntoChildren"], &cfg.LandMergeBaseIntoChildren)
	applyString(Keys["WorkonPrefix"], &cfg.WorkonPrefix)
	applyString(Keys["StoryPointsField"], &cfg.StoryPointsField)

	return cfg
}

// PrintAll prints all known config keys and their current values to w.
func PrintAll(w io.Writer) {
	for field, key := range Keys {
		v, err := Get(key)
		if err != nil {
			fmt.Fprintf(w, "  %-45s (%s): <not set>\n", field, key)
		} else {
			fmt.Fprintf(w, "  %-45s (%s): %q\n", field, key, v)
		}
	}
}
