package ingest

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/server"
	"github.com/argusxdr/argus/internal/storage"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type fakeQuery struct {
	id     string
	sql    string
	limit  int
	during func()
	result []json.RawMessage
	cut    bool
	err    error
}

func (f *fakeQuery) QueryLimit(_ context.Context, id, sql string, limit int) ([]json.RawMessage, bool, error) {
	if f.during != nil {
		f.during()
		return f.result, f.cut, f.err
	}
	f.id, f.sql, f.limit = id, sql, limit
	return f.result, f.cut, f.err
}

func newTokenManager(t *testing.T) *auth.TokenManager {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return auth.NewTokenManager(auth.TokenConfig{PrivateKey: key, PublicKey: &key.PublicKey})
}

// noKeys is an auth.ApiKeyStore without keys. Whatever else is called panics.
type noKeys struct{ auth.ApiKeyStore }

func (noKeys) GetByHash(context.Context, string) (*auth.APIKey, error) { return nil, nil }

// newRouter returns the routes of h as the API command serves them. What cfg does
// not have accepts every session and no API key.
func newRouter(t *testing.T, h *QueryHandler, cfg server.Config) http.Handler {
	t.Helper()
	if cfg.Tokens == nil {
		cfg.Tokens = newTokenManager(t)
	}
	if cfg.Sessions == nil {
		cfg.Sessions = anySession{}
	}
	if cfg.APIKeys == nil {
		cfg.APIKeys = noKeys{}
	}
	rt := server.New(cfg)
	h.RegisterRoutes(rt)
	handler, err := rt.Build()
	require.NoError(t, err)
	return handler
}

