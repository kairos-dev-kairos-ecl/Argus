package ingest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/httpx"
	"github.com/argusxdr/argus/internal/metrics"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const patience = 10 * time.Second // for what must happen; reached only by a failing test

var streamTokens = sync.OnceValue(func() *auth.TokenManager {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return auth.NewTokenManager(auth.TokenConfig{PrivateKey: key, PublicKey: &key.PublicKey})
})

// streamSessions answers every session check with the same result.
type streamSessions struct {
	mu     sync.Mutex
	err    error
	checks int
}

func (s *streamSessions) Check(context.Context, string, string, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checks++
	return s.err
}

func (s *streamSessions) answer(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *streamSessions) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checks
}

// streamEnv is a server with one stream handler. Its intervals are long, except
// those that a test shortens before it starts the server.
type streamEnv struct {
	t        *testing.T
	b        *SignalBroadcaster
	h        *WebSocketHandler
	sessions *streamSessions
	srv      *httptest.Server
	stop     context.CancelFunc
	logs     *observer.ObservedLogs

	clientBuffer int // of new clients, which send a frame each time it is full
}

func newStreamEnv(t *testing.T, cfg StreamConfig, change func(*WebSocketHandler)) *streamEnv {
	return newStreamEnvWith(t, cfg, change, httptest.NewServer)
}

func newStreamEnvWith(t *testing.T, cfg StreamConfig, change func(*WebSocketHandler),
	serve func(http.Handler) *httptest.Server) *streamEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	core, logs := observer.New(zapcore.DebugLevel)
	e := &streamEnv{t: t, b: NewSignalBroadcaster(), sessions: &streamSessions{}, stop: cancel, logs: logs}
	go e.b.Run(ctx)
	cfg.Tokens, cfg.Sessions = streamTokens(), e.sessions
	e.h = NewWebSocketHandler(ctx, e.b, cfg, zap.New(core))
	e.h.authTimeout = patience
	if change != nil {
		change(e.h)
	}
	mux := chi.NewRouter()
	mux.Use(httpx.ClientIP([]string{"127.0.0.1"})) // so that X-Forwarded-For names the client
	e.h.RegisterRoutes(mux)
	e.srv = serve(mux)
	t.Cleanup(func() {
		cancel()
		e.srv.Close()
		// Nothing may be left of any connection
		if !assert.Eventually(t, func() bool { return !strings.Contains(goroutines(), "receiver_ws.go") }, patience, time.Millisecond) {
			t.Log(goroutines())
		}
		assert.Zero(t, e.b.SubscriberCount())
	})
	return e
}

func goroutines() string {
	var buf bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&buf, 1)
	return buf.String()
}

func accessToken(t *testing.T, role string, permissions ...string) string {
	t.Helper()
	token, err := streamTokens().IssueAccessToken(uuid.New(), "user@example.com", "User", role, permissions, uuid.NewString())
	require.NoError(t, err)
	return token
}

// dial connects with the server's own origin, unless the header has another. An
// Origin of "" sends none.
func (e *streamEnv) dial(header http.Header) (*websocket.Conn, *http.Response, error) {
	e.t.Helper()
	h := http.Header{"Origin": {e.srv.URL}}
	for k, v := range header {
		h[k] = v
	}
	if h.Get("Origin") == "" {
		h.Del("Origin")
	}
	d := websocket.Dialer{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, HandshakeTimeout: patience, WriteBufferSize: e.clientBuffer}
	conn, res, err := d.Dial("ws"+strings.TrimPrefix(e.srv.URL, "http")+"/v1/signals/stream", h)
	if err == nil {
		e.t.Cleanup(func() { _ = conn.Close() })
	}
	return conn, res, err
}

func (e *streamEnv) open(header http.Header) *websocket.Conn {
	e.t.Helper()
	conn, _, err := e.dial(header)
	require.NoError(e.t, err)
	return conn
}

func bearer(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }

func sendAuth(t *testing.T, conn *websocket.Conn, token string) {
	t.Helper()
	require.NoError(t, conn.WriteJSON(map[string]string{"type": "auth", "token": token}))
}

// ready authenticates with the first message and waits for the answer.
func (e *streamEnv) ready() *websocket.Conn {
	e.t.Helper()
	conn := e.open(nil)
	sendAuth(e.t, conn, accessToken(e.t, auth.RoleViewer))
	requireReady(e.t, conn)
	return conn
}

func requireReady(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	assert.Equal(t, `{"type":"ready"}`, readMessage(t, conn))
}

func readMessage(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(patience)))
	_, msg, err := conn.ReadMessage()
	require.NoError(t, err)
	return string(msg)
}

// requireClosed reads the end of the connection. Any message before it fails.
func requireClosed(t *testing.T, conn *websocket.Conn, code int) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(patience)))
	_, msg, err := conn.ReadMessage()
	require.Error(t, err, "got a message: %.200s", msg)
	require.True(t, websocket.IsCloseError(err, code), "want close code %d, got: %v", code, err)
}

