package jira

import (
	"errors"
	"fmt"
	"io"

	jira "github.com/andygrunwald/go-jira"

	"github.com/StevenACoffman/olc/pkg/tui"
)

// ErrNotConfigured is returned by Connect when JIRA credentials are absent.
// Callers that treat JIRA as optional use errors.Is(err, ErrNotConfigured) to
// distinguish "not set up" from a genuine connection failure.
var ErrNotConfigured = errors.New("JIRA not configured")

// WrappedClient bundles an authenticated JIRA client with the host URL so
// callers do not need to import go-jira directly or separately track the host.
type WrappedClient struct {
	Client *jira.Client
	Host   string
}

// Connect loads JIRA credentials and returns a ready-to-use WrappedClient.
// Returns ErrNotConfigured when credentials are absent so callers can
// distinguish "not set up" (skip silently) from a genuine construction error.
func Connect() (*WrappedClient, error) {
	cfg, err := LoadConfig()
	if err != nil {
		return nil, ErrNotConfigured
	}
	client, err := NewClient(cfg)
	if err != nil {
		return nil, err
	}
	return &WrappedClient{Client: client, Host: cfg.Host}, nil
}

// SafeConnect is a convenience wrapper around Connect that handles errors by
// writing a warning to w. Returns nil both when JIRA is not configured and
// when the connection fails (in the latter case after warning). Callers treat
// a nil return as "JIRA unavailable — skip JIRA operations".
//
// Use SafeConnect in any command where JIRA is optional (pr, land, workon).
func SafeConnect(w io.Writer) *WrappedClient {
	wc, err := Connect()
	if err != nil {
		if !errors.Is(err, ErrNotConfigured) {
			fmt.Fprintln(w, tui.Warn("JIRA: "+err.Error()))
		}
		return nil
	}
	return wc
}
