package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	v1 "github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/ingest"
	"github.com/argusxdr/argus/internal/metrics"
	httpserver "github.com/argusxdr/argus/internal/server"
)

type anySession struct{}

func (anySession) Check(context.Context, string, string, string) error { return nil }

// oneKey is an auth.ApiKeyStore that finds a key with the scope whatever is sent.
type oneKey struct {
	auth.ApiKeyStore
	scope string
}

func (k oneKey) GetByHash(_ context.Context, hash string) (*auth.APIKey, error) {
	if k.scope == "" {
		return nil, nil
	}
	// The same key each time: limits go by its ID
	return &auth.APIKey{ID: uuid.NewSHA1(uuid.Nil, []byte(hash)), AppID: "app", KeyPrefix: "k", Scopes: []string{k.scope}}, nil
}

func (oneKey) TouchLastUsed(context.Context, uuid.UUID, time.Time) error { return nil }

// newStream returns the stream handler as the API command makes it.
func newStream(b *ingest.SignalBroadcaster, tokens *auth.TokenManager) *ingest.WebSocketHandler {
	return ingest.NewWebSocketHandler(context.Background(), b,
		ingest.StreamConfig{Tokens: tokens, Sessions: anySession{}}, nil)
}

func bearer(t *testing.T, tokens *auth.TokenManager, role string) map[string]string {
	t.Helper()
	token, err := tokens.IssueAccessToken(uuid.New(), "u@example.com", "U", role, nil, "s1")
	require.NoError(t, err)
	return map[string]string{"Authorization": "Bearer " + token}
}

// routes are all routes of the server, with nothing behind them.
func routes(t *testing.T, scope string) (*httpserver.Router, *auth.TokenManager) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tokens := auth.NewTokenManager(auth.TokenConfig{PrivateKey: key, PublicKey: &key.PublicKey})
	return newRouter(httpserver.Config{Tokens: tokens, Sessions: anySession{}, APIKeys: oneKey{scope: scope}},
		ingest.NewQueryHandler(nil, nil, nil), newStream(ingest.NewSignalBroadcaster(), tokens),
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) },
		httpserver.NewHealth(nil, zap.NewNop()), dashboard(t)), tokens
}

const page = "<!doctype html><title>Argus</title>"

// dashboard stands in for the built one, which a fresh clone does not have.
func dashboard(t *testing.T) *httpserver.Dashboard {
	t.Helper()
	d, err := httpserver.NewDashboard(fstest.MapFS{"index.html": {Data: []byte(page)}})
	require.NoError(t, err)
	return d
}

// publicRoutes is the list in the specification, section 1.
var publicRoutes = []string{
	"GET /*", // the dashboard, see TestRoutes_WhatIsNotThere
	"HEAD /*",
	"GET /health",
	"GET /api/v1/setup/status",
	"POST /api/v1/auth/setup",
	"POST /api/v1/auth/login",
	"POST /api/v1/auth/refresh",
	"POST /api/v1/auth/logout",
	"POST /api/v1/auth/mfa/challenge",
	"GET /api/v1/auth/csrf-token",
	"GET /api/v1/invite/{token}",
	"POST /api/v1/invite/{token}/accept",
}

// ownAuthentication are the routes that the router leaves to their handlers. Each
// needs a test of its own: for the stream, TestStream_NothingWithoutCredentials.
var ownAuthentication = []string{"GET /v1/signals/stream"}

var pathParam = regexp.MustCompile(`\{[^}]*\}`)

// call sends a request for a route, with what CSRF checks ask for.
func call(h http.Handler, route httpserver.Route, headers map[string]string) int {
	req := httptest.NewRequest(route.Method, pathParam.ReplaceAllString(route.Pattern, uuid.NewString()), strings.NewReader("{"))
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "csrf"})
	req.Header.Set("X-CSRF-Token", "csrf")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code
}

