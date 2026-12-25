package ingest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/metrics"
)

const day = 24 * time.Hour

func TestQueue_TimeWindow(t *testing.T) {
	reg := prometheus.NewRegistry()
	queue := NewQueue(10, metrics.NewIngest(reg))
	now := time.Now()
	for _, at := range []time.Time{now, now.Add(-90*day + time.Minute), now.Add(day - time.Minute)} {
		assert.NoError(t, queue.Enqueue(&v1.ArgusSignal{Timestamp: timestamppb.New(at)}), at)
	}
	refused := []*timestamppb.Timestamp{
		{}, // 1970
		timestamppb.New(now.Add(-90*day - time.Minute)),
		timestamppb.New(now.Add(day + time.Minute)),
		{Seconds: math.MaxInt64},
		{Seconds: math.MinInt64},
		{Seconds: now.Unix(), Nanos: -1},
		{Seconds: now.Unix(), Nanos: math.MaxInt32},
	}
	for _, at := range refused {
		assert.ErrorContains(t, queue.Enqueue(&v1.ArgusSignal{Timestamp: at}), "90 days", at)
	}
	assert.Equal(t, 3, queue.Depth())
	assert.EqualValues(t, len(refused), counterValue(t, reg, "argus_signals_dropped_total", "timestamp"))
}

// Otherwise a clock that was ahead and is corrected gives times in the future until a restart.
func TestQueue_TimeFollowsACorrectedClock(t *testing.T) {
	queue := NewQueue(1, nil)
	queue.lastTime.Store(time.Now().AddDate(5, 0, 0).UnixNano())
	assert.WithinDuration(t, time.Now(), queue.now(), time.Minute)

	last := queue.now()
	for range 1000 {
		next := queue.now()
		require.True(t, next.After(last))
		last = next
	}
}

func TestTimeWindow_OnEveryPath(t *testing.T) {
	const message = "timestamp must be at most 90 days before and 24 hours after the time of the server"
	now := time.Now()
	early, late := now.Add(-91*day), now.Add(25*time.Hour)
	item := func(id string, at time.Time) string {
		return fmt.Sprintf(`{"signalId":%q,"traceId":"t","timestamp":%q}`, id, at.UTC().Format(time.RFC3339Nano))
	}
	post := func(queue *Queue, body string) (int, map[string]any) {
		w := httptest.NewRecorder()
		NewHTTPReceiver(queue, nil, nil, nil).HandlePostSignals(w, withKey(httptest.NewRequest("POST", "/v1/signals", strings.NewReader(body)), "app-a"))
		var got map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got), w.Body)
		return w.Code, got
	}

	t.Run("HTTP", func(t *testing.T) {
		queue := NewQueue(10, nil)
		code, got := post(queue, item("early", early))
		assert.Equal(t, 400, code)
		assert.Equal(t, map[string]any{"error": message}, got)

		code, got = post(queue, "["+item("early", early)+","+item("now", now)+","+item("late", late)+"]")
		assert.Equal(t, 207, code)
		assert.Equal(t, map[string]any{"accepted": 1.0, "rejected": 2.0, "errors": []any{
			map[string]any{"index": 0.0, "error": message}, map[string]any{"index": 2.0, "error": message}}}, got)

		code, got = post(queue, "["+item("early", early)+"]")
		assert.Equal(t, 400, code)
		assert.Equal(t, "no valid signals", got["error"])
		assert.Equal(t, 1, queue.Depth())
	})

	t.Run("gRPC", func(t *testing.T) {
		queue := NewQueue(10, nil)
		stream := openStream(t, grpcClient(t, newFakeKeys(), queue, time.Hour), "authorization", "Bearer key-a")
		for id, at := range map[string]time.Time{"early": early, "now": now} {
			sig := namedSignal(id, "app-a")
			sig.Timestamp = timestamppb.New(at)
			require.NoError(t, stream.Send(sig))
		}
		got, err := stream.CloseAndRecv()
		require.NoError(t, err)
		assert.EqualValues(t, 1, got.AcceptedCount)
		require.Len(t, got.Rejections, 1)
		assert.Equal(t, "early", got.Rejections[0].SignalId)
		assert.Equal(t, message, got.Rejections[0].Reason)
		assert.Equal(t, 1, queue.Depth())
	})

	t.Run("OTLP", func(t *testing.T) {
		queue := NewQueue(10, nil)
		var spans []*tracepb.Span
		for i, at := range []time.Time{early, now, late} {
			spans = append(spans, &tracepb.Span{TraceId: []byte{1}, SpanId: []byte{byte(i)}, StartTimeUnixNano: uint64(at.UnixNano())})
		}
		body, err := proto.Marshal(&collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}}}}})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		NewOTLPReceiver(queue, nil, nil).HandleTraces(w, withKey(httptest.NewRequest("POST", "/v1/traces", bytes.NewReader(body)), "app-a"))
		assert.Equal(t, 200, w.Code)
		var got collectortrace.ExportTraceServiceResponse
		require.NoError(t, proto.Unmarshal(w.Body.Bytes(), &got))
		assert.EqualValues(t, 2, got.PartialSuccess.RejectedSpans)
		assert.Equal(t, message, got.PartialSuccess.ErrorMessage)
		assert.Equal(t, 1, queue.Depth())
	})
}