func TestWebSocketHandler_ReceivesSignals(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, nil)
	conn := e.ready()
	// Everything published after "ready" arrives
	e.b.Publish(&v1.ArgusSignal{SignalId: "ws-test-001", TraceId: "trace-ws"})
	assert.Contains(t, readMessage(t, conn), "ws-test-001")
}

func TestWebSocketHandler_MultipleClients(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, nil)
	conns := []*websocket.Conn{e.ready(), e.ready()}
	e.b.Publish(&v1.ArgusSignal{SignalId: "multi-client-test"})
	for _, conn := range conns {
		assert.Contains(t, readMessage(t, conn), "multi-client-test")
	}
}

func TestStream_SendsNothingBeforeAuthentication(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) { h.pingInterval = 5 * time.Millisecond })
	conn := e.open(nil)
	pinged := false
	conn.SetPingHandler(func(string) error { pinged = true; return nil })
	e.b.Publish(&v1.ArgusSignal{SignalId: "early"})
	time.Sleep(50 * time.Millisecond)
	assert.Zero(t, e.b.SubscriberCount())

	sendAuth(t, conn, accessToken(t, auth.RoleViewer))
	requireReady(t, conn)
	assert.False(t, pinged)
	e.b.Publish(&v1.ArgusSignal{SignalId: "late"})
	assert.Contains(t, readMessage(t, conn), "late")
}

func TestStream_AuthorizationHeader(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, nil)
	for name, origin := range map[string]string{"terminal, no origin": "", "own origin": e.srv.URL} {
		t.Run(name, func(t *testing.T) {
			header := bearer(accessToken(t, auth.RoleViewer))
			header.Set("Origin", origin)
			conn := e.open(header)
			requireReady(t, conn)
			e.b.Publish(&v1.ArgusSignal{SignalId: "for-the-terminal"})
			assert.Contains(t, readMessage(t, conn), "for-the-terminal")
		})
	}
}

func TestStream_EveryRoleMayRead(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, nil)
	for role := range auth.PermissionMatrix {
		requireReady(t, e.open(bearer(accessToken(t, role))))
	}
}

// refusedTokens are not good for the stream, however they are sent.
func refusedTokens(t *testing.T) map[string]string {
	mfa, err := streamTokens().IssueMFAToken(&auth.User{ID: uuid.New()})
	require.NoError(t, err)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	foreign, err := auth.NewTokenManager(auth.TokenConfig{PrivateKey: key, PublicKey: &key.PublicKey}).
		IssueAccessToken(uuid.New(), "a@example.com", "A", auth.RoleAdmin, nil, "s")
	require.NoError(t, err)
	return map[string]string{
		"MFA token":     mfa,
		"refresh token": streamTokens().IssueRefreshToken(),
		"other key":     foreign,
		"empty":         "",
		// The role decides, not the list in the token
		"role without the right": accessToken(t, "nobody", auth.PermSignalsRead),
	}
}

func TestStream_RefusesTokens(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, nil)
	for name, token := range refusedTokens(t) {
		t.Run("message/"+name, func(t *testing.T) {
			conn := e.open(nil)
			sendAuth(t, conn, token)
			requireClosed(t, conn, websocket.ClosePolicyViolation)
		})
		t.Run("header/"+name, func(t *testing.T) {
			requireClosed(t, e.open(bearer(token)), websocket.ClosePolicyViolation)
		})
	}
	good := accessToken(t, auth.RoleAdmin)
	for _, header := range []string{good, "Basic " + good, "Token " + good, "Bearer" + good, "Basic dTpw"} {
		t.Run("header/"+header[:min(len(header), 9)], func(t *testing.T) {
			requireClosed(t, e.open(http.Header{"Authorization": {header}, "Origin": {""}}), websocket.ClosePolicyViolation)
		})
	}
	assert.Zero(t, e.sessions.count(), "sessions of refused tokens")
}

func TestStream_RefusesOtherFirstMessages(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, nil)
	good := accessToken(t, auth.RoleAdmin)
	for name, msg := range map[string]string{
		"not JSON":     good,
		"other type":   `{"type":"subscribe","token":"` + good + `"}`,
		"no type":      `{"token":"` + good + `"}`,
		"no token":     `{"type":"auth"}`,
		"two messages": `{"type":"auth","token":"` + good + `"}{}`,
		"null":         `null`,
		"empty":        ``,
	} {
		t.Run(name, func(t *testing.T) {
			conn := e.open(nil)
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(msg)))
			requireClosed(t, conn, websocket.ClosePolicyViolation)
		})
	}
	t.Run("binary", func(t *testing.T) {
		conn := e.open(nil)
		require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, []byte(`{"type":"auth","token":"`+good+`"}`)))
		requireClosed(t, conn, websocket.ClosePolicyViolation)
	})
}

func TestStream_RefusesEndedSession(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, nil)
	e.sessions.answer(auth.ErrSessionInvalid)
	token := accessToken(t, auth.RoleAdmin)
	conn := e.open(nil)
	sendAuth(t, conn, token)
	requireClosed(t, conn, websocket.ClosePolicyViolation)
	requireClosed(t, e.open(bearer(token)), websocket.ClosePolicyViolation)
}

