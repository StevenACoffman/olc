// Package tui provides shared lipgloss styles and small bubbletea helpers
// used across olc commands.
package tui

import (
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"

	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/cockroachdb/errors"
)

const (
	fetchListLoading fetchListState = iota
	fetchListReady
)

// Colour palette — ANSI 256-colour indices for broad terminal compatibility.
var (
	colorPurple = lipgloss.Color("99")
	colorGreen  = lipgloss.Color("76")
	colorRed    = lipgloss.Color("196")
	colorYellow = lipgloss.Color("220")
	colorCyan   = lipgloss.Color("87")
	colorGray   = lipgloss.Color("244")
	colorBlue   = lipgloss.Color("69")
	colorWhite  = lipgloss.Color("255")
)

// Shared base styles.
var (
	TitleStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(colorPurple)

	SuccessStyle = lipgloss.NewStyle().
			Foreground(colorGreen)

	ErrorStyle = lipgloss.NewStyle().
			Foreground(colorRed)

	WarnStyle = lipgloss.NewStyle().
			Foreground(colorYellow)

	InfoStyle = lipgloss.NewStyle().
			Foreground(colorCyan)

	SubtleStyle = lipgloss.NewStyle().
			Foreground(colorGray)

	HighlightStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(colorCyan)

	PromptStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(colorPurple)

	URLStyle = lipgloss.NewStyle().
			Foreground(colorBlue).
			Underline(true)

	PRNumberStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(colorPurple)

	BoldStyle = lipgloss.NewStyle().Bold(true)

	BoxStyle = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colorPurple).
			Padding(0, 1)

	// List item styles
	SelectedItemStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(colorPurple).
				Border(lipgloss.NormalBorder(), false, false, false, true).
				BorderForeground(colorPurple).
				PaddingLeft(1)

	NormalItemStyle = lipgloss.NewStyle().
			Foreground(colorWhite).
			PaddingLeft(2)
)

// inputPromptModel is a small bubbletea model for collecting a single text value.
type inputPromptModel struct {
	ti    textinput.Model
	label string
	done  bool
	value string
}

// ── Generic fetch-then-list model ─────────────────────────────────────────────

// FetchedMsg is the message a fetch tea.Cmd must return to deliver items to a
// FetchListModel. Commands that use FetchListModel return this from their
// fetchCmd closures instead of command-specific message types.
type FetchedMsg struct {
	Items []list.Item
	Err   error
}

type fetchListState int

// FetchListModel is a reusable two-state bubbletea model: spinner while data
// loads, filterable list once items arrive. Commands that need this pattern
// (prs, tasks) use this instead of hand-rolling identical models.
//
// Callers inspect Err on the value returned by tea.Program.Run to detect
// fetch failures.
type FetchListModel struct {
	state    fetchListState
	Spinner  spinner.Model
	List     list.Model
	Label    string
	FetchCmd tea.Cmd
	Err      error
	quitting bool
	onEnter  func(list.Item)
}

// Rendered prefix helpers

// Success renders a green ✓ message.
func Success(s string) string { return SuccessStyle.Render("✓ " + s) }

// Err renders a red ✗ message.
func Err(s string) string { return ErrorStyle.Render("✗ " + s) }

// Warn renders a yellow ⚠ message.
func Warn(s string) string { return WarnStyle.Render("⚠  " + s) }

// Info renders a cyan ℹ message.
func Info(s string) string { return InfoStyle.Render("ℹ  " + s) }

// Bold renders bold text.
func Bold(s string) string { return BoldStyle.Render(s) }

// URL renders a styled URL.
func URL(s string) string { return URLStyle.Render(s) }

// PRNum renders a styled PR number string (e.g. "#123").
func PRNum(n int) string { return PRNumberStyle.Render(fmt.Sprintf("#%d", n)) }

// Prompt renders a prompt label.
func Prompt(s string) string { return PromptStyle.Render(s) }

// Subtle renders dimmed secondary text.
func Subtle(s string) string { return SubtleStyle.Render(s) }

