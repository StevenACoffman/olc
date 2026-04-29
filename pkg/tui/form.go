package tui

import (
	tea "charm.land/bubbletea/v2"
)

// FormStepDef describes one step in a FormModel.
// All fields are closures that capture the step's component and a shared result struct,
// allowing the FormModel to remain generic while each step owns its own state.
type FormStepDef struct {
	// Focus returns the tea.Cmd to run when this step becomes active (e.g. textinput.Focus()).
	// May return nil if no focus command is needed (e.g. a list step).
	Focus func() tea.Cmd

	// TryAdvance is called for every tea.KeyPressMsg that is not Ctrl+C.
	// It returns true if the key should cause the form to advance to the next step.
	// The function should also capture the component's current value into the result
	// struct before returning true.
	// Return false to let the key be forwarded to the component via Update.
	TryAdvance func(key tea.KeyPressMsg) bool

	// Update forwards a message to the underlying component (textinput, textarea, list)
	// and returns any resulting command. Called for both key messages that do not
	// advance, and for all non-key messages (spinner ticks, etc.).
	Update func(msg tea.Msg) tea.Cmd

	// Resize adjusts component dimensions in response to tea.WindowSizeMsg.
	// May be nil for steps whose components do not need resizing.
	Resize func(w, h int)

	// View renders this step's content as a string. The FormModel wraps it in
	// an AltScreen view automatically.
	View func() string
}

// FormModel is a generic multi-step bubbletea form.
// Ctrl+C always cancels at any step. Each step controls whether a given key
// advances to the next step via its TryAdvance function.
// Inspect Cancelled and Done on the value returned by tea.Program.Run.
type FormModel struct {
	Steps     []FormStepDef
	current   int
	Cancelled bool
	Done      bool
}

// NewFormModel returns a FormModel ready to pass to tea.NewProgram.
func NewFormModel(steps []FormStepDef) FormModel {
	return FormModel{Steps: steps}
}

func (m FormModel) Init() tea.Cmd {
	if len(m.Steps) == 0 {
		return nil
	}
	return m.Steps[0].Focus()
}

func (m FormModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		for _, s := range m.Steps {
			if s.Resize != nil {
				s.Resize(msg.Width, msg.Height)
			}
		}
		return m, nil

	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			m.Cancelled = true
			return m, tea.Quit
		}
		step := m.Steps[m.current]
		if step.TryAdvance(msg) {
			m.current++
			if m.current >= len(m.Steps) {
				m.Done = true
				return m, tea.Quit
			}
			return m, m.Steps[m.current].Focus()
		}
		return m, step.Update(msg)
	}

	return m, m.Steps[m.current].Update(msg)
}

func (m FormModel) View() tea.View {
	if m.current >= len(m.Steps) {
		return tea.NewView("")
	}
	v := tea.NewView(m.Steps[m.current].View())
	v.AltScreen = true
	return v
}