// A session that cannot be checked does not open a stream. The code differs, so
// that a client tries again and does not sign the user out.
func TestStream_RefusesWhenSessionsCannotBeChecked(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, nil)
	e.sessions.answer(auth.ErrAuthUnavailable)
	conn := e.open(nil)
	sendAuth(t, conn, accessToken(t, auth.RoleAdmin))
	requireClosed(t, conn, websocket.CloseTryAgainLater)
}

func TestStream_AuthenticationTimeLimit(t *testing.T) {
	const limit = 200 * time.Millisecond
	short := func(h *WebSocketHandler) { h.authTimeout = limit }

	t.Run("silent client", func(t *testing.T) {
		e := newStreamEnv(t, StreamConfig{}, short)
		start := time.Now()
		requireClosed(t, e.open(nil), websocket.ClosePolicyViolation)
		assert.GreaterOrEqual(t, time.Since(start), limit-20*time.Millisecond)
	})

	// Neither pings nor pieces of a message give more time
	t.Run("busy client", func(t *testing.T) {
		e := newStreamEnv(t, StreamConfig{}, short)
		e.clientBuffer = 1
		start := time.Now()
		conn := e.open(nil)
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			w, err := conn.NextWriter(websocket.TextMessage)
			if err != nil {
				return
			}
			for {
				select {
				case <-done:
					return
				case <-time.After(5 * time.Millisecond):
				}
				if _, err := w.Write([]byte("  ")); err != nil {
					return
				}
				if conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)) != nil ||
					conn.WriteControl(websocket.PongMessage, nil, time.Now().Add(time.Second)) != nil {
					return
				}
			}
		})
		// The client may see a reset instead of the code, since it still sends
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(patience)))
		_, _, err := conn.ReadMessage()
		took := time.Since(start)
		close(done)
		wg.Wait()
		require.Error(t, err)
		var timeout net.Error
		require.False(t, errors.As(err, &timeout) && timeout.Timeout(), "still open: %v", err)
		assert.Less(t, took, patience/2, "it got more time")
	})
}

func TestStream_LimitsUnauthenticatedConnections(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) { h.pending = make(chan struct{}, 2) })
	first := e.open(nil)
	second := e.open(nil)
	_, res, err := e.dial(nil)
	require.ErrorIs(t, err, websocket.ErrBadHandshake)
	assert.Equal(t, http.StatusServiceUnavailable, res.StatusCode)

	// One that authenticates makes room, and one that leaves does
	sendAuth(t, first, accessToken(t, auth.RoleViewer))
	requireReady(t, first)
	require.NoError(t, second.Close())
	require.Eventually(t, func() bool { return len(e.h.pending) == 0 }, patience, time.Millisecond)
	e.ready()
	e.ready()
	e.ready()

	// The one that was refused does not count for its client either
	require.Eventually(t, func() bool {
		e.h.clients.mu.Lock()
		defer e.h.clients.mu.Unlock()
		return len(e.h.clients.n) == 0
	}, patience, time.Millisecond)
}

func from(address string) http.Header { return http.Header{"X-Forwarded-For": {address}} }

func TestStream_LimitsUnauthenticatedConnectionsPerClient(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) { h.clients.limit = 3 })
	var conns []*websocket.Conn
	for range 3 {
		conns = append(conns, e.open(from("192.0.2.1")))
	}
	for range 2 {
		_, res, err := e.dial(from("192.0.2.1"))
		require.ErrorIs(t, err, websocket.ErrBadHandshake)
		assert.Equal(t, http.StatusTooManyRequests, res.StatusCode)
	}
	// Another client is not affected
	other := e.open(from("192.0.2.2"))
	sendAuth(t, other, accessToken(t, auth.RoleAdmin))
	requireReady(t, other)

	// Authenticated streams do not count
	for _, conn := range conns {
		sendAuth(t, conn, accessToken(t, auth.RoleViewer))
		requireReady(t, conn)
	}
	e.open(from("192.0.2.1"))

	logged := e.logs.FilterMessageSnippet("server.trusted_proxies")
	require.Equal(t, 2, logged.Len())
	assert.Equal(t, "192.0.2.1", logged.All()[0].ContextMap()["address"])
}

func TestStream_LimitsStreamsPerSession(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) { h.streams.limit = 2 })
	token := bearer(accessToken(t, auth.RoleViewer))
	first, second := e.open(token), e.open(token)
	requireReady(t, first)
	requireReady(t, second)
	requireClosed(t, e.open(token), websocket.CloseTryAgainLater)
	e.ready() // another session

	require.NoError(t, first.Close())
	require.Eventually(t, func() bool { return e.b.SubscriberCount() == 2 }, patience, time.Millisecond)
	require.Eventually(t, func() bool {
		conn := e.open(token)
		_ = conn.SetReadDeadline(time.Now().Add(patience))
		_, _, err := conn.ReadMessage()
		return err == nil
	}, patience, 10*time.Millisecond)
}

