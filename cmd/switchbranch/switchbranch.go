// Package switchbranch implements the "switch-branch" command.
// It lists local branches and lets the user pick one with an embedded fzf
// fuzzy-finder (no external fzf binary required).
package switchbranch

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/cockroachdb/errors"
	fzf "github.com/junegunn/fzf/src"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	"github.com/StevenACoffman/olc/pkg/tui"
)

// Config holds the configuration for the switch-branch command.
type Config struct {
	*root.Config
	Flags   *ff.FlagSet
	Command *ff.Command
}

// New creates and registers the switch-branch command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("switch-branch").SetParent(parent.Flags)
	cfg.Command = &ff.Command{
		Name:      "switch-branch",
		Usage:     "olc switch-branch [branch-name]",
		ShortHelp: "interactively switch to a local branch",
		LongHelp: `Switch-branch opens an embedded fuzzy-finder over all local branches
(excluding the current one) and checks out the selected branch.

Start typing to filter; arrow keys or Ctrl-N/P to move; Enter to select;
Esc or Ctrl-C to cancel without switching.

A preview panel on the right shows the last 10 commits on the highlighted
branch.

If a branch name (or unambiguous prefix) is given as an argument the
command checks it out directly without opening the picker.`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, args []string) error {
	branches, err := gitpkg.ListLocalBranches()
	if err != nil {
		return errors.Wrap(err, "listing branches")
	}

	current, _ := gitpkg.CurrentBranch()

	// Filter current branch from choices.
	var choices []string
	for _, b := range branches {
		if b != current {
			choices = append(choices, b)
		}
	}

	if len(choices) == 0 {
		return errors.New("no other local branches found")
	}

	// If branch name supplied as argument, resolve and checkout directly.
	if len(args) > 0 {
		return cfg.resolveAndCheckout(ctx, args[0], choices)
	}

	// Interactive fzf picker.
	selected, err := fzfPick(choices, current)
	if err != nil {
		return err
	}
	if selected == "" {
		fmt.Fprintln(cfg.Stdout, tui.Subtle("Cancelled."))
		return nil
	}
	return cfg.checkout(ctx, selected)
}

// fzfPick opens an embedded fzf picker over choices and returns the selected
// branch name, or "" if the user cancelled.
func fzfPick(choices []string, current string) (string, error) {
	inputChan := make(chan string)
	go func() {
		for _, b := range choices {
			inputChan <- b
		}
		close(inputChan)
	}()

	// Collect the single selection; wg ensures we read it after fzf closes
	// the output channel.
	var selected string
	outputChan := make(chan string)
	var wg sync.WaitGroup
	wg.Go(func() {
		for s := range outputChan {
			selected = s
		}
	})

	fzfArgs := []string{
		"--no-multi",
		"--reverse",
		"--height=50%",
		"--border",
		"--prompt=switch-branch> ",
		// Preview panel: recent commits on the highlighted branch.
		"--preview=git log --oneline --color=always -10 {}",
		"--preview-window=right:50%:wrap",
	}
	if current != "" {
		fzfArgs = append(fzfArgs, "--header=current: "+current)
	}

	options, err := fzf.ParseOptions(
		true, // honour $FZF_DEFAULT_OPTS_FILE and $FZF_DEFAULT_OPTS
		fzfArgs,
	)
	if err != nil {
		return "", errors.Wrap(err, "fzf options")
	}
	options.Input = inputChan
	options.Output = outputChan

	code, err := fzf.Run(options)
	wg.Wait()

	switch code {
	case fzf.ExitOk:
		return selected, nil
	case fzf.ExitNoMatch, fzf.ExitInterrupt:
		return "", nil
	default:
		if err != nil {
			return "", errors.Wrap(err, "fzf")
		}
		return "", nil
	}
}

// resolveAndCheckout checks out branch directly when given as an argument.
// Tries exact match first, then unambiguous prefix match.
func (cfg *Config) resolveAndCheckout(ctx context.Context, input string, choices []string) error {
	// Exact match.
	for _, b := range choices {
		if b == input {
			return cfg.checkout(ctx, b)
		}
	}
	// Prefix match.
	var matches []string
	for _, b := range choices {
		if strings.HasPrefix(b, input) {
			matches = append(matches, b)
		}
	}
	switch len(matches) {
	case 0:
		return errors.Errorf("no branch matches %q", input)
	case 1:
		return cfg.checkout(ctx, matches[0])
	default:
		fmt.Fprintf(cfg.Stderr, "Ambiguous prefix %q — did you mean one of:\n", input)
		for _, m := range matches {
			fmt.Fprintf(cfg.Stderr, "  %s\n", m)
		}
		return errors.New("please be more specific")
	}
}

func (cfg *Config) checkout(ctx context.Context, branch string) error {
	fmt.Fprintln(cfg.Stdout, tui.Subtle("$ git checkout "+branch))
	if err := gitpkg.Checkout(ctx, branch); err != nil {
		return errors.Wrap(err, "checkout")
	}
	fmt.Fprintln(cfg.Stdout, tui.Success("Switched to branch "+branch))
	return nil
}
