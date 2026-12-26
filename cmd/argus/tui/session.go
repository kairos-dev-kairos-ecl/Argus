package tui

import (
	"context"
	"time"

	"github.com/argusxdr/argus/cmd/argus/tui/api"
	"github.com/argusxdr/argus/cmd/argus/tui/auth"
	"github.com/argusxdr/argus/cmd/argus/tui/screens"
	tea "github.com/charmbracelet/bubbletea"
)

// signOutTimeout is how long quitting may take if the server does not answer.
const signOutTimeout = 5 * time.Second

// sessionMsg is a message of a screen, marked with the session in which it began.
// What a screen has asked for must not be shown to whoever signs in next.
type sessionMsg struct {
	session int
	msg     tea.Msg
}

// signedOutMsg is the result of signing out.
type signedOutMsg struct{ err error }

// inSession marks the messages of cmd with the current session.
func (m *AppModel) inSession(cmd tea.Cmd) tea.Cmd {
	if cmd == nil {
		return nil
	}
	session := m.session
	return func() tea.Msg { return mark(session, cmd()) }
}

func mark(session int, msg tea.Msg) tea.Msg {
	switch msg := msg.(type) {
	case nil:
		return nil
	case tea.BatchMsg:
		marked := make(tea.BatchMsg, 0, len(msg))
		for _, cmd := range msg {
			if cmd != nil {
				marked = append(marked, func() tea.Msg { return mark(session, cmd()) })
			}
		}
		return marked
	default:
		return sessionMsg{session, msg}
	}
}

// newScreens gives the operator screens nothing of an earlier session.
func (m *AppModel) newScreens(client *api.Client, role string) {
	m.session++
	m.signalsScreen.CloseStream()
	m.apiClient = client
	m.signalsScreen = screens.NewSignalsModel(client)
	m.traceScreen = screens.NewTraceModel(client)
	m.alertsScreen = screens.NewAlertsModel(client)
	m.rulesScreen = screens.NewRulesModel(client)
	m.usersScreen = screens.NewUsersModel(client, role)
	m.auditScreen = screens.NewAuditModel(client, role)
	m.helpVisible, m.quitConfirm = false, false
}

// startSession shows the first screen to a user who has signed in.
func (m *AppModel) startSession(state *auth.AuthState) tea.Cmd {
	m.authState = state
	m.unended = false
	m.newScreens(api.NewClient(m.baseURL, state, m.authClient), state.Role())
	m.resize()
	var stream tea.Cmd
	m.signalsScreen, stream = m.signalsScreen.StartStream()
	return tea.Batch(m.inSession(stream), m.show(ScreenSignals))
}

// toLogin leaves the operator screens. notice says why.
func (m *AppModel) toLogin(notice string) tea.Cmd {
	m.newScreens(nil, "")
	m.current = ScreenLogin
	m.loginScreen = screens.NewLoginModel(m.authClient).WithNotice(notice)
	m.resize()
	return m.loginScreen.Init()
}

// signOut returns to the login at once and ends the session on the server. The user
// is told whether that worked.
func (m *AppModel) signOut() tea.Cmd {
	state := m.authState
	m.authState = auth.NewAuthState()
	m.unended = true
	return tea.Batch(m.toLogin("Signing out…"), m.logout(state))
}

func (m *AppModel) logout(state *auth.AuthState) tea.Cmd {
	client := m.authClient
	return func() tea.Msg { return signedOutMsg{client.Logout(context.Background(), state)} }
}

func (m *AppModel) signedOut(err error) {
	if m.current != ScreenLogin || !m.unended {
		return // somebody has signed in meanwhile
	}
	if err == nil {
		m.unended = false
		m.loginScreen = m.loginScreen.WithNotice("Signed out")
		return
	}
	m.loginScreen = m.loginScreen.WithNotice("Could not sign out: " + err.Error() +
		"\nThe session may still be open on the server. [ctrl+r] to try again")
}

// EndSession signs out if there is a session, also one that a login is just about to
// start, or that could not be ended before. Call it after the program has ended: the
// tokens are gone then, but on the server the session would go on. An error means that
// it may.
func (m *AppModel) EndSession() error {
	m.signalsScreen.CloseStream()
	ctx, cancel := context.WithTimeout(context.Background(), signOutTimeout)
	defer cancel()
	return m.authClient.Close(ctx, m.authState)
}