func TestStream_Origins(t *testing.T) {
	const public = "https://argus.example.com"
	vite := []string{"http://localhost:5173"}
	for _, tt := range []struct {
		name    string
		cfg     StreamConfig
		tls     bool
		host    string // default: argus.lan:8080
		origins []string
		ok      bool
	}{
		{name: "own host", origins: []string{"http://argus.lan:8080"}, ok: true},
		{name: "own host over TLS", tls: true, origins: []string{"https://argus.lan:8080"}, ok: true},
		{name: "own host, default port", host: "argus.lan", origins: []string{"http://argus.lan"}, ok: true},
		{name: "own host, default port named", host: "argus.lan:80", origins: []string{"http://argus.lan"}, ok: true},
		{name: "own host, IPv6", host: "[::1]:8080", origins: []string{"http://[::1]:8080"}, ok: true},
		{name: "foreign", origins: []string{"http://evil.example"}},
		{name: "null", origins: []string{"null"}},
		{name: "empty", origins: []string{""}},
		{name: "none", origins: nil},
		{name: "other port", origins: []string{"http://argus.lan:8081"}},
		{name: "no port", origins: []string{"http://argus.lan"}},
		{name: "other scheme", origins: []string{"https://argus.lan:8080"}},
		{name: "http page, TLS server", tls: true, origins: []string{"http://argus.lan:8080"}},
		{name: "longer host", origins: []string{"http://argus.lan:8080.evil.example"}},
		{name: "subdomain", origins: []string{"http://x.argus.lan:8080"}},
		{name: "user info", origins: []string{"http://argus.lan:8080@evil.example"}},
		{name: "two origins", origins: []string{"http://argus.lan:8080", "http://evil.example"}},
		{name: "Vite without --dev", origins: vite},

		{name: "public_url", cfg: StreamConfig{PublicURL: public}, origins: []string{public}, ok: true},
		{name: "public_url as a person writes it", cfg: StreamConfig{PublicURL: "https://Argus.Example.com:443"},
			origins: []string{public}, ok: true},
		{name: "public_url, http page", cfg: StreamConfig{PublicURL: public}, origins: []string{"http://argus.example.com"}},
		{name: "public_url, foreign", cfg: StreamConfig{PublicURL: public}, origins: []string{"https://evil.example"}},
		// With DNS rebinding, the Host is a name of the attacker's choice
		{name: "public_url, rebound host", cfg: StreamConfig{PublicURL: public}, host: "evil.example:8080",
			origins: []string{"http://evil.example:8080"}},

		{name: "dev, Vite", cfg: StreamConfig{ExtraOrigins: vite}, origins: vite, ok: true},
		{name: "dev, own host", cfg: StreamConfig{ExtraOrigins: vite}, origins: []string{"http://argus.lan:8080"}, ok: true},
		{name: "dev, public_url", cfg: StreamConfig{PublicURL: public, ExtraOrigins: vite}, origins: vite, ok: true},
		{name: "dev, foreign", cfg: StreamConfig{ExtraOrigins: vite}, origins: []string{"http://localhost:5174"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.cfg.Tokens, tt.cfg.Sessions = streamTokens(), &streamSessions{}
			h := NewWebSocketHandler(context.Background(), NewSignalBroadcaster(), tt.cfg, nil)
			r := httptest.NewRequest(http.MethodGet, "/v1/signals/stream", nil)
			r.Host = "argus.lan:8080"
			if tt.host != "" {
				r.Host = tt.host
			}
			if tt.tls {
				r.TLS = &tls.ConnectionState{}
			}
			// No header may vouch for another origin
			r.Header.Set("X-Forwarded-Proto", "https")
			r.Header.Set("X-Forwarded-Host", "evil.example")
			if tt.origins != nil {
				r.Header["Origin"] = tt.origins
			}
			assert.Equal(t, tt.ok, h.originAllowed(r))

			// A token does not make a foreign page acceptable, only a missing origin
			r.Header.Set("Authorization", "Bearer x")
			assert.Equal(t, tt.ok || tt.origins == nil, h.originAllowed(r), "with an Authorization header")
		})
	}
}

func TestStream_RefusesOriginsAtTheHandshake(t *testing.T) {
	for name, serve := range map[string]func(http.Handler) *httptest.Server{"http": httptest.NewServer, "https": httptest.NewTLSServer} {
		t.Run(name, func(t *testing.T) {
			e := newStreamEnvWith(t, StreamConfig{}, nil, serve)
			for _, origin := range []string{"https://evil.example", "null", ""} {
				_, res, err := e.dial(http.Header{"Origin": {origin}})
				require.ErrorIs(t, err, websocket.ErrBadHandshake, origin)
				assert.Equal(t, http.StatusForbidden, res.StatusCode, origin)
			}
			e.ready()
		})
	}
}

func TestStream_EndsWithTheSession(t *testing.T) {
	const recheck = 20 * time.Millisecond
	e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) { h.recheckInterval = recheck })
	conn, header := e.ready(), e.open(bearer(accessToken(t, auth.RoleViewer)))
	requireReady(t, header)

	// It goes on while the session lives
	require.Eventually(t, func() bool { return e.sessions.count() > 6 }, patience, time.Millisecond)
	e.b.Publish(&v1.ArgusSignal{SignalId: "still-here"})
	assert.Contains(t, readMessage(t, conn), "still-here")
	assert.Contains(t, readMessage(t, header), "still-here")

	e.sessions.answer(auth.ErrSessionInvalid)
	requireClosed(t, conn, websocket.ClosePolicyViolation)
	requireClosed(t, header, websocket.ClosePolicyViolation)
}

