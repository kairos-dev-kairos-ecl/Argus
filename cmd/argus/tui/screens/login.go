package screens

import (
	"context"
	"fmt"
	"strings"

	"github.com/argusxdr/argus/cmd/argus/tui/auth"
	"github.com/argusxdr/argus/cmd/argus/tui/theme"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// FocusField identifies which login form field is focused.
type FocusField int

const (
	FocusEmail    FocusField = iota
	FocusPassword FocusField = iota
	FocusOTP      FocusField = iota
)

// LoginSuccessMsg is emitted when login completes successfully.
// The caller (AppModel) transitions to ScreenSignals when this is received.
type LoginSuccessMsg struct {
	State *auth.AuthState
}

// LoginMFAMsg is emitted by the auth command when mfa_required is returned.
// The login screen transitions to OTP entry mode when this is received.
type LoginMFAMsg struct {
	MFAToken string
}

// LoginModel is the Bubbletea model for the login screen.
// It supports email/password login and MFA OTP entry on the same screen.
//
// SECURITY: textinput contents are local-only and are never sent to logs or
// written to disk. The password field uses EchoPassword mode.
type LoginModel struct {
	emailInput    textinput.Model
	passwordInput textinput.Model
	otpInput      textinput.Model
	focused       FocusField
	mfaMode       bool
	mfaToken      string
	busy          bool // a request is under way; a second would use up the code
	errorMsg      string
	notice        string // why the user is here
	authClient    *auth.Client
	// plainHost is the host to which the password would go unencrypted, or "".
	// plainOK is whether the user has said that it may.
	plainHost         string
	plainAsk, plainOK bool
	width             int // of the window
}

// NewLoginModel creates a new LoginModel. authClient may be nil for tests.
func NewLoginModel(authClient *auth.Client) LoginModel {
	email := textinput.New()
	email.Placeholder = "email@example.com"
	email.CharLimit = 256
	email.Focus()

	password := textinput.New()
	password.Placeholder = "password"
	password.EchoMode = textinput.EchoPassword
	password.EchoCharacter = '•'
	password.CharLimit = 1024 // the server decides; one that is cut off would just be wrong

	otp := textinput.New()
	otp.Placeholder = "000000"
	otp.CharLimit = 32 // a backup code is longer than the six digits

	m := LoginModel{
		emailInput:    email,
		passwordInput: password,
		otpInput:      otp,
		focused:       FocusEmail,
		authClient:    authClient,
	}
	if authClient != nil {
		m.plainHost = authClient.Unencrypted()
	}
	return m
}

// WithNotice returns the model with a message for the user, such as why they have to
// sign in again.
func (m LoginModel) WithNotice(notice string) LoginModel {
	m.notice = notice
	return m
}

// Busy reports whether a login is under way.
func (m LoginModel) Busy() bool { return m.busy }

// Focused returns the currently focused field.
func (m LoginModel) Focused() FocusField {
	return m.focused
}

// MFAMode returns true when the screen is in OTP entry mode.
func (m LoginModel) MFAMode() bool {
	return m.mfaMode
}

// Init implements tea.Model. Starts cursor blinking on the email field.
func (m LoginModel) Init() tea.Cmd {
	return textinput.Blink
}

// Update implements tea.Model.
func (m LoginModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	updated, cmd := m.UpdateLogin(msg)
	return updated, cmd
}

// UpdateLogin is the type-safe update method used by tests.
func (m LoginModel) UpdateLogin(msg tea.Msg) (LoginModel, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)

	case LoginMFAMsg:
		m.mfaMode = true
		m.mfaToken = msg.MFAToken
		m.focused = FocusOTP
		m.errorMsg = ""
		m.emailInput.Blur()
		m.passwordInput.Blur()
		m.passwordInput.Reset()
		m.otpInput.Focus()
		return m, textinput.Blink

	case loginResultMsg:
		m.busy = false
		if msg.err != nil {
			m.errorMsg = msg.err.Error()
			m.otpInput.Reset()
			return m, nil
		}
		if msg.mfaRequired {
			return m, func() tea.Msg {
				return LoginMFAMsg{MFAToken: msg.state.MFAToken()}
			}
		}
		m.passwordInput.Reset()
		m.otpInput.Reset()
		m.mfaMode, m.mfaToken = false, ""
		return m, func() tea.Msg {
			return LoginSuccessMsg{State: msg.state}
		}
	}

	// Forward key events to the active textinput.
	return m.updateActiveInput(msg)
}

func (m LoginModel) handleKey(msg tea.KeyMsg) (LoginModel, tea.Cmd) {
	if m.busy {
		return m, nil
	}
	if msg.Type != tea.KeyEnter {
		m.plainAsk = false
	}
	switch msg.Type {
	case tea.KeyTab:
		return m.cycleFocus()

	case tea.KeyEsc:
		if m.mfaMode { // the token for the code lasts only some minutes
			m.mfaMode, m.mfaToken, m.errorMsg = false, "", ""
			m.otpInput.Reset()
			m.otpInput.Blur()
			m.focused = FocusPassword
			m.passwordInput.Focus()
			return m, textinput.Blink
		}

	case tea.KeyEnter:
		if m.mfaMode {
			return m.submitMFA()
		}
		return m.submitLogin()
	}

	return m.updateActiveInput(msg)
}

