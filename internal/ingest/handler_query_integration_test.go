//go:build integration

package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"testing"
	"time"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/storage"
	"github.com/argusxdr/argus/internal/testdb"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostQuery_RunsAsTheRestrictedUser(t *testing.T) {
	ctx := context.Background()
	ch, err := storage.NewClickHouse(ctx, testdb.Env(t, "ARGUS_TEST_CLICKHOUSE_DSN"), nil)
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	client, err := storage.NewQueryClient(testdb.Env(t, "ARGUS_TEST_CLICKHOUSE_QUERY_DSN"))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	h := NewQueryHandler(ch, nil, nil)
	h.SetQueryClient(client)
	call := newQueryRouter(t, h)

	w := call(auth.RoleAnalyst, "POST", "/api/v1/query", QueryRequest{SQL: "SELECT count() >= 0 AS c FROM signals"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"c":1`)

	for sql, reason := range map[string]string{
		"SELECT name FROM system.users":                                                        "query rejected", // only the main user may
		"SELECT * FROM file('/etc/passwd', LineAsString)":                                      "function not allowed: file",
		"SELECT count() AS c FROM remote('127.0.0.1:9000', system.one, 'argus', 'argus-test')": "function not allowed: remote",
		"SELECT 1 SETTINGS max_threads = 1":                                                    "SETTINGS is not allowed",
		"SHOW TABLES":                                                                          "only SELECT statements are allowed",
	} {
		w := call(auth.RoleAdmin, "POST", "/api/v1/query", QueryRequest{SQL: sql})
		assert.Equal(t, http.StatusBadRequest, w.Code, sql)
		assert.JSONEq(t, `{"error":"`+reason+`"}`, w.Body.String(), sql)
	}
}

func TestOverview(t *testing.T) {
	ctx := context.Background()
	ch, err := storage.NewClickHouse(ctx, testdb.ClickHouse(t), nil)
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	call := newQueryRouter(t, NewQueryHandler(ch, nil, nil))

	get := func() (got OverviewResponse) {
		t.Helper()
		w := call(auth.RoleViewer, "GET", "/api/v1/overview", nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		return got
	}

	assert.Equal(t, OverviewResponse{
		AppLayers: []AppLayerCount{}, SignalCounts: []CountPoint{}, Latency: []LatencyPoint{},
	}, get(), "no signals: empty lists, not null")

	// Every signal gets its own time, since the table drops duplicates, and all
	// those of one group fall in the same 5-minute bucket
	recent := time.Now().UTC().Truncate(5 * time.Minute).Add(-10 * time.Minute)
	insert := func(id int, app string, layer int, age time.Duration, duration any) {
		t.Helper()
		require.NoError(t, ch.Conn().Exec(ctx, `
			INSERT INTO signals (signal_id, app_id, layer, timestamp, duration_ms)
			SELECT toString(?), ?, ?, ?, ?`,
			id, app, layer, recent.Add(-age).Add(time.Duration(id)*time.Second), duration))
	}
	insert(1, "app-a", 5, 0, 40)
	insert(2, "app-a", 5, 0, 40)
	insert(3, "app-b", 7, 0, nil)
	insert(4, "app-b", 7, 80*time.Minute, 20) // the hour before
	insert(5, "app-c", 1, 5*time.Hour, 20)    // today, but too old for the charts
	insert(6, "app-d", 1, 50*time.Hour, 20)   // too old for everything

	got := get()
	assert.Equal(t, []AppLayerCount{{"app-a", 5, 2}, {"app-b", 7, 2}, {"app-c", 1, 1}}, got.AppLayers)
	assert.Equal(t, OverviewKPIs{LastHour: 3, PreviousHour: 1, Apps: 3}, got.KPIs)
	assert.Equal(t, &LayerCount{Layer: 5, Count: 2}, got.BusiestLayer)
	require.NotNil(t, got.P99)
	assert.Equal(t, 40.0, *got.P99)
	require.Len(t, got.SignalCounts, 2)
	assert.Equal(t, []uint64{1, 3}, []uint64{got.SignalCounts[0].Count, got.SignalCounts[1].Count})
	require.Len(t, got.Latency, 2)
	assert.Equal(t, 20.0, *got.Latency[0].P99)
	assert.Equal(t, 40.0, *got.Latency[1].P99)

	// JSON has no infinity
	insert(7, "app-a", 5, 0, math.Inf(1))
	assert.Nil(t, get().P99)
}

// ClickHouse does not stop these when Argus gives up. Each takes some seconds.
func TestPostQuery_OneUserCannotBlockOthers(t *testing.T) {
	ctx := context.Background()
	ch, err := storage.NewClickHouse(ctx, testdb.Env(t, "ARGUS_TEST_CLICKHOUSE_DSN"), nil)
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	dsn := testdb.QueryUser(t, testdb.Env(t, "ARGUS_TEST_CLICKHOUSE_DSN"))
	client, err := storage.NewQueryClient(dsn)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	own, err := url.Parse(dsn)
	require.NoError(t, err)
	h := NewQueryHandler(ch, nil, nil)
	h.SetQueryClient(client)

	send := func(user uuid.UUID, sql string, patience time.Duration) int {
		body, err := json.Marshal(QueryRequest{SQL: sql})
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(asUser(ctx, user), patience)
		defer cancel()
		w := httptest.NewRecorder()
		h.handlePostQuery(w, httptest.NewRequest("POST", "/api/v1/query", bytes.NewReader(body)).WithContext(ctx))
		return w.Code
	}
	running := func() (n uint64) {
		require.NoError(t, ch.Conn().QueryRow(ctx, `SELECT count() FROM system.processes WHERE user = $1`, own.User.Username()).Scan(&n))
		return n
	}

	const slow = `SELECT max(position(arrayStringConcat(arrayWithConstant(200000, 'a')), concat(arrayStringConcat(arrayWithConstant(100000, 'a')), 'b', toString(number)))) FROM numbers(1)`
	greedy := uuid.New()
	for range 8 {
		send(greedy, slow, 200*time.Millisecond)
		assert.LessOrEqual(t, running(), uint64(maxUserQueries))
	}
	assert.Positive(t, running(), "or the test proves nothing")
	assert.Equal(t, http.StatusOK, send(uuid.New(), "SELECT 1", 5*time.Second))

	assert.Eventually(t, func() bool { return running() == 0 }, time.Minute, 200*time.Millisecond)
	assert.Equal(t, http.StatusOK, send(greedy, "SELECT 1", 5*time.Second), "works again")
}

// discard is a response writer that keeps only the status.
type discard struct {
	header http.Header
	status int
}

func (d *discard) Header() http.Header         { return d.header }
func (d *discard) Write(b []byte) (int, error) { return len(b), nil }
func (d *discard) WriteHeader(status int)      { d.status = status }

func TestPostQuery_MemoryUnderLoad(t *testing.T) {
	ctx := context.Background()
	client, err := storage.NewQueryClient(testdb.Env(t, "ARGUS_TEST_CLICKHOUSE_QUERY_DSN"))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	h := NewQueryHandler(nil, nil, nil)
	h.SetQueryClient(client)

	// TestQueryClient_LimitsMemory has more types; these need the most memory
	for name, tc := range map[string]struct {
		sql  string
		want int
	}{
		"refused":             {"SELECT arrayJoin(arrayMap(x -> arrayStringConcat(arrayWithConstant(1000000, 'x')), range(200))) /* LIMIT */", http.StatusBadRequest},
		"small rows":          {"SELECT arrayStringConcat(arrayWithConstant(3200, 'x')) AS s FROM numbers(10000) /* LIMIT */", http.StatusOK},
		"large rows":          {"SELECT arrayStringConcat(arrayMap(x -> arrayStringConcat(arrayWithConstant(1000000, 'x')), range(3))) AS s FROM numbers(10) /* LIMIT */", http.StatusOK},
		"one array of tuples": {"SELECT arrayWithConstant(2000000, CAST(tuple(1) AS Tuple(a UInt8))) AS x /* LIMIT */", http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			body, err := json.Marshal(QueryRequest{SQL: tc.sql})
			require.NoError(t, err)
			statuses := make(chan int, 60)
			for range cap(statuses) {
				go func() {
					w := &discard{header: http.Header{}, status: http.StatusOK}
					req := httptest.NewRequest("POST", "/api/v1/query", bytes.NewReader(body))
					h.handlePostQuery(w, req.WithContext(asUser(ctx, uuid.New()))) // 60 users: the worst case
					statuses <- w.status
				}()
			}

			var m runtime.MemStats
			var peak uint64
			seen := map[int]int{}
			for n := 0; n < cap(statuses); {
				select {
				case status := <-statuses:
					seen[status]++
					n++
				case <-time.After(5 * time.Millisecond):
				}
				runtime.ReadMemStats(&m)
				peak = max(peak, m.HeapAlloc>>20)
			}
			t.Logf("peak heap %d MB, statuses %v", peak, seen)
			assert.Less(t, peak, uint64(1000), "MB of heap")
			assert.Positive(t, seen[tc.want])
			assert.Equal(t, cap(statuses), seen[tc.want]+seen[http.StatusServiceUnavailable], "the rest must be told to wait")
		})
	}
}