// The token opens the stream. After that only the session counts: a client could
// not send a new token anyway.
func TestStream_OutlivesItsToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tm := auth.NewTokenManager(auth.TokenConfig{PrivateKey: key, PublicKey: &key.PublicKey, AccessTokenTTL: 2 * time.Second})
	e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) {
		h.tokens, h.recheckInterval = tm, 10*time.Millisecond
	})
	token, err := tm.IssueAccessToken(uuid.New(), "user@example.com", "User", auth.RoleViewer, nil, "session")
	require.NoError(t, err)
	conn := e.open(bearer(token))
	requireReady(t, conn)
	require.Eventually(t, func() bool { _, err := tm.VerifyAccessToken(token); return err != nil }, patience, 10*time.Millisecond)
	checks := e.sessions.count()
	require.Eventually(t, func() bool { return e.sessions.count() > checks+2 }, patience, time.Millisecond)
	e.b.Publish(&v1.ArgusSignal{SignalId: "after-expiry"})
	assert.Contains(t, readMessage(t, conn), "after-expiry")
}

// scriptedSessions returns one error after the other, and the last one for good.
type scriptedSessions struct {
	mu     sync.Mutex
	script []error
	checks atomic.Int32
}

func (s *scriptedSessions) Check(context.Context, string, string, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.checks.Add(1)
	err := s.script[0]
	if len(s.script) > 1 {
		s.script = s.script[1:]
	}
	return err
}

// The stream closes when no check has succeeded for verifyWithin.
func TestStream_LostDatabase(t *testing.T) {
	lost := fmt.Errorf("%w: connection refused", auth.ErrAuthUnavailable)
	open := func(t *testing.T, sessions auth.SessionValidator, recheck, within time.Duration) (*streamEnv, *websocket.Conn) {
		e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) {
			h.sessions, h.recheckInterval, h.retryInterval, h.verifyWithin = sessions, recheck, 5*time.Millisecond, within
		})
		return e, e.ready()
	}
	t.Run("a short loss does not end the stream", func(t *testing.T) {
		s := &scriptedSessions{script: []error{nil, lost, lost, lost, lost, lost, nil}}
		// Without earlier retries the second check would come too late
		e, conn := open(t, s, 600*time.Millisecond, time.Second)
		require.Eventually(t, func() bool { return s.checks.Load() >= 8 }, patience, time.Millisecond)
		e.b.Publish(&v1.ArgusSignal{SignalId: "survived"})
		assert.Contains(t, readMessage(t, conn), "survived")
	})
	t.Run("a long one does", func(t *testing.T) {
		start := time.Now()
		s := &scriptedSessions{script: []error{nil, lost}}
		_, conn := open(t, s, 5*time.Millisecond, 300*time.Millisecond)
		requireClosed(t, conn, websocket.CloseTryAgainLater)
		assert.GreaterOrEqual(t, time.Since(start), 300*time.Millisecond)
		assert.Greater(t, s.checks.Load(), int32(4))
	})
	t.Run("a session that ended meanwhile", func(t *testing.T) {
		_, conn := open(t, &scriptedSessions{script: []error{nil, lost, auth.ErrSessionInvalid}}, 5*time.Millisecond, patience)
		requireClosed(t, conn, websocket.ClosePolicyViolation)
	})
	t.Run("a check that hangs", func(t *testing.T) {
		_, conn := open(t, &hangingSessions{}, 5*time.Millisecond, 300*time.Millisecond)
		requireClosed(t, conn, websocket.CloseTryAgainLater)
	})
	t.Run("a client that does not read", func(t *testing.T) {
		e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) {
			h.sessions = &scriptedSessions{script: []error{nil, lost}}
			h.recheckInterval, h.retryInterval, h.verifyWithin = 5*time.Millisecond, 5*time.Millisecond, 500*time.Millisecond
			h.writeTimeout = time.Minute
		})
		e.ready()
		payload := strings.Repeat("x", 256<<10)
		require.Eventually(t, func() bool {
			e.b.Publish(&v1.ArgusSignal{TraceId: payload})
			return e.b.SubscriberCount() == 0
		}, patience, time.Millisecond)
	})
}

// timedSessions notes when a check read the session, which it takes a while to tell.
type timedSessions struct{ read time.Time }

func (s *timedSessions) Check(context.Context, string, string, string) error {
	s.read = time.Now()
	time.Sleep(20 * time.Millisecond)
	return nil
}