func TestRoutes_NothingIsOpenBeyondTheList(t *testing.T) {
	router, _ := routes(t, "")
	h, err := router.Build()
	require.NoError(t, err)

	var public, own []string
	for _, r := range router.Routes() {
		name := r.Method + " " + r.Pattern
		if r.Access == httpserver.Public() {
			public = append(public, name)
			continue
		}
		if r.Access == httpserver.HandlerAuthenticates() {
			own = append(own, name)
			continue
		}
		assert.Equal(t, http.StatusUnauthorized, call(h, r, nil), name)
		assert.Equal(t, http.StatusUnauthorized, call(h, r, map[string]string{"Authorization": "Bearer nonsense"}), name)
		assert.Equal(t, http.StatusUnauthorized, call(h, r, map[string]string{"X-Argus-API-Key": "nonsense"}), name)
	}
	assert.ElementsMatch(t, publicRoutes, public)
	assert.ElementsMatch(t, ownAuthentication, own)
}

// everybody, analysts and admins are who may call the routes that need a login.
func TestRoutes_Roles(t *testing.T) {
	everybody := []string{auth.RoleViewer, auth.RoleAnalyst, auth.RoleAdmin}
	analysts := everybody[1:]
	admins := everybody[2:]
	want := map[string][]string{
		"GET /v1/signals": everybody, "GET /v1/schema/signals": everybody, "GET /api/v1/overview": everybody,
		"GET /api/v1/layers/status": everybody, "GET /api/v1/traces/{traceId}": everybody, "POST /api/v1/query": analysts,
		"GET /api/v1/health/details": everybody,

		"GET /api/v1/rules": everybody, "GET /api/v1/rules/{id}": everybody, "POST /api/v1/rules/validate": everybody,
		"POST /api/v1/rules/test": everybody, "POST /api/v1/rules": admins, "PUT /api/v1/rules/{id}": admins,
		"DELETE /api/v1/rules/{id}": admins,

		"GET /api/v1/alerts": everybody, "GET /api/v1/alerts/{id}": everybody, "POST /api/v1/alerts/{id}/acknowledge": analysts,
		"GET /api/v1/incidents": everybody, "GET /api/v1/incidents/{id}": everybody,
		"POST /api/v1/incidents/{id}/acknowledge": analysts, "POST /api/v1/incidents/{id}/resolve": analysts,

		"POST /api/v1/auth/password": everybody, "POST /api/v1/auth/mfa/enroll": everybody, "POST /api/v1/auth/mfa/verify": everybody,
		"POST /api/v1/auth/mfa/disable": everybody, "GET /api/v1/auth/sessions": everybody, "DELETE /api/v1/auth/sessions": everybody,
		"DELETE /api/v1/auth/sessions/{id}": everybody,

		"GET /api/v1/api-keys": everybody, "POST /api/v1/api-keys": analysts, "DELETE /api/v1/api-keys/{id}": everybody,

		"GET /api/v1/users": admins, "POST /api/v1/users": admins, "POST /api/v1/users/invite": admins,
		"PATCH /api/v1/users/{id}": admins, "DELETE /api/v1/users/{id}": admins,
		"GET /api/v1/apps": admins, "POST /api/v1/apps": admins, "GET /api/v1/apps/{id}/key": admins,
		"POST /api/v1/apps/{id}/key/rotate": admins, "GET /api/v1/audit": admins,
	}
	router, tokens := routes(t, "")
	h, err := router.Build()
	require.NoError(t, err)

	for _, r := range router.Routes() {
		name := r.Method + " " + r.Pattern
		if r.Access == httpserver.Public() || r.Access == httpserver.HandlerAuthenticates() ||
			r.Access == httpserver.APIKey("signals:write") {
			continue
		}
		allowed, listed := want[name]
		delete(want, name)
		if !assert.True(t, listed, "%s is not in the test", name) {
			continue
		}
		for _, role := range everybody {
			token, err := tokens.IssueAccessToken(uuid.New(), "u@example.com", "U", role,
				auth.NewPermissionChecker().GetPermissionsForRole(role), "s1")
			require.NoError(t, err)
			code := call(h, r, map[string]string{"Authorization": "Bearer " + token})
			assert.NotEqual(t, http.StatusUnauthorized, code, "%s as %s", name, role)
			assert.Equal(t, !slices.Contains(allowed, role), code == http.StatusForbidden, "%s as %s: %d", name, role, code)
		}
	}
	assert.Empty(t, want, "in the test, but not in the server")
}