// ConfirmSimple prints a yes/no prompt to w and reads one line from r.
// It does not use bubbletea so it works even when the terminal is not a TTY.
func ConfirmSimple(w io.Writer, r io.Reader, message string, defaultYes bool) bool {
	hint := "[y/N]"
	if defaultYes {
		hint = "[Y/n]"
	}
	fmt.Fprintf(w, "%s %s ", PromptStyle.Render("?")+" "+message, SubtleStyle.Render(hint))
	var answer string
	_, _ = fmt.Fscan(r, &answer)
	answer = strings.TrimSpace(strings.ToLower(answer))
	if answer == "" {
		return defaultYes
	}
	return answer == "y" || answer == "yes"
}

// InputSimple prints a prompt to w and reads one line from r. It
// returns the trimmed input, or defaultVal if the user presses Enter without
// typing anything. Does not use bubbletea so it works outside a TTY context.
func InputSimple(w io.Writer, r io.Reader, message, defaultVal string) string {
	fmt.Fprintf(w,
		"%s %s %s ",
		PromptStyle.Render("?"),
		message,
		SubtleStyle.Render("(default: "+defaultVal+")"),
	)
	var answer string
	_, _ = fmt.Fscan(r, &answer)
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return defaultVal
	}
	return answer
}

// OpenBrowser opens url in the system default browser using the OS-specific
// open command (open on macOS, xdg-open on Linux, rundll32 on Windows).
// Returns an error for unsupported operating systems.
func OpenBrowser(url string) error {
	// exec.Command (not CommandContext) is intentional: the browser process
	// outlives the CLI and must not be killed when the CLI exits or is cancelled.
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		return errors.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	return cmd.Start()
}

// WrapText word-wraps text at width columns, preserving existing newlines.
// Each wrapped line is prefixed with indent spaces. Words longer than the
// remaining line width are never broken mid-word; they start a new line.
func WrapText(text string, width, indent int) string {
	prefix := strings.Repeat(" ", indent)
	var out strings.Builder
	for i, para := range strings.Split(text, "\n") {
		if i > 0 {
			out.WriteByte('\n')
		}
		if para == "" {
			continue
		}
		words := strings.Fields(para)
		line := prefix
		for _, w := range words {
			switch {
			case line == prefix:
				line += w
			case len(line)+1+len(w) <= width:
				line += " " + w
			default:
				out.WriteString(line)
				out.WriteByte('\n')
				line = prefix + w
			}
		}
		if line != prefix {
			out.WriteString(line)
		}
	}
	return out.String()
}

// PrintKV renders a key-value pair to w with the key left-aligned in a
// 16-character column and the value following. Uses SubtleStyle for the key.
func PrintKV(w io.Writer, key, value string) {
	fmt.Fprintf(w, "  %-16s %s\n", SubtleStyle.Render(key+":"), value)
}

func (m inputPromptModel) Init() tea.Cmd { return m.ti.Focus() }

func (m inputPromptModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if msg, ok := msg.(tea.KeyPressMsg); ok {
		switch msg.String() {
		case "enter":
			m.value = strings.TrimSpace(m.ti.Value())
			m.done = true
			return m, tea.Quit
		case "ctrl+c", "esc":
			m.done = true
			return m, tea.Quit
		}
	}
	var cmd tea.Cmd
	m.ti, cmd = m.ti.Update(msg)
	return m, cmd
}

func (m inputPromptModel) View() tea.View {
	if m.done {
		return tea.NewView("")
	}
	return tea.NewView(fmt.Sprintf("\n%s\n\n  %s\n\n%s\n",
		PromptStyle.Render(m.label),
		m.ti.View(),
		SubtleStyle.Render("  Enter to confirm · Esc to cancel"),
	))
}

// RunInputPrompt runs a bubbletea prompt and returns the entered text.
// Returns an empty string if the user cancels.
func RunInputPrompt(label, placeholder string) (string, error) {
	ti := textinput.New()
	ti.Placeholder = placeholder
	ti.CharLimit = 200
	ti.SetWidth(60)
	m := inputPromptModel{ti: ti, label: label}
	p := tea.NewProgram(m)
	result, err := p.Run()
	if err != nil {
		return "", err
	}
	return result.(inputPromptModel).value, nil
}

