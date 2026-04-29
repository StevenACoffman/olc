// Package clog implements the "clog" command.
// It prints the asymmetric git log between a base branch and HEAD
// (i.e. commits reachable from HEAD but not from the base branch)
// and copies the result to the clipboard.
package clog

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// Config holds the configuration for the clog command.
type Config struct {
	*root.Config
	NoCopy  bool
	Flags   *ff.FlagSet
	Command *ff.Command
}

// New creates and registers the clog command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("clog").SetParent(parent.Flags)
	cfg.Flags.BoolVar(&cfg.NoCopy, 0, "no-copy", "print only, do not copy to clipboard")
	cfg.Command = &ff.Command{
		Name:      "clog",
		Usage:     "olc clog [base-branch] [FLAGS]",
		ShortHelp: "show commits between a base branch and HEAD, copying to clipboard",
		LongHelp: `Clog prints the one-line commit log for commits reachable from HEAD
that are not reachable from <base-branch> (i.e. git log <base>..HEAD).

If <base-branch> is omitted, clog tries to detect the default remote
branch from origin/HEAD, then falls back to "main" or "master".

The output is also copied to the clipboard automatically unless --no-copy
is specified.

This is useful for summarising the work on the current branch before
raising a pull request or writing release notes.`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, args []string) error {
	var base string
	if len(args) > 0 {
		base = args[0]
	} else {
		// Try to detect the default remote branch (e.g. origin/main).
		if remote, err := gitpkg.DefaultRemoteBranch(ctx); err == nil {
			base = remote
		} else {
			// Fall back to a local main/master heuristic.
			base = gitpkg.DefaultBaseBranch()
		}
		fmt.Fprintf(cfg.Stdout, "%s\n", tui.Subtle("Using base: "+base))
	}

	out, err := exec.CommandContext(
		ctx, "git", "log", base+"..HEAD",
		"--pretty=format:%h %s",
		"--no-merges",
	).Output()
	if err != nil {
		return errors.Wrapf(err, "git log %s..HEAD", base)
	}

	log := strings.TrimSpace(string(out))
	if log == "" {
		fmt.Fprintf(cfg.Stdout, "%s\n", tui.Subtle("No commits ahead of "+base+"."))
		return nil
	}

	fmt.Fprintln(cfg.Stdout, log)

	if cfg.NoCopy {
		return nil
	}

	if err := copyToClipboard(ctx, log); err != nil {
		fmt.Fprintln(cfg.Stderr, tui.Warn("Could not copy to clipboard: "+err.Error()))
	} else {
		fmt.Fprintf(cfg.Stdout, "\n%s\n", tui.Subtle("** Log copied to clipboard **"))
	}
	return nil
}

// copyToClipboard writes text to the system clipboard using the appropriate
// platform-specific utility.
func copyToClipboard(ctx context.Context, text string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "pbcopy")
	case "linux":
		if _, err := exec.LookPath("xclip"); err == nil {
			cmd = exec.CommandContext(ctx, "xclip", "-selection", "clipboard")
		} else if _, err := exec.LookPath("xsel"); err == nil {
			cmd = exec.CommandContext(ctx, "xsel", "--clipboard", "--input")
		} else {
			return errors.New("no clipboard utility found; install xclip or xsel")
		}
	default:
		return errors.Errorf("clipboard not supported on %s", runtime.GOOS)
	}
	cmd.Stdin = strings.NewReader(text)
	return errors.Wrap(cmd.Run(), "clipboard write")
}
