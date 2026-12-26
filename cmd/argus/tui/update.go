package tui

import (
	"errors"

	"github.com/argusxdr/argus/cmd/argus/tui/auth"
	"github.com/argusxdr/argus/cmd/argus/tui/components"
	"github.com/argusxdr/argus/cmd/argus/tui/screens"
	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// Update implements tea.Model. It handles global key events and delegates to
// the active screen's update method.
func (m *AppModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	// Any request or the stream can have learned that the session is over
	if m.current != ScreenLogin && m.authState != m.noSession && !m.authState.IsAuthenticated() {
		m.authState = m.noSession
		return m, m.toLogin("Your session has ended. Sign in again.")
	}
	return m, cmd
}

func (m *AppModel) update(msg tea.Msg) tea.Cmd {
	if marked, ok := msg.(sessionMsg); ok {
		if marked.session != m.session {
			return nil
		}
		msg = marked.msg
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.statusBar = components.NewStatusBar(msg.Width)
		m.resize()
		return nil

	case tea.KeyMsg:
		return m.handleKey(msg)

	case screens.LoginSuccessMsg:
		return m.startSession(msg.State)

	case signedOutMsg:
		m.signedOut(msg.err)
		return nil

	case screens.EditRuleMsg:
		return m.editRule(msg.Editor)

	case screens.SignalOpenTraceMsg:
		// Signals screen emitted this — switch to trace screen and load the trace.
		var cmd tea.Cmd
		m.traceScreen, cmd = m.traceScreen.SetTrace(msg.TraceID)
		m.current = ScreenTrace
		return m.inSession(cmd)

	case screens.TraceGoBackMsg:
		// Trace screen navigated back — return to signals.
		m.current = ScreenSignals
		return nil
	}

	return m.delegateTo(m.receiver(msg), msg)
}

// receiver returns the screen that has asked for msg, which need not be the one that
// is shown by now.
func (m *AppModel) receiver(msg tea.Msg) Screen {
	switch msg.(type) {
	case screens.SignalLoadedMsg, screens.SignalStreamMsg:
		return ScreenSignals
	case screens.TraceLoadedMsg:
		return ScreenTrace
	case screens.AlertsLoadedMsg, screens.AlertActionResultMsg:
		return ScreenAlerts
	case screens.UsersLoadedMsg, screens.UserActionResultMsg:
		return ScreenUsers
	case screens.AuditLoadedMsg:
		return ScreenAudit
	}
	if screens.ForRules(msg) {
		return ScreenRules
	}
	return m.current
}

// editRule hands the terminal over to the editor. Not through inSession: Bubbletea
// has to see the message of tea.Exec itself.
func (m *AppModel) editRule(editor *screens.RuleEditor) tea.Cmd {
	if m.current != ScreenRules || m.quitConfirm {
		// The user is doing something else by now, and what they type is not for the editor
		return m.delegateTo(ScreenRules, editor.Done(errors.New("you left the rules before the editor could open")))
	}
	session := m.session
	return tea.Exec(editor, func(err error) tea.Msg { return sessionMsg{session, editor.Done(err)} })
}

// resize tells every screen the size of the window.
func (m *AppModel) resize() {
	if m.width == 0 {
		return
	}
	size := tea.WindowSizeMsg{Width: m.width, Height: m.height}
	m.delegateTo(ScreenLogin, size)
	for _, screen := range operatorScreens {
		m.delegateTo(screen, size)
	}
}

// show switches to a screen and loads its data.
func (m *AppModel) show(screen Screen) tea.Cmd {
	m.current = screen
	var load tea.Cmd
	switch screen {
	case ScreenSignals:
		load = m.signalsScreen.Init()
	case ScreenTrace:
		load = m.traceScreen.Init()
	case ScreenAlerts:
		load = m.alertsScreen.Init()
	case ScreenRules:
		load = m.rulesScreen.Init()
	case ScreenUsers:
		load = m.usersScreen.Init()
	case ScreenAudit:
		load = m.auditScreen.Init()
	}
	return m.inSession(load)
}

// capturesKeys reports whether the active screen needs every key, such as for text.
func (m *AppModel) capturesKeys() bool {
	switch m.current {
	case ScreenSignals:
		return m.signalsScreen.CapturesKeys()
	case ScreenAlerts:
		return m.alertsScreen.CapturesKeys()
	case ScreenRules:
		return m.rulesScreen.CapturesKeys()
	case ScreenUsers:
		return m.usersScreen.CapturesKeys()
	case ScreenAudit:
		return m.auditScreen.CapturesKeys()
	}
	return false
}

// handleKey dispatches global key events before delegating to the active screen.
func (m *AppModel) handleKey(msg tea.KeyMsg) tea.Cmd {
	// ctrl+c quits immediately from any screen. EndSession comes after.
	if key.Matches(msg, m.keys.Quit) {
		return tea.Quit
	}

	// On the login screen: only ctrl+c is global; all other keys go to the form.
	if m.current == ScreenLogin {
		// Not during a login: this could end the session that it starts
		if msg.Type == tea.KeyCtrlR && m.unended && !m.loginScreen.Busy() {
			m.loginScreen = m.loginScreen.WithNotice("Signing out…")
			return m.logout(auth.NewAuthState()) // the cookie is enough
		}
		return m.delegateTo(m.current, msg)
	}

	// --- Operator screen global keys ---

	// If quit confirm is active: handle y/n.
	if m.quitConfirm {
		switch msg.String() {
		case "y", "Y":
			return tea.Quit
		default:
			m.quitConfirm = false
			return nil
		}
	}

	if !m.helpVisible && m.capturesKeys() {
		return m.delegateTo(m.current, msg)
	}

	// ? — toggle help overlay.
	if key.Matches(msg, m.keys.Help_) {
		m.helpVisible = !m.helpVisible
		return nil
	}

	// Esc — close help or pass through.
	if key.Matches(msg, m.keys.Back) {
		if m.helpVisible {
			m.helpVisible = false
			return nil
		}
		return m.delegateTo(m.current, msg)
	}

	// q — quit with confirmation.
	if msg.String() == "q" {
		m.quitConfirm = true
		return nil
	}

	switch {
	case key.Matches(msg, m.keys.SignOut):
		return m.signOut()

	// Number keys 1–6 switch screens directly.
	case key.Matches(msg, m.keys.Screen1):
		return m.show(ScreenSignals)
	case key.Matches(msg, m.keys.Screen2):
		return m.show(ScreenTrace)
	case key.Matches(msg, m.keys.Screen3):
		return m.show(ScreenAlerts)
	case key.Matches(msg, m.keys.Screen4):
		return m.show(ScreenRules)
	case key.Matches(msg, m.keys.Screen5):
		return m.show(ScreenUsers)
	case key.Matches(msg, m.keys.Screen6):
		return m.show(ScreenAudit)

	// Tab / Shift+Tab — cycle screens.
	case key.Matches(msg, m.keys.NextScreen):
		return m.show(nextScreen(m.current))
	case key.Matches(msg, m.keys.PrevScreen):
		return m.show(prevScreen(m.current))
	}

	return m.delegateTo(m.current, msg)
}

// delegateTo sends the message to a screen and stores the updated screen model back
// in the AppModel.
func (m *AppModel) delegateTo(screen Screen, msg tea.Msg) (cmd tea.Cmd) {
	switch screen {
	case ScreenLogin:
		m.loginScreen, cmd = m.loginScreen.UpdateLogin(msg)
		return cmd // no session yet
	case ScreenSignals:
		m.signalsScreen, cmd = m.signalsScreen.UpdateSignals(msg)
	case ScreenTrace:
		m.traceScreen, cmd = m.traceScreen.UpdateTrace(msg)
	case ScreenAlerts:
		m.alertsScreen, cmd = m.alertsScreen.UpdateAlerts(msg)
	case ScreenRules:
		m.rulesScreen, cmd = m.rulesScreen.UpdateRules(msg)
	case ScreenUsers:
		m.usersScreen, cmd = m.usersScreen.UpdateUsers(msg)
	case ScreenAudit:
		m.auditScreen, cmd = m.auditScreen.UpdateAudit(msg)
	}
	return m.inSession(cmd)
}

// nextScreen cycles to the next operator screen (wraps around).
func nextScreen(current Screen) Screen {
	for i, s := range operatorScreens {
		if s == current {
			return operatorScreens[(i+1)%len(operatorScreens)]
		}
	}
	return ScreenSignals
}

// prevScreen cycles to the previous operator screen (wraps around).
func prevScreen(current Screen) Screen {
	for i, s := range operatorScreens {
		if s == current {
			idx := (i - 1 + len(operatorScreens)) % len(operatorScreens)
			return operatorScreens[idx]
		}
	}
	return ScreenSignals
}
