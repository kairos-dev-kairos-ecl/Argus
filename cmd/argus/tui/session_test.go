package tui_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tui "github.com/argusxdr/argus/cmd/argus/tui"
	"github.com/argusxdr/argus/cmd/argus/tui/internal/fakeserver"
	"github.com/argusxdr/argus/cmd/argus/tui/safetext"
)

// terminal runs the application as Bubbletea does, without a screen.
type terminal struct {
	t    *testing.T
	m    tea.Model
	msgs chan tea.Msg
	quit bool
}

func open(t *testing.T, url string) *terminal {
	t.Helper()
	term := &terminal{t: t, m: tui.New(tui.Config{BaseURL: url}), msgs: make(chan tea.Msg, 1000)}
	term.run(term.m.Init())
	term.handle(tea.WindowSizeMsg{Width: 140, Height: 50})
	return term
}

func (term *terminal) run(cmd tea.Cmd) {
	if cmd != nil {
		go func() { term.msgs <- cmd() }()
	}
}

func (term *terminal) handle(msg tea.Msg) {
	switch msg := msg.(type) {
	case nil:
	case tea.BatchMsg:
		for _, cmd := range msg {
			term.run(cmd)
		}
	case tea.QuitMsg:
		term.quit = true
	default:
		var cmd tea.Cmd
		term.m, cmd = term.m.Update(msg)
		term.run(cmd)
	}
}

func (term *terminal) view() string { return stripANSI(term.m.View()) }

// until handles messages until done.
func (term *terminal) until(what string, done func() bool) {
	term.t.Helper()
	timeout := time.After(10 * time.Second)
	for !done() {
		select {
		case msg := <-term.msgs:
			term.handle(msg)
		case <-timeout:
			term.t.Fatalf("not reached: %s. The screen:\n%s", what, term.view())
		}
	}
}

func (term *terminal) see(text string) {
	term.t.Helper()
	term.until("see "+text, func() bool { return strings.Contains(term.view(), text) })
}

func (term *terminal) write(text string) {
	for _, r := range text {
		term.handle(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
}

func (term *terminal) press(key tea.KeyType) { term.handle(tea.KeyMsg{Type: key}) }

func (term *terminal) signIn() {
	term.t.Helper()
	term.write(fakeserver.Email)
	term.press(tea.KeyTab)
	term.write(fakeserver.Password)
	term.press(tea.KeyEnter)
	term.see("Live Signals")
}

const noSignals = `{"signals":[],"total_hint":0}`

func TestMFALogin(t *testing.T) {
	for name, code := range map[string]string{"code": fakeserver.Code, "backup code": fakeserver.BackupCode} {
		t.Run(name, func(t *testing.T) {
			s := fakeserver.New(t, fakeserver.Options{MFA: true, Answers: map[string]string{"GET /v1/signals": noSignals}})
			term := open(t, s.URL)
			term.write(fakeserver.Email)
			term.press(tea.KeyTab)
			term.write(fakeserver.Password)
			term.press(tea.KeyEnter)
			term.see("Two-factor")
			assert.False(t, s.HasSession())
			term.write(code)
			term.press(tea.KeyEnter)
			term.see("Live Signals")
			assert.True(t, s.HasSession())

			sent := s.Requests("POST /api/v1/auth/mfa/challenge")
			require.Len(t, sent, 1)
			var body map[string]string
			require.NoError(t, json.Unmarshal([]byte(sent[0].Body), &body))
			assert.Equal(t, fakeserver.MFAToken, body["mfa_token"])
		})
	}
}

// The screens send the access token of the login, and know the role from it.
func TestScreensAreSignedIn(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{
		"GET /v1/signals":    noSignals,
		"GET /api/v1/users":  `{"users":[{"id":"u1","email":"alice@example.com","role":"analyst","status":"active"}],"total":1}`,
		"GET /api/v1/alerts": `{"alerts":[{"id":"a1","title":"Prompt injection","app_id":"shop","severity":5,"status":"open"}],"count":1}`,
		"GET /api/v1/rules":  `{"rules":[{"id":"r1","name":"Rate spike","config":{"name":"Rate spike"}}]}`,
		"GET /api/v1/audit":  `{"entries":[{"id":"e1","action":"user.create","actor_email":null,"actor_id":"0197aaaa-1111"}]}`,
	}})
	term := open(t, s.URL)
	term.signIn()
	term.see("No signals")
	assert.Contains(t, term.view(), fakeserver.Email+"@admin")
	for key, text := range map[string]string{"3": "Prompt injection", "4": "Rate spike", "5": "alice@example.com", "6": "user.create"} {
		term.write(key)
		term.see(text)
	}
}