func TestRoutes_APIKeys(t *testing.T) {
	open := map[string][]string{
		"signals:write": {"POST /v1/signals"},
		"signals:read":  {"GET /v1/signals", "GET /v1/schema/signals"},
	}
	for scope, want := range open {
		router, tokens := routes(t, scope)
		h, err := router.Build()
		require.NoError(t, err)
		var got []string
		for _, r := range router.Routes() {
			if r.Access == httpserver.Public() || r.Access == httpserver.HandlerAuthenticates() {
				continue
			}
			if code := call(h, r, map[string]string{"X-Argus-API-Key": "key"}); code != http.StatusUnauthorized && code != http.StatusForbidden {
				got = append(got, r.Method+" "+r.Pattern)
			}
		}
		assert.ElementsMatch(t, want, got, scope)

		// A login does not make up for a key without the scope
		if scope == "signals:write" {
			token, err := tokens.IssueAccessToken(uuid.New(), "u@example.com", "U", auth.RoleAdmin,
				auth.NewPermissionChecker().GetPermissionsForRole(auth.RoleAdmin), "s1")
			require.NoError(t, err)
			read := httpserver.Route{Method: "GET", Pattern: "/v1/signals"}
			assert.Equal(t, http.StatusForbidden, call(h, read, map[string]string{"X-Argus-API-Key": "key", "Authorization": "Bearer " + token}))
		}
	}
}

func TestRoutes_WhatIsNotThere(t *testing.T) {
	router, _ := routes(t, "")
	h, err := router.Build()
	require.NoError(t, err)
	for request, want := range map[string]int{
		"GET /api": 404, "GET /api/": 404, "GET /api/v1/unknown": 404, "GET /v1/unknown": 404, "GET /v1": 404,
		"POST /api/v1/setup": 404, "GET /metrics": 404, "GET /metrics/ingest": 404, "GET /debug/pprof/": 404, "POST /": 404,
		// Only as they are written
		"GET /api/v1/rules/": 404, "GET /API/v1/rules": 404, "GET //api/v1/rules": 404, "GET /api/v1/auth/login/../sessions": 404,
		"GET /api/v1/auth/refresh/../sessions": 404, "GET /api/v1/invite/../rules": 404, "GET /api/v1/invite/x/y": 404,
		"GET /api/v1/invite/..%2frules": 200, // {"valid": false}, as for every token without a database
		// The dashboard
		"GET /": 200, "GET /login": 200, "HEAD /": 200, "POST /login": 404,
		// Another method
		"HEAD /health": 405, "OPTIONS /health": 405, "OPTIONS /api/v1/rules": 405, "PUT /v1/signals": 405, "GET /api/v1/auth/login": 405,
		"TRACE /api/v1/rules": 405,
	} {
		method, path, _ := strings.Cut(request, " ")
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/", nil)
		req.URL.Path, req.URL.RawPath = path, ""
		if u, err := req.URL.Parse(path); err == nil && strings.Contains(path, "%") {
			req.URL = u
		}
		h.ServeHTTP(w, req)
		assert.Equal(t, want, w.Code, request)
		assert.Equal(t, request == "GET /" || request == "GET /login", strings.Contains(w.Body.String(), page), request)
		switch {
		case method == "HEAD":
		case want == http.StatusNotFound:
			assert.JSONEq(t, `{"error":"not found"}`, w.Body.String(), request)
		case want == http.StatusMethodNotAllowed:
			assert.JSONEq(t, `{"error":"method not allowed"}`, w.Body.String(), request)
			assert.NotEmpty(t, w.Header().Values("Allow"), request)
		}
	}
}

