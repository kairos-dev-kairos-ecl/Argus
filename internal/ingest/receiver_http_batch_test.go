package ingest

import (
	"encoding/json"
	"math"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/metrics"
)

func TestHTTP_BatchStatus(t *testing.T) {
	const good, malformed, incomplete = `{"signalId":"1","traceId":"t"}`, `{"nonsense":1}`, `{"signalId":"1"}`
	type rejection struct {
		Index int
		Error string
	}
	badJSON, missing, full := "invalid signal JSON", "missing required fields (signal_id, trace_id)", "queue full"
	for name, tc := range map[string]struct {
		room     int
		batch    []string
		want     int
		accepted int
		errors   []rejection
	}{
		"empty":                   {9, nil, 201, 0, nil},
		"all good":                {9, []string{good, good}, 201, 2, nil},
		"one malformed":           {9, []string{good, malformed}, 207, 1, []rejection{{1, badJSON}}},
		"one incomplete":          {9, []string{incomplete, good}, 207, 1, []rejection{{0, missing}}},
		"only bad ones":           {9, []string{malformed, incomplete}, 400, 0, []rejection{{0, badJSON}, {1, missing}}},
		"bad one and little room": {1, []string{malformed, good, good}, 207, 1, []rejection{{0, badJSON}, {2, full}}},
		"bad one last, no room":   {1, []string{good, good, malformed}, 207, 1, []rejection{{1, full}, {2, badJSON}}},
		"no room":                 {0, []string{good, good}, 429, 0, nil},
		"no room and a bad one":   {0, []string{malformed, good}, 429, 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			queue := NewQueue(tc.room, nil)
			w := httptest.NewRecorder()
			NewHTTPReceiver(queue, nil, nil, nil).HandlePostSignals(w,
				withKey(httptest.NewRequest("POST", "/v1/signals", strings.NewReader("["+strings.Join(tc.batch, ",")+"]")), "app-a"))
			assert.Equal(t, tc.want, w.Code, w.Body)
			assert.Equal(t, tc.accepted, queue.Depth())
			switch tc.want {
			case 201:
				assert.Equal(t, `{"accepted":`+string(rune('0'+tc.accepted))+`,"rejected":0}`, w.Body.String())
			case 429:
				assert.Equal(t, `{"error":"ingest queue full","retry_after":1}`, w.Body.String())
			default:
				var got struct {
					Accepted, Rejected int
					Errors             []rejection
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
				assert.Equal(t, tc.accepted, got.Accepted)
				assert.Equal(t, len(tc.batch)-tc.accepted, got.Rejected)
				assert.Equal(t, tc.errors, got.Errors)
			}
		})
	}
}

func TestQueue_DropsNonFiniteNumbers(t *testing.T) {
	queue := NewQueue(10, nil)
	w := httptest.NewRecorder()
	NewHTTPReceiver(queue, nil, nil, nil).HandlePostSignals(w, withKey(httptest.NewRequest("POST", "/v1/signals", strings.NewReader(
		`{"signalId":"1","traceId":"t","durationMs":"NaN","enrichment":{"baselineDeviation":"-Infinity","riskScore":0.5},
		"contextL5":{"meanLogprob":"-Infinity","minLogprob":-3,"ttftMs":"Infinity"}}`)), "app-a"))
	require.Equal(t, 201, w.Code, w.Body)
	sig, err := queue.Dequeue(t.Context())
	require.NoError(t, err)
	assert.Nil(t, sig.DurationMs)
	assert.Nil(t, sig.Enrichment.BaselineDeviation)
	assert.EqualValues(t, 0.5, sig.Enrichment.GetRiskScore())
	assert.Nil(t, sig.GetContextL5().MeanLogprob)
	assert.EqualValues(t, -3, sig.GetContextL5().GetMinLogprob())
	assert.Zero(t, sig.GetContextL5().TtftMs)
	_, err = json.Marshal(sig) // as the live stream does
	assert.NoError(t, err)

	// Numbers in a list keep their places
	require.NoError(t, queue.Enqueue(&v1.ArgusSignal{Context: &v1.ArgusSignal_ContextL7{ContextL7: &v1.ContextL7{
		QueryEmbedding: []float32{1, float32(math.NaN()), 3}}}}))
	sig, err = queue.Dequeue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []float32{1, 0, 3}, sig.GetContextL7().QueryEmbedding)
}

func TestHTTP_BatchSizeLimit(t *testing.T) {
	for n, want := range map[int]int{10_000: 201, 10_001: 413} {
		queue := NewQueue(n, nil)
		w := httptest.NewRecorder()
		NewHTTPReceiver(queue, nil, nil, nil).HandlePostSignals(w, withKey(httptest.NewRequest("POST", "/v1/signals",
			strings.NewReader("["+strings.Repeat(`{"signalId":"1","traceId":"t"},`, n-1)+`{"signalId":"1","traceId":"t"}]`)), "app-a"))
		assert.Equal(t, want, w.Code)
		if want == 413 {
			assert.Zero(t, queue.Depth())
			assert.Contains(t, w.Body.String(), "10000")
		}
	}
	// As many as fit into the body: neither the answer nor the memory may follow
	body := "[" + strings.Repeat("0,", 2<<20-2) + "0]"
	w := httptest.NewRecorder()
	req := withKey(httptest.NewRequest("POST", "/v1/signals", strings.NewReader(body)), "app-a")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	NewHTTPReceiver(NewQueue(1, nil), nil, nil, nil).HandlePostSignals(w, req)
	runtime.ReadMemStats(&after)
	allocated := (after.TotalAlloc - before.TotalAlloc) >> 20
	t.Logf("%d MB of items, answer %d with %d bytes, %d MB allocated", len(body)>>20, w.Code, w.Body.Len(), allocated)
	assert.Equal(t, 413, w.Code)
	assert.Less(t, w.Body.Len(), 1000)
	assert.Less(t, allocated, uint64(100))
}

func TestHTTP_MalformedArrays(t *testing.T) {
	const good = `{"signalId":"1","traceId":"t"}`
	for _, body := range []string{"[", "[" + good, "[" + good + ",", "[" + good + ",]", "[" + good + good + "]", "[,]", "[" + good + "}"} {
		queue := NewQueue(9, nil)
		w := httptest.NewRecorder()
		NewHTTPReceiver(queue, nil, nil, nil).HandlePostSignals(w, withKey(httptest.NewRequest("POST", "/v1/signals", strings.NewReader(body)), "app-a"))
		assert.Equal(t, 400, w.Code, body)
		assert.Zero(t, queue.Depth(), body)
	}
}

func TestQueue_CountsDroppedNumbers(t *testing.T) {
	reg := prometheus.NewRegistry()
	queue := NewQueue(1, metrics.NewIngest(reg))
	nan := float32(math.NaN())
	require.NoError(t, queue.Enqueue(&v1.ArgusSignal{DurationMs: &nan, Context: &v1.ArgusSignal_ContextL7{ContextL7: &v1.ContextL7{
		QueryEmbedding: []float32{1, float32(math.NaN()), float32(math.Inf(1))}}}}))
	assert.Error(t, queue.Enqueue(&v1.ArgusSignal{DurationMs: &nan}), "full")
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() == "argus_signal_numbers_dropped_total" {
			assert.EqualValues(t, 3, f.GetMetric()[0].GetCounter().GetValue())
			return
		}
	}
	t.Error("no such metric")
}