// A session can end right after a check read it, so the time counts from before.
func TestStream_TimeCountsFromTheStartOfTheCheck(t *testing.T) {
	s := &timedSessions{}
	h := NewWebSocketHandler(context.Background(), NewSignalBroadcaster(), StreamConfig{Tokens: streamTokens(), Sessions: s}, nil)
	h.recheckInterval = time.Millisecond

	claims, checked, err := h.authenticate(nil, "Bearer "+accessToken(t, auth.RoleViewer), time.Now().Add(patience))
	require.NoError(t, err)
	assert.False(t, checked.After(s.read), "first check")

	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err = h.watchSession(ctx, claims, func(checked time.Time) {
		assert.False(t, checked.After(s.read), "later check")
		calls++
		cancel()
	})
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, calls)
}

// A check that hangs must not hold back signals.
type hangingSessions struct{ calls atomic.Int32 }

func (s *hangingSessions) Check(ctx context.Context, _, _, _ string) error {
	if s.calls.Add(1) == 1 {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestStream_SlowSessionCheckDoesNotHoldBackSignals(t *testing.T) {
	s := &hangingSessions{}
	e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) {
		h.sessions, h.recheckInterval = s, time.Millisecond
	})
	conn := e.ready()
	require.Eventually(t, func() bool { return s.calls.Load() == 2 }, patience, time.Millisecond)
	e.b.Publish(&v1.ArgusSignal{SignalId: "during-the-check"})
	assert.Contains(t, readMessage(t, conn), "during-the-check")
}

func TestStream_MessageSizeLimit(t *testing.T) {
	requireEnded := func(t *testing.T, conn *websocket.Conn) {
		t.Helper()
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(patience)))
		_, msg, err := conn.ReadMessage()
		require.Error(t, err, "got %.100s", msg)
		var timeout net.Error
		require.False(t, errors.As(err, &timeout) && timeout.Timeout(), "still open")
	}
	padded := func(token string, size int) []byte {
		msg := `{"type":"auth","token":"` + token + `"}`
		return []byte(msg + strings.Repeat(" ", size-len(msg)))
	}
	e := newStreamEnv(t, StreamConfig{}, nil)
	token := accessToken(t, auth.RoleAdmin)

	t.Run("8 KB is allowed", func(t *testing.T) {
		conn := e.open(nil)
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, padded(token, 8<<10)))
		requireReady(t, conn)
	})
	t.Run("first message", func(t *testing.T) {
		conn := e.open(nil)
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, padded(token, 8<<10+1)))
		requireEnded(t, conn)
	})
	t.Run("later message", func(t *testing.T) {
		conn := e.ready()
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, bytes.Repeat([]byte("x"), 8<<10)))
		e.b.Publish(&v1.ArgusSignal{SignalId: "ignored-it"})
		assert.Contains(t, readMessage(t, conn), "ignored-it")
		_ = conn.WriteMessage(websocket.TextMessage, bytes.Repeat([]byte("x"), 8<<10+1))
		requireEnded(t, conn)
	})
}

func TestStream_SlowReaderIsDisconnected(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) { h.writeTimeout = time.Second })
	e.ready() // and never reads again
	fast := e.ready()
	require.Equal(t, 2, e.b.SubscriberCount())

	payload := strings.Repeat("x", 256<<10)
	deadline := time.Now().Add(patience)
	for i := 0; e.b.SubscriberCount() == 2; i++ {
		require.True(t, time.Now().Before(deadline), "the slow reader is still connected")
		id := fmt.Sprintf("signal-%d", i)
		e.b.Publish(&v1.ArgusSignal{SignalId: id, TraceId: payload})
		require.Contains(t, readMessage(t, fast), id+`"`) // each one, in order
	}
}

// One client's write does not end while the others go on. No clock is involved: if
// they waited for it, they would get nothing.
func TestStream_SlowReaderDelaysNobody(t *testing.T) {
	slow, open := &gate{}, &gate{}
	e := newStreamEnvWith(t, StreamConfig{}, func(h *WebSocketHandler) { h.writeTimeout = time.Minute }, gated(slow, open))
	e.ready()
	fast := e.ready()
	slow.Lock()
	defer slow.Unlock()
	for i := range 3 * subscriberBufferSize {
		id := fmt.Sprintf("signal-%d", i)
		e.b.Publish(&v1.ArgusSignal{SignalId: id})
		require.Contains(t, readMessage(t, fast), id+`"`)
	}
	assert.EqualValues(t, 1, slow.waiting.Load(), "the slow client's write was not held")
}

func TestStream_PingsAndDropsSilentClients(t *testing.T) {
	short := func(h *WebSocketHandler) { h.pingInterval, h.writeTimeout = 20*time.Millisecond, 100*time.Millisecond }
	t.Run("a client that answers stays", func(t *testing.T) {
		e := newStreamEnv(t, StreamConfig{}, short)
		conn := e.ready()
		var pings atomic.Int32
		answer := conn.PingHandler()
		conn.SetPingHandler(func(s string) error { pings.Add(1); return answer(s) })
		got := make(chan string, 1)
		go func() {
			_, msg, _ := conn.ReadMessage()
			got <- string(msg)
		}()
		// Longer than a silent client is kept
		require.Eventually(t, func() bool { return pings.Load() > 15 }, patience, time.Millisecond)
		e.b.Publish(&v1.ArgusSignal{SignalId: "alive"})
		assert.Contains(t, <-got, "alive")
	})
	t.Run("a client that does not is dropped", func(t *testing.T) {
		e := newStreamEnv(t, StreamConfig{}, short)
		e.ready() // and never reads, so it never answers
		require.Eventually(t, func() bool { return e.b.SubscriberCount() == 0 }, patience, time.Millisecond)
	})
}