// The list of permissions in a token can be older than the server.
func TestRoutes_TheRoleCounts(t *testing.T) {
	router, tokens := routes(t, "")
	h, err := router.Build()
	require.NoError(t, err)
	get := func(path, role string, permissions ...string) int {
		token, err := tokens.IssueAccessToken(uuid.New(), "u@example.com", "U", role, permissions, "s1")
		require.NoError(t, err)
		return call(h, httpserver.Route{Method: "GET", Pattern: path}, map[string]string{"Authorization": "Bearer " + token})
	}
	assert.Equal(t, http.StatusForbidden, get("/api/v1/audit", auth.RoleAnalyst, auth.PermAuditRead))
	assert.Equal(t, http.StatusForbidden, get("/api/v1/users", "nobody", auth.PermUsersRead))
	assert.NotEqual(t, http.StatusForbidden, get("/api/v1/apps", auth.RoleAdmin))
}

// withoutCSRF are the routes that change something and work without a CSRF token
// although they need no access token. That a page of another site cannot call them
// is up to the cross-origin check alone.
var withoutCSRF = []string{
	"POST /api/v1/auth/refresh", // by design, see "Excluded routes" in CLAUDE.md
	// What lets the caller in is the token in the path, which no browser adds by
	// itself, and the cookies of the caller are not read
	"POST /api/v1/invite/{token}/accept",
}

func TestRoutes_CSRF(t *testing.T) {
	router, tokens := routes(t, "")
	h, err := router.Build()
	require.NoError(t, err)
	exceptions := slices.Clone(withoutCSRF)
	checked := 0
	for _, r := range router.Routes() {
		name := r.Method + " " + r.Pattern
		// Others need a header that another site cannot send
		if r.Method == "GET" || r.Method == "HEAD" || !strings.HasPrefix(r.Pattern, "/api/v1/auth/") && r.Access != httpserver.Public() {
			continue
		}
		if i := slices.Index(exceptions, name); i >= 0 {
			exceptions = slices.Delete(exceptions, i, i+1)
			continue
		}
		checked++
		headers := bearer(t, tokens, auth.RoleAdmin)
		assert.NotContains(t, []int{http.StatusForbidden, http.StatusUnauthorized}, call(h, r, headers), "%s with the token", name)
		for _, wrong := range []string{"", "another"} {
			headers["X-CSRF-Token"] = wrong
			assert.Equal(t, http.StatusForbidden, call(h, r, headers), "%s with the token %q", name, wrong)
		}
	}
	assert.Empty(t, exceptions, "exceptions for routes that do not exist")
	assert.NotZero(t, checked)
}

func TestRoutes_LimitsPerUser(t *testing.T) {
	router, tokens := routes(t, "")
	h, err := router.Build()
	require.NoError(t, err)
	one, other := bearer(t, tokens, auth.RoleAdmin), bearer(t, tokens, auth.RoleAdmin)
	for _, r := range []httpserver.Route{{Method: "POST", Pattern: "/api/v1/query"}, {Method: "GET", Pattern: "/api/v1/overview"}} {
		for i := range 60 {
			require.Equal(t, http.StatusServiceUnavailable, call(h, r, one), "%s, request %d", r.Pattern, i+1)
		}
		assert.Equal(t, http.StatusTooManyRequests, call(h, r, one), "%s, request 61", r.Pattern)
		assert.Equal(t, http.StatusServiceUnavailable, call(h, r, other), "%s, another user", r.Pattern)
	}
}

