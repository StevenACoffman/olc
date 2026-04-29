// Package findreviewers implements the "find-reviewers" command.
//
// It is a Go port of the Python script at bin/git-find-reviewers in the
// original our-lovely-cli-private repository.
//
// Algorithm:
//  1. Run git diff to find which lines of which files changed.
//  2. Run git blame --line-porcelain on each changed file to learn who wrote
//     each of those lines.
//  3. Rank authors by the number of changed lines they last touched and print
//     the top N candidates.
package findreviewers

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	"github.com/StevenACoffman/olc/pkg/tui"
)

var (
	diffLineRE = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? `)
	newFileRE  = regexp.MustCompile(`^--- (.+)`)
	authorRE   = regexp.MustCompile(`^author-mail <([^>]*)>`)
)

type authorCount struct {
	author string
	count  int
}

// Config holds the configuration for the find-reviewers command.
type Config struct {
	*root.Config
	NumReviewers  int
	OutputPerFile bool
	WholeFile     bool
	Revision      string
	Flags         *ff.FlagSet
	Command       *ff.Command
}

// New creates and registers the find-reviewers command with the given parent.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("find-reviewers").SetParent(parent.Flags)
	cfg.Flags.IntVar(&cfg.NumReviewers, 'n', "num-reviewers", 3,
		"how many reviewers to suggest")
	cfg.Flags.BoolVar(&cfg.OutputPerFile, 'f', "output-per-file",
		"print a separate ranked list for each changed file")
	cfg.Flags.BoolVar(&cfg.WholeFile, 'w', "whole-file",
		"rank based on the entire file, not just the changed lines")
	cfg.Flags.StringVar(&cfg.Revision, 'r', "revision", "HEAD",
		"base revision to diff against")
	cfg.Command = &ff.Command{
		Name:      "find-reviewers",
		Usage:     "olc find-reviewers [FLAGS] [FILE...]",
		ShortHelp: "suggest reviewers by analysing who last touched the changed lines",
		LongHelp: `Find-reviewers helps you pick the best reviewer(s) for a changeset.

It works by:
  1. Running "git diff -U0" against the base revision to find which lines
     of each file were modified (or deleted).
  2. Running "git blame --line-porcelain" to find who last authored each of
     those lines.
  3. Ranking authors by how many changed lines they own and printing the
     top --num-reviewers candidates.

If no FILE arguments are given, all modified/deleted files in the working
tree (relative to --revision) are analysed.

Flags:
  -n / --num-reviewers N   how many top reviewers to print (default 3)
  -f / --output-per-file   print a separate list per file instead of global
  -w / --whole-file        consider every line of each file, not just the diff
  -r / --revision REV      base revision to diff against (default HEAD)

Example usage:
  olc find-reviewers                    # analyse all changed files
  olc find-reviewers pkg/foo.go         # analyse one file
  olc find-reviewers -n 5 -f           # top-5 per file
  olc find-reviewers -w -r main        # whole-file, diff against main`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, args []string) error {
	// Step 1: find which lines changed.
	var modifiedLines map[string][]int
	var err error
	if cfg.WholeFile {
		modifiedLines, err = findWholefileLines(ctx, args, cfg.Revision)
	} else {
		modifiedLines, err = findModifiedLines(ctx, args, cfg.Revision)
	}
	if err != nil {
		return err
	}
	if len(modifiedLines) == 0 {
		fmt.Fprintln(cfg.Stdout, tui.Subtle("No modified lines found — nothing to analyse."))
		return nil
	}

	// Step 2: blame each file concurrently.
	annotationInfo := getAnnotationInfo(ctx, modifiedLines, cfg.Revision)

	// Step 3: count and rank.
	if cfg.OutputPerFile {
		abspaths := sortedKeys(modifiedLines)
		for _, abspath := range abspaths {
			fmt.Fprintf(cfg.Stdout, "\n%s\n", tui.TitleStyle.Render("─── "+abspath))
			counts := countLines(modifiedLines[abspath], annotationInfo[abspath])
			printRanking(cfg.Stdout, counts, cfg.NumReviewers)
		}
	} else {
		global := make(map[string]int)
		for abspath, lines := range modifiedLines {
			for author, n := range countLines(lines, annotationInfo[abspath]) {
				global[author] += n
			}
		}
		printRanking(cfg.Stdout, global, cfg.NumReviewers)
	}
	return nil
}