func TestRemovingAUser(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{
		Answers: map[string]string{
			"GET /v1/signals":   noSignals,
			"GET /api/v1/users": `{"users":[{"id":"u1","email":"alice@example.com","role":"analyst","status":"active"}],"total":1}`,
		},
		Statuses: map[string]int{"DELETE /api/v1/users/u1": http.StatusNoContent},
	})
	term := open(t, s.URL)
	term.signIn()
	term.write("5")
	term.see("alice@example.com")
	term.write("d")
	s.Set(func(o *fakeserver.Options) {
		o.Answers["GET /api/v1/users"] = `{"users":[{"id":"u1","email":"alice@example.com","role":"analyst","status":"deactivated"}],"total":1}`
	})
	term.write("y")
	term.see("deactivated")
	require.Len(t, s.Requests("DELETE /api/v1/users/u1"), 1)
}

// The server sends no mail, so only this shows the link. An address may have a q.
func TestInvite(t *testing.T) {
	const link = "http://argus.example/accept-invite?token=secret"
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{
		"GET /v1/signals":           noSignals,
		"GET /api/v1/users":         `{"users":[],"total":0}`,
		"POST /api/v1/users/invite": `{"invite_url":"` + link + `","token":"secret","expires_at":"2027-01-01T00:00:00Z"}`,
	}})
	term := open(t, s.URL)
	term.signIn()
	term.write("5")
	term.see("0 users")
	term.write("i")
	term.write("q1@example.com")
	term.press(tea.KeyTab)
	term.write("viewer")
	term.press(tea.KeyEnter)
	term.see(link)
	assert.JSONEq(t, `{"email":"q1@example.com","role":"viewer"}`, s.Requests("POST /api/v1/users/invite")[0].Body)
}

func TestAlertsAndRulesUseTheRoutesOfTheServer(t *testing.T) {
	const rule = `{"id":"r1","name":"Rate spike","tier":1,"enabled":true,"severity":4,"conditions":{"layer":"L6_SAFETY"},"action":{"title":"x"}}`
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{
		"GET /v1/signals":                    noSignals,
		"GET /api/v1/alerts":                 `{"alerts":[{"id":"a1","title":"Prompt injection","status":"open"}],"count":1}`,
		"POST /api/v1/alerts/a1/acknowledge": `{"status":"acknowledged"}`,
		"GET /api/v1/rules":                  `{"rules":[{"id":"r1","name":"Rate spike","enabled":true,"config":` + rule + `}]}`,
		"GET /api/v1/rules/r1":               rule,
		"PUT /api/v1/rules/r1":               rule,
	}})
	term := open(t, s.URL)
	term.signIn()
	term.write("3")
	term.see("Prompt injection")
	term.write("ay")
	term.see("No alerts")

	term.write("4")
	term.see("Rate spike")
	term.press(tea.KeyEnter)
	term.write("ty")
	term.see("disabled")
	sent := s.Requests("PUT /api/v1/rules/r1")
	require.Len(t, sent, 1)
	assert.JSONEq(t, strings.Replace(rule, `"enabled":true`, `"enabled":false`, 1), sent[0].Body, "the rest of the rule was lost")
}

func TestOpeningATrace(t *testing.T) {
	const trace = "0123456789abcdef0123456789abcdef"
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{
		"GET /v1/signals":             `{"signals":[{"signal_id":"s1","trace_id":"` + trace + `","layer":7,"category":"rag.query"}]}`,
		"GET /api/v1/traces/" + trace: `{"trace_id":"` + trace + `","spans":[{"signal_id":"s1","layer":"L7_RAG_RETRIEVAL","message":"first"}]}`,
	}})
	term := open(t, s.URL)
	term.signIn()
	term.see("rag.query")
	term.press(tea.KeyEnter)
	term.see("▶ [L7]")
}

