package ingest

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	v1 "github.com/argusxdr/argus/gen/go/argus/v1"
)

func TestBindApp(t *testing.T) {
	for _, sig := range []*v1.ArgusSignal{{}, {Source: &v1.Source{}}, {Source: &v1.Source{AppId: "my-app"}}} {
		require.NoError(t, BindApp(sig, "my-app"))
		assert.Equal(t, "my-app", sig.GetSource().GetAppId())
	}
	kept := &v1.ArgusSignal{Source: &v1.Source{AppVersion: "1", Environment: "prod"}}
	require.NoError(t, BindApp(kept, "my-app"))
	assert.Equal(t, "1prod", kept.Source.AppVersion+kept.Source.Environment)

	for _, app := range []string{"billing", "My-App", " my-app", "my-app ", " ", "my-app\x00", "my-app2"} {
		sig := &v1.ArgusSignal{Source: &v1.Source{AppId: app}}
		err := BindApp(sig, "my-app")
		require.ErrorIs(t, err, ErrAppMismatch, "%q", app)
		assert.ErrorContains(t, err, `"my-app"`)
		assert.NotContains(t, err.Error(), "billing")
		assert.Equal(t, app, sig.Source.AppId)
	}
	// Without an app nothing may pass, not even a signal without one
	assert.Error(t, BindApp(&v1.ArgusSignal{}, ""))
	assert.Error(t, BindApp(nil, "my-app"))
}

func TestHTTP_KeyDecidesTheApp(t *testing.T) {
	const good = `{"signalId":"1","traceId":"t","source":{"appId":"app-a"}}`
	for name, tc := range map[string]struct {
		body   string
		want   int
		queued int
	}{
		"same app":                      {good, 201, 1},
		"no source":                     {`{"signalId":"1","traceId":"t"}`, 201, 1},
		"empty app":                     {`{"signalId":"1","traceId":"t","source":{"appId":""}}`, 201, 1},
		"another app":                   {`{"signalId":"1","traceId":"t","source":{"appId":"app-b"}}`, 403, 0},
		"another app, snake":            {`{"signal_id":"1","trace_id":"t","source":{"app_id":"app-b"}}`, 403, 0},
		"letter case":                   {`{"signalId":"1","traceId":"t","source":{"appId":"APP-A"}}`, 403, 0},
		"spaces":                        {`{"signalId":"1","traceId":"t","source":{"appId":" app-a"}}`, 403, 0},
		"named twice":                   {`{"signalId":"1","traceId":"t","source":{"appId":"app-a","app_id":"app-b"}}`, 400, 0},
		"batch":                         {"[" + good + `,{"signalId":"2","traceId":"t"}]`, 201, 2},
		"batch, last differs":           {"[" + good + "," + good + `,{"signalId":"2","traceId":"t","source":{"appId":"app-b"}}]`, 403, 0},
		"batch, incomplete one differs": {"[" + good + `,{"source":{"appId":"app-b"}}]`, 403, 0},
		"batch in a batch":              {"[[" + strings.ReplaceAll(good, "app-a", "app-b") + "]]", 400, 0},
		"empty batch":                   {"[]", 201, 0},
	} {
		t.Run(name, func(t *testing.T) {
			queue := NewQueue(10, nil)
			w := httptest.NewRecorder()
			NewHTTPReceiver(queue, nil, nil, nil).HandlePostSignals(w,
				withKey(httptest.NewRequest("POST", "/v1/signals", strings.NewReader(tc.body)), "app-a"))
			assert.Equal(t, tc.want, w.Code, w.Body)
			assert.Equal(t, tc.queued, queue.Depth())
			for range queue.Depth() {
				sig, err := queue.Dequeue(t.Context())
				require.NoError(t, err)
				assert.Equal(t, "app-a", sig.GetSource().GetAppId())
			}
			if tc.want == 403 {
				assert.Contains(t, w.Body.String(), `app-a`)
				assert.NotContains(t, w.Body.String(), "app-b")
			}
		})
	}
}

func TestHTTP_NothingWithoutAKey(t *testing.T) {
	queue := NewQueue(10, nil)
	receiver, otlp := NewHTTPReceiver(queue, nil, nil, nil), NewOTLPReceiver(queue, nil, nil)
	for name, handler := range map[string]http.HandlerFunc{
		"signals": receiver.HandlePostSignals, "traces": otlp.HandleTraces, "metrics": otlp.HandleMetrics} {
		for _, body := range []string{"[]", `{"signalId":"1","traceId":"t"}`, ""} {
			w := httptest.NewRecorder()
			handler(w, httptest.NewRequest("POST", "/", strings.NewReader(body)))
			assert.Equal(t, http.StatusUnauthorized, w.Code, name)
		}
	}
	assert.Zero(t, queue.Depth())
}

func TestOTLP_KeyDecidesTheApp(t *testing.T) {
	attr := func(key, value string) *commonpb.KeyValue {
		return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
	}
	spans := func(name string) []*tracepb.ScopeSpans {
		return []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{TraceId: []byte{1}, SpanId: []byte{2}, Name: name,
			Attributes: []*commonpb.KeyValue{attr("service.name", "from the span")}}}}}
	}
	body, err := proto.Marshal(&collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{
		{Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{attr("service.name", "app-b")}}, ScopeSpans: spans("llm.chat")},
		{Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{attr("service.name", "Checkout API")}}, ScopeSpans: spans("http")},
		{Resource: &resourcepb.Resource{}, ScopeSpans: spans("http")},
		{ScopeSpans: spans("http")}, // a resource is optional
	}})
	require.NoError(t, err)

	queue := NewQueue(10, nil)
	w := httptest.NewRecorder()
	NewOTLPReceiver(queue, nil, nil).HandleTraces(w, withKey(httptest.NewRequest("POST", "/v1/traces", bytes.NewReader(body)), "app-a"))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, 4, queue.Depth())
	for _, service := range []string{"app-b", "Checkout API", "", ""} {
		sig, err := queue.Dequeue(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "app-a", sig.GetSource().GetAppId())
		assert.Equal(t, service, sig.GetContextL10().GetCustomAttributes()["service.name"])
	}
}

func TestOTLP_SizeLimit(t *testing.T) {
	otlp := NewOTLPReceiver(NewQueue(10, nil), nil, nil)
	for name, handler := range map[string]http.HandlerFunc{"traces": otlp.HandleTraces, "metrics": otlp.HandleMetrics} {
		for size, want := range map[int]int{10 << 20: http.StatusBadRequest, 10<<20 + 1: http.StatusRequestEntityTooLarge} {
			w := httptest.NewRecorder()
			handler(w, withKey(httptest.NewRequest("POST", "/", bytes.NewReader(make([]byte, size))), "app-a"))
			assert.Equal(t, want, w.Code, "%s with %d bytes", name, size)
		}
	}
}