func (m LoginModel) cycleFocus() (LoginModel, tea.Cmd) {
	if m.mfaMode {
		return m, nil
	}
	if m.focused == FocusEmail {
		m.focused = FocusPassword
		m.emailInput.Blur()
		m.passwordInput.Focus()
	} else {
		m.focused = FocusEmail
		m.passwordInput.Blur()
		m.emailInput.Focus()
	}
	return m, textinput.Blink
}

func (m LoginModel) submitLogin() (LoginModel, tea.Cmd) {
	email := m.emailInput.Value()
	password := m.passwordInput.Value()
	if email == "" || password == "" {
		m.errorMsg = "Email and password are required"
		return m, nil
	}
	m.errorMsg = ""
	if m.plainHost != "" && !m.plainOK {
		if !m.plainAsk {
			m.plainAsk = true
			return m, nil
		}
		m.plainAsk, m.plainOK = false, true
	}

	if m.authClient == nil {
		// Test path: return a mock success.
		return m, func() tea.Msg {
			return loginResultMsg{state: auth.NewAuthState(), mfaRequired: false}
		}
	}

	m.busy, m.notice = true, ""
	client := m.authClient
	return m, func() tea.Msg {
		state, mfaRequired, err := client.Login(context.Background(), email, password)
		return loginResultMsg{state: state, mfaRequired: mfaRequired, err: err}
	}
}

func (m LoginModel) submitMFA() (LoginModel, tea.Cmd) {
	code := m.otpInput.Value()
	if strings.TrimSpace(code) == "" {
		m.errorMsg = "Enter the 6 digits from your authenticator app, or a backup code"
		return m, nil
	}
	m.errorMsg = ""

	if m.authClient == nil {
		return m, func() tea.Msg {
			return loginResultMsg{state: auth.NewAuthState(), mfaRequired: false}
		}
	}

	m.busy = true
	mfaToken := m.mfaToken
	client := m.authClient
	return m, func() tea.Msg {
		state, err := client.VerifyMFA(context.Background(), mfaToken, code)
		return loginResultMsg{state: state, err: err}
	}
}

func (m LoginModel) updateActiveInput(msg tea.Msg) (LoginModel, tea.Cmd) {
	var cmd tea.Cmd
	if m.mfaMode {
		m.otpInput, cmd = m.otpInput.Update(msg)
	} else if m.focused == FocusEmail {
		m.emailInput, cmd = m.emailInput.Update(msg)
	} else {
		m.passwordInput, cmd = m.passwordInput.Update(msg)
	}
	return m, cmd
}

// View renders the login screen.
func (m LoginModel) View() string {
	var sb strings.Builder

	sb.WriteString(theme.Title.Render("ARGUS XDR — Operator Login"))
	sb.WriteString("\n\n")

	if m.notice != "" {
		sb.WriteString(theme.Emphasis.Render(wrap(m.notice, m.width-4)))
		sb.WriteString("\n\n")
	}
	if m.plainHost != "" {
		sb.WriteString(theme.ErrorText.Render("Warning: the connection to " + m.plainHost + " is not encrypted."))
		sb.WriteString("\n")
		sb.WriteString(theme.Subtle.Render("Others on the network can read your password. Use an https address (api.url)."))
		sb.WriteString("\n\n")
	}

	if m.mfaMode {
		sb.WriteString(theme.Subtle.Render("Two-factor authentication required"))
		sb.WriteString("\n\n")
		sb.WriteString(fmt.Sprintf("Code or backup code: %s\n", m.otpInput.View()))
	} else {
		sb.WriteString(fmt.Sprintf("Email:    %s\n", m.emailInput.View()))
		sb.WriteString(fmt.Sprintf("Password: %s\n", m.passwordInput.View()))
	}

	if m.plainAsk {
		sb.WriteString("\n")
		sb.WriteString(theme.ErrorText.Render("Press enter again to send the password unencrypted."))
		sb.WriteString("\n")
	}
	if m.errorMsg != "" {
		sb.WriteString("\n")
		sb.WriteString(errorText(m.errorMsg, m.width))
		sb.WriteString("\n")
	}

	sb.WriteString("\n")
	switch {
	case m.busy:
		sb.WriteString(theme.Muted.Render("Signing in…  [ctrl+c] quit"))
	case m.mfaMode:
		sb.WriteString(theme.Muted.Render("[enter] verify  [esc] back  [ctrl+c] quit"))
	default:
		sb.WriteString(theme.Muted.Render("[tab] switch field  [enter] login  [ctrl+c] quit"))
	}

	return theme.Panel.Render(sb.String())
}

// Title returns the screen title.
func (m LoginModel) Title() string {
	return "Login"
}

// KeyHelp returns an empty slice; login bindings are shown inline.
func (m LoginModel) KeyHelp() []key.Binding {
	return []key.Binding{}
}

// loginResultMsg is an internal message carrying the login result.
type loginResultMsg struct {
	state       *auth.AuthState
	mfaRequired bool
	err         error
}