func TestStream_NoticesThatTheClientLeft(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, nil)
	require.NoError(t, e.ready().Close())
	require.Eventually(t, func() bool { return e.b.SubscriberCount() == 0 }, patience, time.Millisecond)
}

// The cleanup of the environment also checks that no goroutine is left.
func TestStream_Shutdown(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) {
		h.pingInterval, h.recheckInterval = time.Millisecond, time.Millisecond
	})
	var conns []*websocket.Conn
	for range 10 {
		conn := e.ready()
		// An answer to a ping could meet a closed connection and hide the close code
		conn.SetPingHandler(func(string) error { return nil })
		conns = append(conns, conn)
	}
	waiting := e.open(nil) // not authenticated yet
	publishing := make(chan struct{})
	go func() {
		defer close(publishing)
		for range 200 {
			e.b.Publish(&v1.ArgusSignal{SignalId: "s"})
		}
	}()
	for _, conn := range conns[:3] {
		go conn.Close() // some leave at the same moment
	}
	e.stop()
	<-publishing
	for _, conn := range append(conns[3:], waiting) {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(patience)))
		var err error
		for err == nil {
			_, _, err = conn.ReadMessage()
		}
		assert.True(t, websocket.IsCloseError(err, websocket.CloseGoingAway), "%v", err)
	}
}

// An answer to a ping extends the time to read. One that comes just as the stream
// ends must not keep its goroutines, which the cleanup looks for.
func TestStream_EndsWhilePongsArrive(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) {
		h.pingInterval, h.writeTimeout = 50*time.Microsecond, time.Minute
	})
	var wg sync.WaitGroup
	for range 40 {
		conn := e.ready()
		_ = conn.SetReadDeadline(time.Time{})
		wg.Go(func() {
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		})
	}
	time.Sleep(20 * time.Millisecond)
	e.stop()
	wg.Wait()
}

// Stop tells the clients, and Wait returns when they have been told.
func TestStream_StopAndWait(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, nil)
	conns := []*websocket.Conn{e.ready(), e.ready(), e.open(nil)}
	e.h.Wait(20 * time.Millisecond) // not for ever
	e.h.Stop()
	e.h.Wait(patience)
	assert.Zero(t, e.b.SubscriberCount())
	for _, conn := range conns {
		requireClosed(t, conn, websocket.CloseGoingAway)
	}
	requireClosed(t, e.open(nil), websocket.CloseGoingAway)
}

// gate holds back what the server writes while it is locked.
type gate struct {
	sync.RWMutex
	waiting atomic.Int32
}

// gatedListener has a gate for each connection, in the order in which they come.
type gatedListener struct {
	net.Listener
	gates chan *gate
}

func (l gatedListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return gatedConn{conn, <-l.gates}, nil
}

func gated(gates ...*gate) func(http.Handler) *httptest.Server {
	c := make(chan *gate, len(gates))
	for _, g := range gates {
		c <- g
	}
	return func(h http.Handler) *httptest.Server {
		srv := httptest.NewUnstartedServer(h)
		srv.Listener = gatedListener{srv.Listener, c}
		srv.Start()
		return srv
	}
}

type gatedConn struct {
	net.Conn
	g *gate
}

func (c gatedConn) Write(b []byte) (int, error) {
	c.g.waiting.Add(1)
	c.g.RLock()
	defer c.g.RUnlock()
	c.g.waiting.Add(-1)
	return c.Conn.Write(b)
}

// Signals that wait behind a write must not follow it once the session has ended.
func TestStream_NoSignalAfterTheSessionEnded(t *testing.T) {
	for range 12 { // each time, an unchecked signal would be sent with a chance of 1/2
		g := &gate{}
		e := newStreamEnvWith(t, StreamConfig{}, func(h *WebSocketHandler) { h.recheckInterval = 5 * time.Millisecond }, gated(g))
		conn := e.ready()
		g.Lock()
		e.b.Publish(&v1.ArgusSignal{SignalId: "before"})
		require.Eventually(t, func() bool { return g.waiting.Load() == 1 }, patience, time.Millisecond)
		for range 5 {
			e.b.Publish(&v1.ArgusSignal{SignalId: "after"})
		}
		require.Eventually(t, func() bool { return len(e.b.publish) == 0 }, patience, time.Millisecond)
		e.sessions.answer(auth.ErrSessionInvalid)
		require.Eventually(t, func() bool { return !strings.Contains(goroutines(), "watchSession") }, patience, time.Millisecond)
		g.Unlock()
		assert.Contains(t, readMessage(t, conn), "before")
		requireClosed(t, conn, websocket.ClosePolicyViolation)
	}
}