// No text from the server reaches the terminal as it is, on any screen.
func TestServerTextCannotControlTheTerminal(t *testing.T) {
	const evil = `\u001b]0;owned\u0007\u001b]52;c;ZXZpbA==\u0007\u001b[2J\u009b2J\u202e\r\nx`
	entry := func(fields ...string) string {
		var b strings.Builder
		b.WriteString("{")
		for i, f := range fields {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(`"` + f + `":"` + evil + `"`)
		}
		return b.String()
	}
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{
		"GET /v1/signals":    `{"signals":[` + entry("signal_id", "trace_id", "category") + `,"source":{"app_id":"` + evil + `"}}]}`,
		"GET /api/v1/users":  `{"users":[` + entry("id", "email", "display_name", "role", "status") + `}]}`,
		"GET /api/v1/alerts": `{"alerts":[` + entry("id", "app_id", "title", "category", "status") + `}]}`,
		"GET /api/v1/rules":  `{"rules":[` + entry("id", "name", "description") + `,"config":{"name":"` + evil + "\u009b" + `"}}]}`,
		"GET /api/v1/audit": `{"entries":[` + entry("id", "action", "actor_id", "actor_email", "resource_type", "timestamp") + `},` +
			// Cut by bytes, the ě would leave a raw 0x9b, which some terminals obey
			`{"id":"e2","action":"x","timestamp":"2026-01-01ě0:00:00Zxx"},{"id":"e3","action":"y","timestamp":"2026-01-01T10:42:01Z"}]}`,
	}})
	var clean string
	require.NoError(t, json.Unmarshal([]byte(`"`+evil+`"`), &clean))
	clean = safetext.Line(clean)
	s.Set(func(o *fakeserver.Options) {
		o.TokenEmail = "\x1b]0;x\a"
		o.Answers["GET /api/v1/traces/"+clean] = `{"trace_id":"` + evil + `","spans":[` + entry("signal_id", "layer", "message") + `}]}`
	})
	term := open(t, s.URL)
	check := func(what string) {
		t.Helper()
		// The styles of the application itself are removed
		view := term.view()
		assert.True(t, utf8.ValidString(view), "%s: broken characters in %q", what, view)
		for _, r := range view {
			if r != '\n' && (r < 0x20 || r >= 0x7f && r < 0xa0 || r == 0x202e) {
				t.Errorf("%s: %U reaches the terminal in %q", what, r, view)
				return
			}
		}
		assert.True(t, strings.Contains(view, `\x1b`) || strings.Contains(view, `\u001b`), "%s: nothing shown", what)
	}
	term.signIn()
	term.see("1 signals")
	check("signals")
	assert.Contains(t, term.view(), `\x1b]0;x\x07@admin`, "the status bar")
	term.press(tea.KeyEnter)
	term.see("▶")
	term.press(tea.KeyEnter)
	term.see("▼")
	check("trace")
	for key, screen := range map[string][2]string{"3": {"1 open", "alerts"}, "4": {"1 rules", "rules"}, "5": {"1 users", "users"}, "6": {"3 entries", "audit"}} {
		term.write(key)
		term.see(screen[0])
		check(screen[1])
		if key == "6" {
			assert.Contains(t, term.view(), "10:42:01")
		}
	}
	term.write("4")
	term.see("1 rules")
	term.press(tea.KeyEnter)
	check("rule")
	s.Set(func(o *fakeserver.Options) {
		o.Statuses = map[string]int{"GET /api/v1/users": http.StatusConflict}
		var text string
		_ = json.Unmarshal([]byte(`"`+evil+`"`), &text)
		o.Answers["GET /api/v1/users"] = text
	})
	term.write("5r")
	term.see("Error:")
	check("error")

	s.Set(func(o *fakeserver.Options) { o.Role = "\x1b[2J\u009bx" })
	term = open(t, s.URL)
	term.signIn()
	check("role")
	assert.Contains(t, term.view(), `\x07@\x1b[2J\x9bx`, "the status bar")
}

func TestSessionThatEnds(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{"GET /v1/signals": noSignals}})
	term := open(t, s.URL)
	term.signIn()
	term.see("No signals")

	// The server has trouble: nobody is signed out
	s.ExpireAccess()
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		s.Set(func(o *fakeserver.Options) { o.Refresh = status })
		term.write("r")
		term.see("Error:")
		assert.Contains(t, term.view(), fakeserver.Email, status)
	}
	s.Set(func(o *fakeserver.Options) { o.Refresh = 0 })
	term.write("r")
	term.see("No signals")

	s.EndSession()
	term.write("r")
	term.see("Operator Login")
	assert.Contains(t, term.view(), "session has ended")
}

func TestSigningOut(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{"GET /v1/signals": noSignals}})
	term := open(t, s.URL)
	term.signIn()
	term.write("L")
	term.see("Operator Login")
	term.until("signed out", func() bool { return !s.HasSession() })

	// If it fails, the user is told and can try again
	term = open(t, s.URL)
	term.signIn()
	s.Set(func(o *fakeserver.Options) { o.Logout = http.StatusServiceUnavailable })
	term.write("L")
	term.see("Could not sign out")
	require.True(t, s.HasSession())
	s.Set(func(o *fakeserver.Options) { o.Logout = 0 })
	term.press(tea.KeyCtrlR)
	term.see("Signed out")
	assert.False(t, s.HasSession())
}

