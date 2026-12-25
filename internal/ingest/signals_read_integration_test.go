//go:build integration

package ingest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/metrics"
	"github.com/argusxdr/argus/internal/server"
	"github.com/argusxdr/argus/internal/storage"
	"github.com/argusxdr/argus/internal/testdb"
)

func newSignalStore(t *testing.T) (*storage.ClickHouse, string) {
	t.Helper()
	dsn := testdb.ClickHouse(t)
	ch, err := storage.NewClickHouse(context.Background(), dsn, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ch.Close() })
	return ch, dsn
}

// Rows from before the queue dropped such numbers can hold them.
func TestStoredNonFiniteNumbers_DoNotEmptyAnswers(t *testing.T) {
	ctx := context.Background()
	ch, dsn := newSignalStore(t)
	for i, number := range []string{"nan", "inf", "-inf", "1.5"} {
		require.NoError(t, ch.Conn().Exec(ctx, fmt.Sprintf(`
			INSERT INTO signals (signal_id, trace_id, app_id, layer, timestamp, duration_ms, enrich_baseline_deviation, ctx_l1_cpu_usage_pct)
			SELECT '%d', 't', 'app-a', 1, now64(9) - INTERVAL %d SECOND, %s, %s, %s`, i, 10-i, number, number, number)))
	}
	h := NewQueryHandler(ch, nil, nil)
	client, err := storage.NewQueryClient(testdb.QueryUser(t, dsn))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	h.SetQueryClient(client)
	call := newQueryRouter(t, h)

	w := call(auth.RoleAdmin, "GET", "/v1/signals", nil)
	require.Equal(t, http.StatusOK, w.Code)
	var list QueryResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list), "body: %q", w.Body)
	require.Len(t, list.Signals, 4)
	for _, sig := range list.Signals[:3] {
		assert.Nil(t, sig.DurationMs)
		if sig.Enrichment != nil {
			assert.Nil(t, sig.Enrichment.BaselineDeviation)
		}
	}
	assert.EqualValues(t, 1.5, list.Signals[3].GetDurationMs())
	assert.EqualValues(t, 1.5, list.Signals[3].GetEnrichment().GetBaselineDeviation())

	w = call(auth.RoleAdmin, "GET", "/api/v1/traces/t", nil)
	require.Equal(t, http.StatusOK, w.Code)
	var trace TraceResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &trace), "body: %q", w.Body)
	assert.Len(t, trace.Spans, 4)

	w = call(auth.RoleAdmin, "GET", "/api/v1/overview", nil)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.True(t, json.Valid(w.Body.Bytes()), "%q", w.Body)
	w = call(auth.RoleAdmin, "POST", "/api/v1/query", QueryRequest{SQL: "SELECT duration_ms FROM signals ORDER BY signal_id"})
	assert.Equal(t, http.StatusOK, w.Code, w.Body)
	assert.True(t, json.Valid(w.Body.Bytes()), "%q", w.Body)
}

func TestGetSignals_PagesLoseAndRepeatNothing(t *testing.T) {
	ctx := context.Background()
	ch, _ := newSignalStore(t)
	writer, err := storage.NewBatchWriter(ctx, ch, 1000, time.Hour, metrics.NewStorage(prometheus.NewRegistry()), nil)
	require.NoError(t, err)
	// Only nanoseconds apart, and within one time, even with one ID, apart by layer and app
	begin := time.Now().UTC().Truncate(time.Second).Add(123456 * time.Microsecond)
	want := map[string][]string{}
	for step := range 4 {
		for layer := int32(1); layer <= 4; layer++ {
			for _, app := range []string{"app-a", "app-b"} {
				id := fmt.Sprintf("urn:id|%d", layer/3)
				require.NoError(t, writer.Write(ctx, &v1.ArgusSignal{SignalId: id, TraceId: "t", Source: &v1.Source{AppId: app},
					Layer: v1.Layer(layer), Category: "c", Severity: v1.Severity_INFO,
					Timestamp: timestamppb.New(begin.Add(time.Duration(step)))}))
				name := fmt.Sprint(step, app, layer, id)
				want[app], want[""] = append(want[app], name), append(want[""], name)
			}
		}
	}
	require.NoError(t, writer.Close())
	keys := newFakeKeys()
	h := newRouter(t, NewQueryHandler(ch, nil, nil), server.Config{APIKeys: keys})
	call := newQueryRouter(t, NewQueryHandler(ch, nil, nil))

	walk := func(app string, limit int, get func(path string) *httptest.ResponseRecorder) {
		t.Helper()
		var got []string
		cursor := ""
		for range 100 {
			w := get(fmt.Sprintf("/v1/signals?limit=%d&cursor=%s", limit, url.QueryEscape(cursor)))
			require.Equal(t, http.StatusOK, w.Code, w.Body)
			var page QueryResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
			assert.LessOrEqual(t, len(page.Signals), limit)
			for _, s := range page.Signals {
				got = append(got, fmt.Sprint(s.Timestamp.AsTime().Sub(begin).Nanoseconds(), s.Source.AppId, int32(s.Layer), s.SignalId))
			}
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		slices.Sort(got)
		slices.Sort(want[app])
		assert.Equal(t, want[app], got, "limit %d", limit)
	}
	for _, limit := range []int{1, 3, 5, 8, 31, 32, 33} {
		walk("", limit, func(path string) *httptest.ResponseRecorder { return call(auth.RoleAdmin, "GET", path, nil) })
		walk("app-a", limit, func(path string) *httptest.ResponseRecorder {
			req := httptest.NewRequest("GET", path, nil)
			req.Header.Set("X-Argus-API-Key", "reader")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			return w
		})
	}

	// start and end are as exact as the signals
	at := url.QueryEscape(begin.Add(2).Format(time.RFC3339Nano))
	w := call(auth.RoleAdmin, "GET", "/v1/signals?start="+at+"&end="+at, nil)
	var page QueryResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	assert.Len(t, page.Signals, 8)

	for name, cursor := range map[string]string{
		"not base64": "%%%", "not ours": base64.StdEncoding.EncodeToString([]byte("x")),
		"old format": base64.StdEncoding.EncodeToString([]byte(begin.Format(time.RFC3339Nano) + ":id")),
		"no time":    base64.StdEncoding.EncodeToString([]byte(`{"id":"x"}`)),
	} {
		w := call(auth.RoleAdmin, "GET", "/v1/signals?cursor="+url.QueryEscape(cursor), nil)
		assert.Equal(t, http.StatusBadRequest, w.Code, name)
	}
}
