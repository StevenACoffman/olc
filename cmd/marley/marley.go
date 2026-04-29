// Package marley implements the "marley" command.
// It searches GitHub for issues/PRs involving the current user that were
// updated on the same calendar day in previous years and months — a GitHub
// "time-machine" or "on this day" feature.
// Originally a 2020 Hackathon project.
package marley

import (
	"context"
	"fmt"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/peterbourgon/ff/v4"

	"github.com/StevenACoffman/olc/cmd/root"
	gitpkg "github.com/StevenACoffman/olc/pkg/git"
	ghpkg "github.com/StevenACoffman/olc/pkg/github"
	"github.com/StevenACoffman/olc/pkg/tui"
)

type memory struct {
	item      ghpkg.IssueSearchResult
	timeframe string // "year" or "month"
	num       int
}

// Config holds the configuration for the marley command.
type Config struct {
	*root.Config
	Org      string
	YearsAgo int
	NoBrowse bool
	Flags    *ff.FlagSet
	Command  *ff.Command
}

// New creates and registers the marley command with the given parent config.
func New(parent *root.Config) *Config {
	var cfg Config
	cfg.Config = parent
	cfg.Flags = ff.NewFlagSet("marley").SetParent(parent.Flags)
	cfg.Flags.StringVar(
		&cfg.Org,
		0,
		"org",
		"",
		"GitHub organisation to search (default: owner from git remote)",
	)
	cfg.Flags.IntVar(&cfg.YearsAgo, 0, "years-ago", 5, "how many years back to search")
	cfg.Flags.BoolVar(
		&cfg.NoBrowse,
		0,
		"no-browse",
		"print the memory URL without opening the browser",
	)
	cfg.Command = &ff.Command{
		Name:      "marley",
		Usage:     "olc marley [FLAGS]",
		ShortHelp: "show a GitHub memory from the same day in a previous year or month",
		LongHelp: `Marley is a GitHub time-machine: it searches for issues and pull requests
that involved you on the same calendar day in previous years (going back
up to --years-ago years) or, if nothing is found there, in previous months
(up to 11 months ago).

When a memory is found it is displayed and you are given the option to
open it in your browser.

Originally a 2020 Hackathon project — expectations should be low!`,
		Flags: cfg.Flags,
		Exec:  cfg.exec,
	}
	parent.Command.Subcommands = append(parent.Command.Subcommands, cfg.Command)
	return &cfg
}

func (cfg *Config) exec(ctx context.Context, _ []string) error {
	fmt.Fprintln(
		cfg.Stdout,
		tui.Subtle(
			"* * * * This was a 2020 Hackathon project, so don't set your expectations too high! * * * *",
		),
	)
	fmt.Fprintln(cfg.Stdout)

	// Determine org from git remote if not specified.
	org := cfg.Org
	if org == "" {
		owner, _, err := gitpkg.OwnerAndRepo()
		if err != nil {
			return errors.Wrap(err, "could not detect org from git remote (use --org)")
		}
		org = owner
	}

	ghClient, err := ghpkg.New(ctx, org, "")
	if err != nil {
		return errors.Wrap(err, "GitHub auth")
	}

	me, err := ghClient.GetAuthenticatedUser(ctx)
	if err != nil {
		return errors.Wrap(err, "getting GitHub user")
	}

	today := time.Now()

	// Search years first, then months.
	memory, err := cfg.searchYears(ctx, ghClient, org, me, today, cfg.YearsAgo)
	if err != nil {
		return err
	}
	if memory != nil {
		return cfg.printAndMaybeOpen(memory)
	}

	memory, err = cfg.searchMonths(ctx, ghClient, org, me, today, 11)
	if err != nil {
		return err
	}
	if memory != nil {
		return cfg.printAndMaybeOpen(memory)
	}

	fmt.Fprintln(
		cfg.Stdout,
		tui.Subtle("No memories found for today's date. Come back another day!"),
	)
	return nil
}

// searchYears searches for items from the same day in previous years,
// counting backwards from yearsAgo to 1.
func (cfg *Config) searchYears(
	ctx context.Context,
	c *ghpkg.Client,
	org, user string,
	today time.Time,
	yearsAgo int,
) (*memory, error) {
	for n := yearsAgo; n >= 1; n-- {
		date := time.Date(today.Year()-n, today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
		items, err := c.SearchInvolves(ctx, org, user, date.Format("2006-01-02"))
		if err != nil {
			return nil, errors.Wrap(err, "searching GitHub")
		}
		if len(items) > 0 {
			return &memory{item: items[0], timeframe: "year", num: n}, nil
		}
	}
	return nil, nil //nolint:nilnil // nil + nil = "nothing found"; callers check pointer
}

// searchMonths searches for items from the same day in previous months,
// counting backwards from monthsAgo to 1. Months that don't have the day
// (e.g. Feb 30) are skipped.
func (cfg *Config) searchMonths(
	ctx context.Context,
	c *ghpkg.Client,
	org, user string,
	today time.Time,
	monthsAgo int,
) (*memory, error) {
	for n := monthsAgo; n >= 1; n-- {
		y, m, d := today.Year(), int(today.Month()), today.Day()
		// Step back n months, handling year boundaries.
		m -= n
		for m <= 0 {
			m += 12
			y--
		}
		// Skip if this month doesn't have that day (e.g. no Feb 30).
		if d > daysInMonth(m, y) {
			continue
		}
		date := fmt.Sprintf("%04d-%02d-%02d", y, m, d)
		items, err := c.SearchInvolves(ctx, org, user, date)
		if err != nil {
			return nil, errors.Wrap(err, "searching GitHub")
		}
		if len(items) > 0 {
			return &memory{item: items[0], timeframe: "month", num: n}, nil
		}
	}
	return nil, nil //nolint:nilnil // nil + nil = "nothing found"; callers check pointer
}

func (cfg *Config) printAndMaybeOpen(mem *memory) error {
	unit := mem.timeframe
	if mem.num != 1 {
		unit += "s"
	}

	fmt.Fprintln(cfg.Stdout)
	fmt.Fprintln(cfg.Stdout, tui.Divider(80))
	fmt.Fprintf(cfg.Stdout, "  %s\n",
		tui.Info(fmt.Sprintf("You have a memory from %d %s ago!", mem.num, unit)))
	fmt.Fprintf(cfg.Stdout, "  %s by %s\n",
		tui.Bold(`"`+mem.item.Title+`"`),
		tui.Subtle(mem.item.Author))
	fmt.Fprintf(cfg.Stdout, "  %s\n", tui.URL(mem.item.HTMLURL))
	fmt.Fprintln(cfg.Stdout, tui.Divider(80))
	fmt.Fprintln(cfg.Stdout)

	if cfg.NoBrowse {
		return nil
	}
	if cfg.Confirm("Would you like to open this in your browser?", true) {
		if err := tui.OpenBrowser(mem.item.HTMLURL); err != nil {
			fmt.Fprintln(cfg.Stderr, tui.Warn("Could not open browser: "+err.Error()))
			fmt.Fprintln(cfg.Stdout, tui.URL(mem.item.HTMLURL))
		}
	}
	return nil
}

// daysInMonth returns the number of days in the given month (1-based) and year.
func daysInMonth(month, year int) int {
	// time.Date with day=0 of the next month gives the last day of month.
	return time.Date(year, time.Month(month+1), 0, 0, 0, 0, 0, time.UTC).Day()
}