// Many small elements take far more memory in ClickHouse than bytes in a request.
func TestSignalSize_OnEveryPath(t *testing.T) {
	const message = "signal must be at most 8 MB, with 16 bytes more counted for each element of a list or map"
	reg := prometheus.NewRegistry()
	queue := NewQueue(20, metrics.NewIngest(reg))
	custom := map[string]string{}
	for i := range 450_000 {
		custom[fmt.Sprint(i)] = ""
	}
	large := map[string]*v1.ArgusSignal{
		"one string":     {Category: strings.Repeat("x", 8<<20)},
		"empty strings":  {RelatedSignals: make([]string, 500_000)},
		"nested":         {Context: &v1.ArgusSignal_ContextL5{ContextL5: &v1.ContextL5{StopSequences: make([]string, 500_000)}}},
		"map of strings": {Context: &v1.ArgusSignal_ContextL10{ContextL10: &v1.ContextL10{CustomAttributes: custom}}},
	}
	for name, sig := range large {
		assert.EqualError(t, queue.Enqueue(sig), message, name)
	}
	assert.EqualValues(t, len(large), counterValue(t, reg, "argus_signals_dropped_total", "too_large"))
	for _, sig := range []*v1.ArgusSignal{
		{Category: strings.Repeat("x", 7<<20)},
		{RelatedSignals: make([]string, 400_000)},
	} {
		assert.NoError(t, queue.Enqueue(sig))
	}

	small := `{"signalId":"small","traceId":"t"}`
	big := `{"signalId":"big","traceId":"t","relatedSignals":[""` + strings.Repeat(`,""`, 1_000_000) + `]}`
	for body, want := range map[string]string{
		big:                           `{"error":"` + message + `"}`,
		"[" + small + "," + big + "]": `{"accepted":1,"rejected":1,"errors":[{"index":1,"error":"` + message + `"}]}`,
	} {
		w := httptest.NewRecorder()
		NewHTTPReceiver(queue, nil, nil, nil).HandlePostSignals(w, withKey(httptest.NewRequest("POST", "/v1/signals", strings.NewReader(body)), "app-a"))
		assert.JSONEq(t, want, w.Body.String())
	}

	stream := openStream(t, grpcClient(t, newFakeKeys(), queue, time.Hour), "authorization", "Bearer key-a")
	sig := namedSignal("big", "app-a")
	sig.RelatedSignals = make([]string, 1_000_000)
	require.NoError(t, stream.Send(sig))
	require.NoError(t, stream.Send(namedSignal("small", "app-a")))
	got, err := stream.CloseAndRecv()
	require.NoError(t, err)
	assert.EqualValues(t, 1, got.AcceptedCount)
	require.Len(t, got.Rejections, 1)
	assert.Equal(t, message, got.Rejections[0].Reason)

	body, err := proto.Marshal(&collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
			{TraceId: []byte{1}, SpanId: []byte{1}, StartTimeUnixNano: uint64(time.Now().UnixNano()), Name: strings.Repeat("x", 9<<20)}}}}}}})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	NewOTLPReceiver(queue, nil, nil).HandleTraces(w, withKey(httptest.NewRequest("POST", "/v1/traces", bytes.NewReader(body)), "app-a"))
	var partial collectortrace.ExportTraceServiceResponse
	require.NoError(t, proto.Unmarshal(w.Body.Bytes(), &partial))
	assert.EqualValues(t, 1, partial.PartialSuccess.GetRejectedSpans())
	assert.Equal(t, message, partial.PartialSuccess.GetErrorMessage())
}

// counterValue returns the value of a counter with one of its labels, or of one without.
func counterValue(t *testing.T, reg *prometheus.Registry, name, label string) (total float64) {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, family := range families {
		for _, m := range family.GetMetric() {
			if family.GetName() == name && (label == "" || m.GetLabel()[0].GetValue() == label) {
				total += m.GetCounter().GetValue()
			}
		}
	}
	return total
}