func TestStream_Logs(t *testing.T) {
	reg := prometheus.NewRegistry()
	e := newStreamEnv(t, StreamConfig{Metrics: metrics.NewStream(reg)}, nil)
	const hint = "server.public_url"
	refused := func() int { return e.logs.FilterMessageSnippet(hint).FilterLevelExact(zapcore.WarnLevel).Len() }

	header := from("192.0.2.7")
	header.Set("Origin", "https://argus.example.com")
	_, _, err := e.dial(header)
	require.Error(t, err)
	require.Equal(t, 1, refused())
	line := e.logs.FilterMessageSnippet(hint).All()[0].ContextMap()
	assert.Equal(t, "192.0.2.7", line["address"])
	assert.Equal(t, "https://argus.example.com", line["origin"])

	// The hint would mislead for anything else
	header.Set("Origin", "")
	_, _, err = e.dial(header)
	require.Error(t, err)
	res, err := http.DefaultClient.Do(&http.Request{Method: http.MethodGet, URL: mustParse(e.srv.URL + "/v1/signals/stream"),
		Header: http.Header{"Origin": {e.srv.URL}}})
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	assert.Equal(t, http.StatusBadRequest, res.StatusCode)
	assert.Equal(t, 1, refused())

	bad := from("192.0.2.8")
	bad.Set("Authorization", "Bearer wrong")
	requireClosed(t, e.open(bad), websocket.ClosePolicyViolation)
	failed := e.logs.FilterMessageSnippet("authentication failed").FilterLevelExact(zapcore.WarnLevel)
	require.Equal(t, 1, failed.Len())
	assert.Equal(t, "192.0.2.8", failed.All()[0].ContextMap()["address"])

	// A flood does not fill the log, but what is left out is counted
	warnings := func() int { return e.logs.FilterLevelExact(zapcore.WarnLevel).Len() }
	dropped := func() int {
		families, err := reg.Gather()
		require.NoError(t, err)
		require.Len(t, families, 1)
		assert.Equal(t, "argus_stream_log_lines_dropped_total", families[0].GetName())
		return int(families[0].GetMetric()[0].GetCounter().GetValue())
	}
	assert.Zero(t, dropped())
	before := warnings()
	header.Set("Origin", "https://evil.example")
	for range 50 {
		_, _, _ = e.dial(header)
		requireClosed(t, e.open(bad), websocket.ClosePolicyViolation)
	}
	assert.LessOrEqual(t, warnings(), 40)
	assert.Equal(t, 100, warnings()-before+dropped())
}

func mustParse(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u
}

// The other tests shorten these, so nothing else would notice a change.
func TestNewWebSocketHandler_Defaults(t *testing.T) {
	h := NewWebSocketHandler(context.Background(), NewSignalBroadcaster(),
		StreamConfig{Tokens: streamTokens(), Sessions: &streamSessions{}}, nil)
	assert.Equal(t, 5*time.Second, h.authTimeout)
	assert.Equal(t, 5*time.Second, h.writeTimeout)
	assert.Equal(t, 30*time.Second, h.pingInterval)
	assert.Equal(t, 30*time.Second, h.verifyWithin)
	assert.Equal(t, 20*time.Second, h.recheckInterval)
	assert.Equal(t, 2*time.Second, h.retryInterval)
	assert.Equal(t, 8192, wsReadLimit)
	assert.Equal(t, 1000, cap(h.pending))
	assert.Equal(t, 20, h.clients.limit)
	assert.Equal(t, 10, h.streams.limit)
}

func TestStream_NeverLogsTheToken(t *testing.T) {
	e := newStreamEnv(t, StreamConfig{}, func(h *WebSocketHandler) { h.recheckInterval = 5 * time.Millisecond })
	good := accessToken(t, auth.RoleViewer)
	secrets := []string{good}
	sendAuth(t, e.open(nil), good)
	requireReady(t, e.open(bearer(good)))
	for _, bad := range refusedTokens(t) {
		if bad == "" {
			continue
		}
		secrets = append(secrets, bad)
		conn := e.open(nil)
		sendAuth(t, conn, bad)
		requireClosed(t, conn, websocket.ClosePolicyViolation)
		requireClosed(t, e.open(bearer(bad)), websocket.ClosePolicyViolation)
		conn = e.open(nil)
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(bad)))
		requireClosed(t, conn, websocket.ClosePolicyViolation)
	}
	foreign := bearer(good)
	foreign.Set("Origin", "https://evil.example")
	_, _, err := e.dial(foreign)
	require.Error(t, err)

	require.NotZero(t, e.logs.Len())
	for _, entry := range e.logs.All() {
		line := fmt.Sprint(entry.Message, entry.ContextMap())
		for _, secret := range secrets {
			for _, part := range strings.Split(secret, ".") {
				assert.NotContains(t, line, part)
			}
		}
	}
}

func TestNewWebSocketHandler_NeedsAuthentication(t *testing.T) {
	for _, cfg := range []StreamConfig{{}, {Tokens: streamTokens()}, {Sessions: &streamSessions{}}} {
		assert.Panics(t, func() { NewWebSocketHandler(context.Background(), NewSignalBroadcaster(), cfg, nil) })
	}
}