// Divider returns a dim horizontal rule.
func Divider(width int) string {
	if width <= 0 {
		width = 60
	}
	return SubtleStyle.Render(strings.Repeat("─", width))
}

// NewSpinner returns a pre-configured spinner.Model using the project's standard InfoStyle.
func NewSpinner() spinner.Model {
	return spinner.New(
		spinner.WithSpinner(spinner.Dot),
		spinner.WithStyle(InfoStyle),
	)
}

// NewList returns a pre-configured list.Model with the project's standard delegate styling.
// Pass title="" to set the title yourself after construction.
func NewList(title string, w, h int) list.Model {
	delegate := list.NewDefaultDelegate()
	delegate.Styles.SelectedTitle = SelectedItemStyle
	delegate.Styles.SelectedDesc = SelectedItemStyle.
		Foreground(lipgloss.Color("244")).
		Bold(false)
	l := list.New(nil, delegate, w, h)
	l.Title = title
	l.SetShowStatusBar(true)
	l.SetFilteringEnabled(true)
	l.Styles.Title = TitleStyle
	return l
}

// NewFetchListModel creates a FetchListModel ready to pass to tea.NewProgram.
//
//   - listTitle is the heading shown at the top of the list.
//   - loadingLabel is the text beside the spinner while fetching.
//   - fetch is the tea.Cmd that returns a FetchedMsg when complete.
//   - onEnter is called with the selected item when Enter is pressed (nil = disabled).
func NewFetchListModel(
	listTitle, loadingLabel string,
	fetch tea.Cmd,
	onEnter func(list.Item),
) FetchListModel {
	return FetchListModel{
		state:    fetchListLoading,
		Spinner:  NewSpinner(),
		List:     NewList(listTitle, 0, 0),
		Label:    loadingLabel,
		FetchCmd: fetch,
		onEnter:  onEnter,
	}
}

func (m FetchListModel) Init() tea.Cmd {
	return tea.Batch(m.Spinner.Tick, m.FetchCmd)
}

func (m FetchListModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.List.SetWidth(msg.Width)
		m.List.SetHeight(msg.Height)
		return m, nil

	case spinner.TickMsg:
		if m.state == fetchListLoading {
			var cmd tea.Cmd
			m.Spinner, cmd = m.Spinner.Update(msg)
			return m, cmd
		}
		return m, nil

	case FetchedMsg:
		if msg.Err != nil {
			m.Err = msg.Err
			m.quitting = true
			return m, tea.Quit
		}
		m.state = fetchListReady
		cmd := m.List.SetItems(msg.Items)
		return m, cmd

	case tea.KeyPressMsg:
		switch msg.String() {
		case "q", "esc":
			if m.state == fetchListReady && m.List.FilterState() != list.Filtering {
				m.quitting = true
				return m, tea.Quit
			}
		case "enter":
			if m.state == fetchListReady && m.List.FilterState() != list.Filtering {
				if m.onEnter != nil {
					if item := m.List.SelectedItem(); item != nil {
						m.onEnter(item)
					}
				}
				return m, nil
			}
		case "ctrl+c":
			m.quitting = true
			return m, tea.Quit
		}
	}

	if m.state == fetchListReady {
		var cmd tea.Cmd
		m.List, cmd = m.List.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m FetchListModel) View() tea.View {
	var content string
	switch m.state {
	case fetchListLoading:
		content = fmt.Sprintf("\n  %s %s\n", m.Spinner.View(), m.Label)
	case fetchListReady:
		content = m.List.View()
	}
	v := tea.NewView(content)
	v.AltScreen = true
	return v
}

// ── PR header ─────────────────────────────────────────────────────────────────

// PrintPRHeader writes the canonical PR header to w: PR number, bold title,
// URL on its own line, and branch direction (head → base). All commands that
// display a resolved PR should use this instead of hand-rolling format strings.
func PrintPRHeader(w io.Writer, number int, title, htmlURL, head, base string) {
	fmt.Fprintf(w, "\n  %s  %s\n  %s\n  %s → %s\n\n",
		PRNum(number), Bold(title), URL(htmlURL),
		Subtle(head), Subtle(base))
}