// newQueryRouter mounts h as newRouter does,
// and returns a function that calls it as a user of the given role.
func newQueryRouter(t *testing.T, h *QueryHandler) func(role, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	tm := newTokenManager(t)
	mux := newRouter(t, h, server.Config{Tokens: tm})

	return func(role, method, path string, body any) *httptest.ResponseRecorder {
		var token string
		if role != "" {
			var err error // callers may run at once
			token, err = tm.IssueAccessToken(uuid.New(), "u@example.com", "U", role,
				auth.NewPermissionChecker().GetPermissionsForRole(role), "s1")
			require.NoError(t, err)
		}
		if method == http.MethodPost {
			return postJSON(t, mux, path, token, body)
		}
		req := httptest.NewRequest(method, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}
}

func asUser(ctx context.Context, id uuid.UUID) context.Context {
	return auth.ContextWithClaims(ctx, &auth.Claims{UserID: id})
}

var selectOne = QueryRequest{SQL: "SELECT 1"}

func TestQueryAndOverview_Access(t *testing.T) {
	// 503 means the request got past the access checks
	call := newQueryRouter(t, NewQueryHandler(nil, nil, nil))
	for role, want := range map[string]struct{ query, overview int }{
		"":               {http.StatusUnauthorized, http.StatusUnauthorized},
		auth.RoleViewer:  {http.StatusForbidden, http.StatusServiceUnavailable},
		auth.RoleAnalyst: {http.StatusServiceUnavailable, http.StatusServiceUnavailable},
		auth.RoleAdmin:   {http.StatusServiceUnavailable, http.StatusServiceUnavailable},
	} {
		assert.Equal(t, want.query, call(role, "POST", "/api/v1/query", selectOne).Code, "query as %q", role)
		assert.Equal(t, want.overview, call(role, "GET", "/api/v1/overview", nil).Code, "overview as %q", role)
	}
}

func TestGetTrace_NoStorage(t *testing.T) {
	w := newQueryRouter(t, NewQueryHandler(nil, nil, nil))(auth.RoleViewer, "GET", "/api/v1/traces/trace-abc-123", nil)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.JSONEq(t, `{"error":"storage unavailable"}`, w.Body.String())
}

func TestPostQuery_NotConfigured(t *testing.T) {
	// A working main connection must not be used instead
	call := newQueryRouter(t, NewQueryHandler(&storage.ClickHouse{}, nil, nil))
	w := call(auth.RoleAdmin, "POST", "/api/v1/query", selectOne)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.JSONEq(t, `{"error":"query endpoint not configured"}`, w.Body.String())
}

func TestPostQuery_ErrorsHideDetail(t *testing.T) {
	detail := errors.New("code: 497, argus_query@10.0.0.7 lacks SELECT ON system.users")
	for _, tc := range []struct {
		err    error
		status int
		body   string
	}{
		{storage.ErrQueryRejected, http.StatusBadRequest, "query rejected"},
		{storage.ErrQueryNotSelect, http.StatusBadRequest, "only SELECT statements are allowed"},
		{storage.ErrQuerySettings, http.StatusBadRequest, "SETTINGS is not allowed"},
		{storage.ErrQueryType, http.StatusBadRequest, "a type must be a plain string, and not an AggregateFunction"},
		{storage.ErrQueryTotals, http.StatusBadRequest, "WITH TOTALS is not supported, use ROLLUP"},
		{storage.ErrQueryColumns, http.StatusBadRequest, "two columns have the same name, rename one with AS"},
		{storage.ErrQueryBusy, http.StatusServiceUnavailable, "too many queries are running, try again"},
		{&storage.FunctionNotAllowedError{Name: "file"}, http.StatusBadRequest, "function not allowed: file"},
		{storage.ErrQueryTooLarge, http.StatusBadRequest, "query returned too many rows or too much data"},
		{storage.ErrQueryMemory, http.StatusBadRequest, "query needs too much memory"},
		{storage.ErrQueryTimeout, http.StatusGatewayTimeout, "query timed out"},
		{storage.ErrQueryUnavailable, http.StatusServiceUnavailable, "query endpoint unavailable"},
		{errors.New("anything else"), http.StatusServiceUnavailable, "query endpoint unavailable"},
	} {
		h := NewQueryHandler(nil, nil, nil)
		h.query = &fakeQuery{err: fmt.Errorf("%w: %w", tc.err, detail)}
		w := newQueryRouter(t, h)(auth.RoleAdmin, "POST", "/api/v1/query", selectOne)
		assert.Equal(t, tc.status, w.Code, tc.body)
		assert.Equal(t, errors.Is(tc.err, storage.ErrQueryBusy), w.Header().Get("Retry-After") != "")
		assert.JSONEq(t, `{"error":"`+tc.body+`"}`, w.Body.String())
	}
}

func TestPostQuery_Result(t *testing.T) {
	fake := &fakeQuery{result: []json.RawMessage{[]byte(`{"n":1}`), []byte(`{"n":2}`)}}
	h := NewQueryHandler(nil, nil, nil)
	h.query = fake
	call := newQueryRouter(t, h)

	w := call(auth.RoleAnalyst, "POST", "/api/v1/query", QueryRequest{SQL: "SELECT 1 -- all", Limit: 5})
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"rows":[{"n":1},{"n":2}],"total":2`)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	assert.Equal(t, "SELECT 1 -- all", fake.sql, "sent as written")
	assert.Equal(t, 5, fake.limit)

	for _, tc := range []struct{ asked, want int }{{0, 1000}, {-1, 1000}, {5000, 5000}, {5001, 1000}} {
		call(auth.RoleAnalyst, "POST", "/api/v1/query", QueryRequest{SQL: "SELECT 1;", Limit: tc.asked})
		assert.Equal(t, tc.want, fake.limit, "limit %d", tc.asked)
	}
	call(auth.RoleAnalyst, "POST", "/api/v1/query", QueryRequest{SQL: "SELECT 1 limit 7", Limit: 5})
	assert.Zero(t, fake.limit, "the query has its own")

	assert.Contains(t, w.Body.String(), `"truncated":false`)
	fake.cut = true
	w = call(auth.RoleAnalyst, "POST", "/api/v1/query", selectOne)
	assert.Contains(t, w.Body.String(), `"total":2,"truncated":true,`)

	fake.result, fake.cut = nil, false
	w = call(auth.RoleAnalyst, "POST", "/api/v1/query", selectOne)
	assert.Contains(t, w.Body.String(), `{"rows":[],"total":0,`, "not null")
}

func TestPostQuery_BodyLimit(t *testing.T) {
	h := NewQueryHandler(nil, nil, nil)
	h.query = &fakeQuery{}
	w := newQueryRouter(t, h)(auth.RoleAdmin, "POST", "/api/v1/query",
		QueryRequest{SQL: "SELECT '" + strings.Repeat("x", maxQueryBody) + "'"})
	assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
}

func TestPostQuery_LogHasNoSQL(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	h := NewQueryHandler(nil, nil, zap.New(core))
	h.query = &fakeQuery{err: fmt.Errorf("%w: %w", storage.ErrQueryRejected,
		&clickhouse.Exception{Code: 47, Message: "unknown identifier in scope SELECT 'hunter2'"})}
	newQueryRouter(t, h)(auth.RoleAdmin, "POST", "/api/v1/query", QueryRequest{SQL: "SELECT 'hunter2'"})

	require.Equal(t, 1, logs.Len())
	fields := logs.All()[0].ContextMap()
	assert.NotContains(t, fmt.Sprint(fields), "hunter2")
	assert.EqualValues(t, 47, fields["clickhouse_code"])
	assert.EqualValues(t, len("SELECT 'hunter2'"), fields["sql_length"])
	assert.Len(t, fields["sql_hash"], 12)
	assert.NotEqual(t, uuid.Nil.String(), fields["user_id"])
	assert.NotEmpty(t, fields["user_id"])
}

// Every query leaves one line, whatever comes of it.
func TestPostQuery_LogsEveryQuery(t *testing.T) {
	for _, tc := range []struct {
		err    error
		result string
	}{
		{nil, "ok"},
		{storage.ErrQueryNotSelect, "rejected"},
		{&storage.FunctionNotAllowedError{Name: "hunter2"}, "rejected"},
		{storage.ErrQueryTimeout, "timed out"},
		{storage.ErrQueryBusy, "busy"},
		{storage.ErrQueryTooLarge, "too much data"},
		{storage.ErrQueryMemory, "too much data"},
		{storage.ErrQueryUnavailable, "unavailable"},
	} {
		core, logs := observer.New(zap.DebugLevel)
		h := NewQueryHandler(nil, nil, zap.New(core))
		fake := &fakeQuery{err: tc.err}
		if tc.err == nil {
			fake.result, fake.cut = []json.RawMessage{[]byte(`{"n":1}`)}, true
		}
		h.query = fake
		newQueryRouter(t, h)(auth.RoleAdmin, "POST", "/api/v1/query", QueryRequest{SQL: "SELECT 'hunter2'"})

		if !assert.Equal(t, 1, logs.Len(), tc.result) {
			continue
		}
		assert.Equal(t, zap.InfoLevel, logs.All()[0].Level)
		fields := logs.All()[0].ContextMap()
		assert.Equal(t, tc.result, fields["result"])
		assert.EqualValues(t, len(fake.result), fields["rows"])
		assert.Equal(t, fake.cut, fields["truncated"])
		assert.Equal(t, fake.id, fields["query_id"])
		assert.NotEmpty(t, fields["query_id"])
		assert.Contains(t, fields, "duration")
		assert.Contains(t, fields, "user_id")
		assert.Contains(t, fields, "sql_hash")
		assert.Contains(t, fields, "sql_length")
		assert.NotContains(t, fmt.Sprint(fields), "hunter2")
	}
}

func TestPostQuery_PanicFreesTheSlots(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	h := NewQueryHandler(nil, nil, zap.New(core))
	h.query = &fakeQuery{during: func() { panic("boom") }}
	user := uuid.New()
	for range maxConcurrentQueries + 1 {
		req := httptest.NewRequest("POST", "/api/v1/query", strings.NewReader(`{"sql":"SELECT 1"}`))
		ctx, cancel := context.WithTimeout(asUser(req.Context(), user), 10*time.Second)
		assert.PanicsWithValue(t, "boom", func() { h.handlePostQuery(httptest.NewRecorder(), req.WithContext(ctx)) })
		cancel()
	}
	assert.Equal(t, maxConcurrentQueries+1, logs.FilterField(zap.String("result", "panic")).Len())
}

func TestPostQuery_FewAtOnce(t *testing.T) {
	var running, most atomic.Int32
	h := NewQueryHandler(nil, nil, nil)
	h.query = &fakeQuery{during: func() {
		n := running.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
	}}
	call := newQueryRouter(t, h)

	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			assert.Equal(t, http.StatusOK, call(auth.RoleAdmin, "POST", "/api/v1/query", selectOne).Code)
		})
	}
	wg.Wait()
	assert.EqualValues(t, maxConcurrentQueries, most.Load())
}

func TestPostQuery_OneUserCannotHoldEverySlot(t *testing.T) {
	started, finish := make(chan struct{}, 10), make(chan struct{})
	h := NewQueryHandler(nil, nil, nil)
	h.query = &fakeQuery{during: func() {
		started <- struct{}{}
		<-finish
	}}
	send := func(user uuid.UUID) int {
		body := strings.NewReader(`{"sql":"SELECT 1"}`)
		req := httptest.NewRequest("POST", "/api/v1/query", body)
		w := httptest.NewRecorder()
		h.handlePostQuery(w, req.WithContext(asUser(req.Context(), user)))
		return w.Code
	}

	var wg sync.WaitGroup
	greedy := uuid.New()
	for range 6 {
		wg.Go(func() { assert.Equal(t, http.StatusOK, send(greedy)) })
	}
	for range maxUserQueries {
		<-started
	}
	select {
	case <-started:
		t.Error("one user runs more than their share")
	case <-time.After(50 * time.Millisecond):
	}

	wg.Go(func() { assert.Equal(t, http.StatusOK, send(uuid.New())) })
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Error("another user has to wait")
	}
	close(finish)
	wg.Wait()
}

// A user's slot stays taken while ClickHouse is busy with a query that Argus gave
// up on. Others are not held up.
func TestPostQuery_AbandonedQueriesKeepTheirSlot(t *testing.T) {
	const waits, runs = http.StatusServiceUnavailable, http.StatusGatewayTimeout
	greedy, other := uuid.New(), uuid.New()
	setup := func(running func(context.Context, string) (bool, error)) func(user uuid.UUID) int {
		h := NewQueryHandler(nil, nil, nil)
		h.query = &fakeQuery{err: &storage.AbandonedError{QueryID: "q", Err: storage.ErrQueryTimeout}}
		if running != nil {
			h.queryRunning = running
		}
		return func(user uuid.UUID) int {
			req := httptest.NewRequest("POST", "/api/v1/query", strings.NewReader(`{"sql":"SELECT 1"}`))
			w := httptest.NewRecorder()
			h.handlePostQuery(w, req.WithContext(asUser(req.Context(), user)))
			return w.Code
		}
	}

	t.Run("until the query ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var ended atomic.Bool
			send := setup(func(_ context.Context, id string) (bool, error) {
				assert.Equal(t, "q", id)
				return !ended.Load(), nil
			})
			assert.Equal(t, []int{runs, runs}, []int{send(greedy), send(greedy)})
			time.Sleep(10 * maxQueryUnknown)
			assert.Equal(t, waits, send(greedy))
			assert.Equal(t, runs, send(other))

			ended.Store(true)
			time.Sleep(2 * queryPollInterval)
			assert.Equal(t, runs, send(greedy))
			time.Sleep(2 * queryPollInterval) // the bubble must end empty
		})
	})

	// Also when there is no main connection to ask
	failing := func(context.Context, string) (bool, error) { return true, errors.New("down") }
	for name, running := range map[string]func(context.Context, string) (bool, error){"lookups fail": failing, "no connection": nil} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				send := setup(running)
				assert.Equal(t, []int{runs, runs}, []int{send(greedy), send(greedy)})
				time.Sleep(maxQueryUnknown / 2)
				assert.Equal(t, waits, send(greedy))
				time.Sleep(maxQueryUnknown / 2)
				assert.Equal(t, runs, send(greedy), "not forever")
				time.Sleep(2 * maxQueryUnknown)
			})
		})
	}
}