func TestRoutes_LimitPerKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // the clock stands still, so nothing is refilled
		router, _ := routes(t, "signals:write")
		h, err := router.Build()
		require.NoError(t, err)
		post := func(key string) int {
			return call(h, httpserver.Route{Method: "POST", Pattern: "/v1/signals"}, map[string]string{"X-Argus-API-Key": key})
		}
		for i := range 100 {
			require.Equal(t, http.StatusCreated, post("one"), "request %d", i+1)
		}
		assert.Equal(t, http.StatusTooManyRequests, post("one"))
		assert.Equal(t, http.StatusCreated, post("another"))
	})
}

// live serves every route over real connections, and returns the address without
// the scheme.
func live(t *testing.T) (string, *ingest.SignalBroadcaster, *auth.TokenManager) {
	t.Helper()
	broadcaster := ingest.NewSignalBroadcaster()
	go broadcaster.Run(t.Context())
	m := metrics.NewIngest(prometheus.NewRegistry())
	receiver := ingest.NewHTTPReceiver(ingest.NewQueue(1000, m), m, broadcaster, zap.NewNop())
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tokens := auth.NewTokenManager(auth.TokenConfig{PrivateKey: key, PublicKey: &key.PublicKey})
	h, err := newRouter(httpserver.Config{Tokens: tokens, Sessions: anySession{}, APIKeys: oneKey{scope: "signals:write"}},
		ingest.NewQueryHandler(nil, nil, nil), newStream(broadcaster, tokens),
		receiver.HandlePostSignals, httpserver.NewHealth(nil, zap.NewNop()), dashboard(t)).Build()
	require.NoError(t, err)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), broadcaster, tokens
}

// messages returns what arrives on the connection.
func messages(conn *websocket.Conn) <-chan string {
	c := make(chan string, 1000)
	go func() {
		defer close(c)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			c <- string(data)
		}
	}()
	return c
}

// The router lets everybody through to the stream, so this is what keeps it closed.
// Whether the handshake is refused or the connection stays silent does not matter.
func TestStream_NothingWithoutCredentials(t *testing.T) {
	addr, broadcaster, _ := live(t)
	for name, header := range map[string]http.Header{
		"nothing":        {},
		"a browser":      {"Origin": {"http://" + addr}},
		"a wrong token":  {"Authorization": {"Bearer nonsense"}},
		"only a cookie":  {"Origin": {"http://" + addr}, "Cookie": {"refresh_token=x"}},
		"another scheme": {"Authorization": {"Basic YTpi"}},
	} {
		t.Run(name, func(t *testing.T) {
			conn, resp, err := websocket.DefaultDialer.Dial("ws://"+addr+"/v1/signals/stream", header)
			if err != nil {
				require.NotNil(t, resp, "%v", err)
				assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, resp.StatusCode)
				return
			}
			defer conn.Close()
			received := messages(conn)
			for range 20 {
				broadcaster.Publish(&v1.ArgusSignal{SignalId: "secret", TraceId: "t1"})
				select {
				case m, open := <-received:
					if open {
						t.Fatalf("received %s", m)
					}
					return // the server has closed the connection
				case <-time.After(25 * time.Millisecond):
				}
			}
		})
	}
}

// From a sender with a key to a viewer with a token.
func TestStream_DeliversSignals(t *testing.T) {
	addr, _, tokens := live(t)
	header := http.Header{}
	for name, value := range bearer(t, tokens, auth.RoleViewer) {
		header.Set(name, value)
	}
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/v1/signals/stream", header)
	require.NoError(t, err)
	defer conn.Close()
	received := messages(conn)
	for range 100 {
		req, err := http.NewRequest("POST", "http://"+addr+"/v1/signals", strings.NewReader(`{"signalId":"sent-1","traceId":"t1"}`))
		require.NoError(t, err)
		req.Header.Set("X-Argus-API-Key", "key")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		select {
		case m, open := <-received:
			require.True(t, open, "the connection was closed")
			if strings.Contains(m, "sent-1") {
				return
			}
		case <-time.After(50 * time.Millisecond): // the handler may not listen yet
		}
	}
	t.Fatal("the signal did not arrive")
}