// ── git helpers ───────────────────────────────────────────────────────────────

// findModifiedLines runs "git diff -U0 --diff-filter=DM" and returns a map
// from absolute file path to the set of original line numbers that were
// modified (or deleted). Pure additions (hunk count == 0) are skipped since
// there are no original lines to blame.
func findModifiedLines(
	ctx context.Context,
	files []string,
	revision string,
) (map[string][]int, error) {
	args := []string{
		"diff", "-U0", "--diff-filter=DM",
		"--no-ext-diff", "--no-prefix",
		revision, "--",
	}
	args = append(args, files...)

	out, err := exec.CommandContext(ctx, "git", args...).Output()
	if err != nil {
		// Exit code 1 means there were diffs; only treat non-zero as error
		// when stderr says something went wrong. go's exec returns err for
		// any non-zero exit, but git diff exits 1 normally when there are
		// changes. We check whether output is non-empty to distinguish.
		if len(out) == 0 {
			return nil, errors.Wrap(err, "git diff")
		}
	}

	result := make(map[string][]int)
	var currentFile string

	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := scanner.Text()

		if m := newFileRE.FindStringSubmatch(line); m != nil {
			raw := m[1]
			// Skip the /dev/null sentinel (shouldn't appear with DM filter,
			// but be safe).
			if raw == "/dev/null" {
				currentFile = ""
				continue
			}
			abs, err := filepath.Abs(raw)
			if err != nil {
				abs = raw
			}
			currentFile = abs
			if _, ok := result[currentFile]; !ok {
				result[currentFile] = []int{}
			}
			continue
		}

		if currentFile == "" {
			continue
		}

		if m := diffLineRE.FindStringSubmatch(line); m != nil {
			start, _ := strconv.Atoi(m[1])
			count := 1
			if m[2] != "" {
				count, _ = strconv.Atoi(m[2])
			}
			// count == 0 means a pure insertion; no original lines to blame.
			for i := start; i < start+count; i++ {
				result[currentFile] = append(result[currentFile], i)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, errors.Wrap(err, "scanning diff output")
	}
	return result, nil
}

// gitRoot returns the absolute path of the top-level git repository directory.
func gitRoot(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", errors.Wrap(err, "git rev-parse --show-toplevel")
	}
	return strings.TrimSpace(string(out)), nil
}

// findWholefileLines returns a map from absolute file path to every line
// number in that file at revision, for each of the given files.
// When files is empty, it first discovers which files changed.
func findWholefileLines(
	ctx context.Context,
	files []string,
	revision string,
) (map[string][]int, error) {
	// absToRel maps absolute path → repo-relative path for git show.
	absToRel := make(map[string]string)

	if len(files) == 0 {
		// Auto-discover modified files. findModifiedLines returns absolute
		// paths as keys; we need repo-relative paths for git show.
		partial, err := findModifiedLines(ctx, nil, revision)
		if err != nil {
			return nil, err
		}
		root, err := gitRoot(ctx)
		if err != nil {
			return nil, err
		}
		for abs := range partial {
			rel, err := filepath.Rel(root, abs)
			if err != nil {
				rel = abs
			}
			absToRel[abs] = filepath.ToSlash(rel)
		}
	} else {
		// Explicit file arguments are already repo-relative paths.
		for _, f := range files {
			abs, err := filepath.Abs(f)
			if err != nil {
				abs = f
			}
			absToRel[abs] = filepath.ToSlash(f)
		}
	}

	result := make(map[string][]int, len(absToRel))
	for abs, rel := range absToRel {
		out, err := exec.CommandContext(ctx, "git", "show", revision+":"+rel).Output()
		if err != nil {
			// File may not exist in revision (e.g., newly added).
			continue
		}
		n := bytes.Count(out, []byte("\n"))
		lines := make([]int, n)
		for i := range lines {
			lines[i] = i + 1
		}
		result[abs] = lines
	}
	return result, nil
}

