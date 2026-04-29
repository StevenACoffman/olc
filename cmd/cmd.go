// Package cmd is the dispatcher; it routes CLI arguments to the matching command.
package cmd

// climax:name olc
// climax:root-pkg root

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"

	"github.com/cockroachdb/errors"
	gogit "github.com/go-git/go-git/v5"
	"github.com/peterbourgon/ff/v4"
	"github.com/peterbourgon/ff/v4/ffhelp"

	"github.com/StevenACoffman/olc/cmd/audit"
	"github.com/StevenACoffman/olc/cmd/auditor"
	"github.com/StevenACoffman/olc/cmd/clog"
	"github.com/StevenACoffman/olc/cmd/commitment"
	"github.com/StevenACoffman/olc/cmd/deploybranch"
	"github.com/StevenACoffman/olc/cmd/dequeue"
	"github.com/StevenACoffman/olc/cmd/findreviewers"
	"github.com/StevenACoffman/olc/cmd/jira"
	"github.com/StevenACoffman/olc/cmd/land"
	"github.com/StevenACoffman/olc/cmd/marley"
	"github.com/StevenACoffman/olc/cmd/pr"
	"github.com/StevenACoffman/olc/cmd/prs"
	"github.com/StevenACoffman/olc/cmd/queue"
	"github.com/StevenACoffman/olc/cmd/restack"
	"github.com/StevenACoffman/olc/cmd/reviewbranch"
	"github.com/StevenACoffman/olc/cmd/root"
	"github.com/StevenACoffman/olc/cmd/switchbranch"
	"github.com/StevenACoffman/olc/cmd/tasks"
	"github.com/StevenACoffman/olc/cmd/version"
	"github.com/StevenACoffman/olc/cmd/workon"
	"github.com/StevenACoffman/olc/cmd/wti"
	"github.com/StevenACoffman/olc/pkg/gitcfg"
)

// Run parses args and dispatches to the matching command.
// args must not include the executable name (pass os.Args[1:]).
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	r := root.New(stdout, stderr)
	r.Stdin = stdin

	version.New(r)
	commitment.New(r)
	workon.New(r)
	wti.New(r)
	pr.New(r)
	prs.New(r)
	land.New(r)
	jira.New(r)
	audit.New(r)
	auditor.New(r)
	dequeue.New(r)
	queue.New(r)
	reviewbranch.New(r)
	restack.New(r)
	deploybranch.New(r)
	switchbranch.New(r)
	tasks.New(r)
	marley.New(r)
	clog.New(r)
	findreviewers.New(r)
	// register new commands here

	// Locate the git config file for the current repository. If we are outside
	// a repo, the file path will be empty and config file parsing is skipped.
	var parseOpts []ff.Option
	if root, err := gitRepoRoot(); err == nil && root != "" {
		gitConfigPath := filepath.Join(root, ".git", "config")
		parseOpts = append(parseOpts,
			ff.WithConfigFile(gitConfigPath),
			ff.WithConfigFileParser(gitcfg.Parser),
		)
	}
	parseOpts = append(parseOpts, ff.WithEnvVarPrefix("OLC"))

	if err := r.Command.Parse(args, parseOpts...); err != nil {
		fmt.Fprintf(stderr, "\n%s\n", ffhelp.Command(r.Command))
		return fmt.Errorf("parse: %w", err)
	}

	// Configure slog level based on --verbose. When verbose, DEBUG messages
	// from git commands, API calls, and config resolution are visible.
	if r.Verbose {
		slog.SetDefault(slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		})))
	}

	if err := r.Command.Run(ctx); err != nil {
		if !errors.Is(err, ff.ErrNoExec) {
			fmt.Fprintf(stderr, "\n%s\n", ffhelp.Command(r.Command.GetSelected()))
		}
		return err
	}

	return nil
}

// gitRepoRoot returns the absolute path to the root of the current git
// repository, or an error if the working directory is not inside a repo.
func gitRepoRoot() (string, error) {
	repo, err := gogit.PlainOpenWithOptions(".", &gogit.PlainOpenOptions{DetectDotGit: true})
	if err != nil {
		return "", err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return "", err
	}
	return wt.Filesystem.Root(), nil
}
