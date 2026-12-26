// Package fakeserver is a server for tests that answers as argus api does: the same
// routes, statuses, cookies and bodies, and nothing else. What it does not know gets
// the 404 or 405 of the real router.
package fakeserver

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
)

// What the server accepts.
const (
	Email      = "admin@example.com"
	Password   = "Correct-Horse-9-Battery"
	Code       = "123456"
	BackupCode = "AB12CD34"
	MFAToken   = "mfa-token"
)

// Request is one that the server has received.
type Request struct {
	Method, Path, Query, Body, Bearer string
}

// Server is the fake. Change its fields only with Set.
type Server struct {
	*httptest.Server
	mu sync.Mutex
	o  Options

	session  int // 0 without one
	access   int // number of the access token that is valid, 0 for none
	issued   int
	requests []Request
}

// Options say how the server behaves.
type Options struct {
	Role        string // admin by default
	MFA         bool
	SecureOnly  bool // cookies for https only, as with a https public_url
	LoginStatus int  // if not 0, the answer to login, refresh or logout
	Refresh     int
	Logout      int
	// Answers are bodies for "METHOD /path", with status 200
	Answers map[string]string
	// Statuses go before Answers
	Statuses map[string]int
	// HoldLogin holds back the answer to a login until it is closed
	HoldLogin chan struct{}
	// TokenEmail is the email in access tokens, if not Email
	TokenEmail string
	// Stream serves the live stream after its handshake. The number is of the access
	// token, or 0 if it is not valid
	Stream func(conn *websocket.Conn, token int)
}

// New starts a server that stops with the test.
func New(t *testing.T, o Options) *Server {
	t.Helper()
	if o.Role == "" {
		o.Role = "admin"
	}
	s := &Server{o: o}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Set changes how the server behaves.
func (s *Server) Set(change func(o *Options)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.o)
}

// ExpireAccess makes the access token invalid. It can be refreshed.
func (s *Server) ExpireAccess() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.access = 0
}

// EndSession makes the session invalid.
func (s *Server) EndSession() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.session, s.access = 0, 0
}

// HasSession reports whether somebody is signed in.
func (s *Server) HasSession() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session != 0
}

// Requests returns the requests for "METHOD /path".
func (s *Server) Requests(route string) (found []Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.requests {
		if r.Method+" "+r.Path == route {
			found = append(found, r)
		}
	}
	return found
}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, message string) {
	if status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "42")
	}
	answer(w, status, map[string]string{"error": message})
}

func (s *Server) token() string {
	claims, _ := json.Marshal(map[string]any{"email": cmp.Or(s.o.TokenEmail, Email), "role": s.o.Role, "n": s.issued})
	return "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"
}

func (s *Server) signIn(w http.ResponseWriter) {
	s.issued++
	s.access = s.issued
	http.SetCookie(w, &http.Cookie{Name: "refresh_token", Value: fmt.Sprintf("refresh-%d", s.issued),
		Path: "/", HttpOnly: true, Secure: s.o.SecureOnly})
	answer(w, http.StatusOK, map[string]any{"access_token": s.token(), "expires_in": 900, "token_type": "Bearer"})
}

func (s *Server) validAccess(token string) bool { return s.access != 0 && token == s.token() }

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.mu.Unlock()
		}
	}()

	var body strings.Builder
	_, _ = fmt.Fprint(&body, readAll(r))
	bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.requests = append(s.requests, Request{r.Method, r.URL.Path, r.URL.RawQuery, body.String(), bearer})
	var in map[string]any
	_ = json.Unmarshal([]byte(body.String()), &in)
	route := r.Method + " " + r.URL.Path

	if r.Method != http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/auth/") && route != "POST /api/v1/auth/refresh" {
		cookie, err := r.Cookie("csrf_token")
		if err != nil {
			fail(w, http.StatusForbidden, "missing csrf_token cookie")
			return
		}
		if r.Header.Get("X-CSRF-Token") != cookie.Value {
			fail(w, http.StatusForbidden, "missing X-CSRF-Token header")
			return
		}
	}
	refresh, _ := r.Cookie("refresh_token")
	hasRefresh := s.session != 0 && refresh != nil && refresh.Value == fmt.Sprintf("refresh-%d", s.issued)

	switch route {
	case "GET /api/v1/auth/csrf-token":
		if _, err := r.Cookie("csrf_token"); err != nil {
			http.SetCookie(w, &http.Cookie{Name: "csrf_token", Value: "csrf", Path: "/api/v1/auth", Secure: s.o.SecureOnly})
		}
		w.Header().Set("X-CSRF-Token", "csrf")
		answer(w, http.StatusOK, map[string]string{"csrf_token": "csrf"})
	case "POST /api/v1/auth/login":
		if hold := s.o.HoldLogin; hold != nil {
			s.mu.Unlock()
			<-hold
			s.mu.Lock()
		}
		switch {
		case s.o.LoginStatus != 0:
			fail(w, s.o.LoginStatus, "rate limit exceeded")
		case in["email"] != Email || in["password"] != Password:
			fail(w, http.StatusUnauthorized, "invalid credentials")
		case s.o.MFA:
			answer(w, http.StatusAccepted, map[string]any{"mfa_required": true, "mfa_token": MFAToken})
		default:
			s.session++
			s.signIn(w)
		}
	case "POST /api/v1/auth/mfa/challenge":
		switch {
		case in["mfa_token"] != MFAToken:
			fail(w, http.StatusUnauthorized, "invalid or expired MFA token")
		case in["code"] != Code && in["backup_code"] != BackupCode:
			fail(w, http.StatusUnauthorized, "invalid TOTP code or backup code")
		default:
			s.session++
			s.signIn(w)
		}
	case "POST /api/v1/auth/refresh":
		switch {
		case s.o.Refresh != 0:
			fail(w, s.o.Refresh, "refresh does not work")
		case !hasRefresh:
			// The real server also ends the session of a token that was used before
			fail(w, http.StatusUnauthorized, "invalid refresh token")
		default:
			s.signIn(w)
		}
	case "POST /api/v1/auth/logout":
		if s.o.Logout != 0 {
			fail(w, s.o.Logout, "service unavailable")
			return
		}
		if hasRefresh || s.validAccess(bearer) {
			s.session, s.access = 0, 0
		}
		http.SetCookie(w, &http.Cookie{Name: "refresh_token", Path: "/", MaxAge: -1})
		answer(w, http.StatusOK, map[string]string{"status": "logged out"})
	case "GET /v1/signals/stream":
		if r.Header.Get("Authorization") == "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		serve, token := s.o.Stream, 0
		if s.validAccess(bearer) {
			token = s.access
		}
		s.mu.Unlock()
		locked = false
		if serve == nil {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		serve(conn, token)
	default:
		text, known := s.o.Answers[route]
		status := s.o.Statuses[route]
		switch {
		case !known && status == 0:
			fail(w, http.StatusNotFound, "not found")
		case !s.validAccess(bearer):
			fail(w, http.StatusUnauthorized, "unauthorized")
		case status >= 400:
			fail(w, status, text)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(max(status, http.StatusOK))
			_, _ = w.Write([]byte(text))
		}
	}
}

func readAll(r *http.Request) string {
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := r.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return b.String()
		}
	}
}

// CloseStream ends a stream with a code and a reason, as the server does.
func CloseStream(conn *websocket.Conn, code int, reason string) {
	_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason))
}