// getAnnotationInfo runs "git blame --line-porcelain" concurrently for every
// file in modifiedLines and returns a map from absolute path to a slice where
// index i holds the author email-local-part for the i-th line (1-based;
// index 0 is always "").
func getAnnotationInfo(
	ctx context.Context,
	modifiedLines map[string][]int,
	revision string,
) map[string][]string {
	type result struct {
		abspath string
		authors []string
		err     error
	}

	ch := make(chan result, len(modifiedLines))
	var wg sync.WaitGroup

	for abspath := range modifiedLines {
		wg.Add(1)
		go func(abspath string) {
			defer wg.Done()
			authors, err := blameFile(ctx, abspath, revision)
			ch <- result{abspath: abspath, authors: authors, err: err}
		}(abspath)
	}

	wg.Wait()
	close(ch)

	out := make(map[string][]string, len(modifiedLines))
	for r := range ch {
		if r.err != nil {
			// Non-fatal: binary files, deleted files, etc. Skip with empty.
			out[r.abspath] = []string{""}
			continue
		}
		out[r.abspath] = r.authors
	}
	return out
}

// blameFile runs "git blame -M -C --line-porcelain <revision> -- <file>" and
// returns a 1-based slice of author identifiers (index 0 is always "").
// Email addresses are trimmed to their local part (before @).
func blameFile(ctx context.Context, abspath, revision string) ([]string, error) {
	out, err := exec.CommandContext(
		ctx, "git", "blame", "-M", "-C", "--line-porcelain", revision, "--", abspath,
	).Output()
	if err != nil {
		return nil, errors.Wrapf(err, "git blame %s", abspath)
	}

	authors := []string{""} // slot 0 unused; lines are 1-based
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := scanner.Text()
		if m := authorRE.FindStringSubmatch(line); m != nil {
			author := m[1]
			if at := strings.Index(author, "@"); at >= 0 {
				author = author[:at]
			}
			authors = append(authors, author)
		}
	}
	return authors, errors.Wrap(scanner.Err(), "scanning blame output")
}

// ── ranking and output ────────────────────────────────────────────────────────

// countLines returns a map from author to the number of lines in lineNums
// that they last touched according to annotations. annotations is 1-based
// (index 0 is ""). Lines beyond the end of annotations are skipped.
func countLines(lineNums []int, annotations []string) map[string]int {
	counts := make(map[string]int)
	for _, ln := range lineNums {
		if ln < 1 || ln >= len(annotations) {
			continue
		}
		author := annotations[ln]
		if author != "" {
			counts[author]++
		}
	}
	return counts
}

// printRanking writes the top n authors from counts, sorted by count
// descending, with the percentage share.
func printRanking(w interface{ Write([]byte) (int, error) }, counts map[string]int, n int) {
	if len(counts) == 0 {
		fmt.Fprintln(w, "    (no blame data)")
		return
	}

	total := 0
	for _, c := range counts {
		total += c
	}

	ranked := make([]authorCount, 0, len(counts))
	for author, c := range counts {
		ranked = append(ranked, authorCount{author, c})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].count != ranked[j].count {
			return ranked[i].count > ranked[j].count
		}
		return ranked[i].author < ranked[j].author
	})

	if n > len(ranked) {
		n = len(ranked)
	}

	t := table.New().
		Border(lipgloss.NormalBorder()).
		BorderStyle(lipgloss.NewStyle().Foreground(lipgloss.Color("244"))).
		Headers("Reviewer", "Lines", "Share").
		StyleFunc(func(row, _ int) lipgloss.Style {
			if row == table.HeaderRow {
				return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("99"))
			}
			return lipgloss.NewStyle().Foreground(lipgloss.Color("255"))
		})

	for _, ac := range ranked[:n] {
		pct := float64(ac.count) * 100.0 / float64(total)
		t = t.Row(ac.author, strconv.Itoa(ac.count), fmt.Sprintf("%.1f%%", pct))
	}
	fmt.Fprintln(w, t.Render())
}

func sortedKeys(m map[string][]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