func TestPasswordOverPlainHTTP(t *testing.T) {
	term := open(t, "http://argus.invalid")
	require.Contains(t, term.view(), "not encrypted")
	term.write(fakeserver.Email)
	term.press(tea.KeyTab)
	term.write(fakeserver.Password)
	term.press(tea.KeyEnter)
	assert.Contains(t, term.view(), "again to send")
	assert.NotContains(t, term.view(), "Signing in")
	term.press(tea.KeyEnter)
	assert.Contains(t, term.view(), "Signing in")

	for _, url := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080", "https://argus.invalid"} {
		assert.NotContains(t, open(t, url).view(), "not encrypted", url)
	}
}

func TestLiveSignals(t *testing.T) {
	more := make(chan struct{})
	s := fakeserver.New(t, fakeserver.Options{
		Answers: map[string]string{
			"GET /v1/signals": `{"signals":[
				{"signal_id":"s2","trace_id":"trace-2","layer":7,"category":"second","timestamp":{"seconds":1700000002}},
				{"signal_id":"s1","trace_id":"trace-1","layer":7,"category":"first","timestamp":{"seconds":1700000001}}]}`,
			"GET /api/v1/traces/trace-1": `{"trace_id":"trace-1","spans":[{"signal_id":"s1","layer":"L7_RAG_RETRIEVAL","message":"first"}]}`,
			"GET /api/v1/alerts":         `{"alerts":[],"count":0}`,
		},
		Stream: func(conn *websocket.Conn, _ int) {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"ready"}`))
			<-more
			for _, text := range []string{
				`{"signal_id":"s3","trace_id":"trace-3","layer":7,"category":"third","timestamp":{"seconds":1700000003}}`,
				`{"signal_id":"s4","trace_id":"trace-4","layer":7,"category":"fourth","timestamp":{"seconds":1700000004}}`,
			} {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(text))
			}
			_, _, _ = conn.ReadMessage()
		},
	})
	term := open(t, s.URL)
	term.signIn()
	term.see("2 signals · live")
	term.press(tea.KeyDown) // to the first signal
	close(more)
	term.see("4 signals")
	view := term.view()
	assert.Less(t, strings.Index(view, "fourth"), strings.Index(view, "third"))

	// It is still selected, and other screens do not stop the stream
	term.press(tea.KeyEnter)
	term.see("▶ [L7]")
	assert.Len(t, s.Requests("GET /api/v1/traces/trace-1"), 1)
	term.write("1r")
	term.see("4 signals · live")
	assert.Len(t, s.Requests("GET /v1/signals/stream"), 1)
}

// An answer that comes after the logout is not for the next user.
func TestNextUserSeesNothingOfTheLast(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{
		"GET /v1/signals":   noSignals,
		"GET /api/v1/users": `{"users":[{"id":"u1","email":"alice@example.com","role":"analyst","status":"active"}],"total":1}`,
	}})
	term := open(t, s.URL)
	term.signIn()
	term.see("No signals")
	_, late := term.m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'5'}})
	var answers []tea.Msg
	for _, cmd := range late().(tea.BatchMsg) {
		answers = append(answers, cmd())
	}

	term.write("L")
	term.see("Signed out")
	s.Set(func(o *fakeserver.Options) {
		delete(o.Answers, "GET /api/v1/users") // would be the text of the error
		o.Statuses = map[string]int{"GET /api/v1/users": http.StatusServiceUnavailable}
	})
	term.signIn()
	for _, msg := range answers {
		term.handle(msg)
	}
	term.write("5")
	term.see("Error:")
	assert.Contains(t, term.view(), " 0 users")
}

// The program ends the session when it ends, however that happens.
func TestQuitting(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{"GET /v1/signals": noSignals}})
	require.NoError(t, open(t, s.URL).m.(*tui.AppModel).EndSession())
	assert.Empty(t, s.Requests("POST /api/v1/auth/logout"), "nobody was signed in")

	term := open(t, s.URL)
	term.signIn()
	term.write("qy")
	term.until("quit", func() bool { return term.quit })
	s.Set(func(o *fakeserver.Options) { o.Logout = http.StatusServiceUnavailable })
	app := term.m.(*tui.AppModel)
	require.Error(t, app.EndSession())
	require.True(t, s.HasSession())
	s.Set(func(o *fakeserver.Options) { o.Logout = 0 })
	require.NoError(t, app.EndSession())
	assert.False(t, s.HasSession())
}
