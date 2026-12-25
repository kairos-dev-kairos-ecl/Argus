package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/ingest"
)

// brokenKeys is an auth.ApiKeyStore whose database is gone.
type brokenKeys struct{ auth.ApiKeyStore }

func (brokenKeys) GetByHash(context.Context, string) (*auth.APIKey, error) {
	return nil, errors.New("dial tcp 10.1.2.3: refused")
}

func TestIngest_EveryRouteNeedsAKeyThatMayWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		keys   auth.ApiKeyStore
		header string
		want   int
	}{
		"no key":              {oneKey{scope: "signals:write"}, "", 401},
		"key as bearer token": {oneKey{scope: "signals:write"}, "Authorization", 401},
		"unknown key":         {oneKey{}, "X-Argus-API-Key", 401},
		"key that may read":   {oneKey{scope: "signals:read"}, "X-Argus-API-Key", 403},
		"no database":         {brokenKeys{}, "X-Argus-API-Key", 503},
		"key that may write":  {oneKey{scope: "signals:write"}, "X-Argus-API-Key", 0},
	} {
		t.Run(name, func(t *testing.T) {
			queue := ingest.NewQueue(10, nil)
			h := newIngestHandler(tc.keys, ingest.NewHTTPReceiver(queue, nil, nil, nil), ingest.NewOTLPReceiver(queue, nil, nil))
			var routes []string
			require.NoError(t, chi.Walk(h, func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
				routes = append(routes, method+" "+path)
				if path == "/health" {
					return nil
				}
				req := httptest.NewRequest(method, path, strings.NewReader("[]"))
				if tc.header != "" {
					req.Header.Set(tc.header, "Bearer key")
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if tc.want != 0 {
					assert.Equal(t, tc.want, w.Code, path)
				} else {
					assert.NotContains(t, []int{401, 403, 503}, w.Code, path)
				}
				assert.NotContains(t, w.Body.String(), "10.1.2.3")
				return nil
			}))
			// No metrics and no live stream
			assert.ElementsMatch(t, []string{"GET /health", "POST /v1/signals", "POST /v1/traces", "POST /v1/metrics"}, routes)
		})
	}
}

func TestIngest_MetricsAreLocalByDefault(t *testing.T) {
	defer viper.SetDefault("server.metrics.addr", viper.Get("server.metrics.addr"))
	t.Setenv("ARGUS_SERVER_METRICS_ADDR", "")
	addr, err := ingestMetricsAddr()
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:9092", addr)

	t.Setenv("ARGUS_SERVER_METRICS_ADDR", "0.0.0.0:9999")
	addr, err = ingestMetricsAddr()
	require.NoError(t, err)
	assert.Equal(t, "0.0.0.0:9999", addr)

	for _, bad := range []string{"nonsense", "127.0.0.1", "127.0.0.1:"} {
		t.Setenv("ARGUS_SERVER_METRICS_ADDR", bad)
		_, err = ingestMetricsAddr()
		assert.Error(t, err, bad)
	}
}
