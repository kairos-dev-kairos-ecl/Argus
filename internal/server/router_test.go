package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/internal/auth"
)

type anySession struct{}

func (anySession) Check(context.Context, string, string, string) error { return nil }

type noKeys struct{ auth.ApiKeyStore }

func (noKeys) GetByHash(context.Context, string) (*auth.APIKey, error) { return nil, nil }

func testConfig(t *testing.T) Config {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return Config{Tokens: auth.NewTokenManager(auth.TokenConfig{PrivateKey: key, PublicKey: &key.PublicKey}),
		Sessions: anySession{}, APIKeys: noKeys{}}
}

var ok = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })

func TestBuild_RefusesIncompleteRoutes(t *testing.T) {
	cfg := testConfig(t)
	for name, tc := range map[string]struct {
		route Route
		want  string
	}{
		"no rule":            {Route{"GET", "/x", Access{}, ok}, "GET /x has no access rule"},
		"no permission":      {Route{"GET", "/x", Permission(""), ok}, "permission"},
		"unknown permission": {Route{"GET", "/x", Permission("rules:raed"), ok}, "rules:raed"},
		"unknown, or key":    {Route{"GET", "/x", PermissionOrAPIKey("rules:raed", "s"), ok}, "rules:raed"},
		"no scope":           {Route{"GET", "/x", APIKey(""), ok}, "scope"},
		"no scope, or login": {Route{"GET", "/x", PermissionOrAPIKey(auth.PermSignalsRead, ""), ok}, "scope"},
		"no handler":         {Route{"GET", "/x", Public(), nil}, "handler"},
		"no method":          {Route{"", "/x", Public(), ok}, "method"},
		"no slash":           {Route{"GET", "x", Public(), ok}, "slash"},
		"twice":              {Route{"GET", "/good/{other}", Public(), ok}, "twice"},
	} {
		t.Run(name, func(t *testing.T) {
			rt := New(cfg)
			rt.Handle("GET", "/good/{id}", User(), ok)
			rt.Handle(tc.route.Method, tc.route.Pattern, tc.route.Access, tc.route.handler)
			h, err := rt.Build()
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, h)
			assert.Len(t, rt.Routes(), 2)
		})
	}
}

func TestBuild_RefusesToRunWithoutAuthentication(t *testing.T) {
	for name, remove := range map[string]func(*Config){
		"tokens":   func(c *Config) { c.Tokens = nil },
		"sessions": func(c *Config) { c.Sessions = nil },
		"API keys": func(c *Config) { c.APIKeys = nil },
	} {
		cfg := testConfig(t)
		remove(&cfg)
		_, err := New(cfg).Build()
		assert.Error(t, err, name)
	}
}

func TestHeaders(t *testing.T) {
	for publicURL, hsts := range map[string]string{"": "", "http://argus.example": "", "https://argus.example": "max-age=31536000"} {
		cfg := testConfig(t)
		cfg.PublicURL = publicURL
		rt := New(cfg)
		rt.Handle("GET", "/open", Public(), ok)
		rt.Handle("GET", "/closed", User(), ok)
		rt.Handle("GET", "/panics", Public(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("test") }))
		h, err := rt.Build()
		require.NoError(t, err)
		for path, status := range map[string]int{"/open": http.StatusTeapot, "/closed": http.StatusUnauthorized,
			"/unknown": http.StatusNotFound, "/panics": http.StatusInternalServerError} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
			assert.Equal(t, status, w.Code, path)
			assert.Equal(t, "no-store", w.Header().Get("Cache-Control"), path)
			assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"), path)
			assert.Contains(t, w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'", path)
			assert.Equal(t, hsts, w.Header().Get("Strict-Transport-Security"), path)
		}
	}
}

func TestCrossOrigin(t *testing.T) {
	const vite, evil = "http://localhost:5173", "https://evil.example"
	for name, tc := range map[string]struct {
		dev          bool
		method, site string
		origin       string
		refused      bool
	}{
		"not a browser":              {method: "POST"},
		"same origin":                {method: "POST", site: "same-origin", origin: "http://example.com"},
		"typed address":              {method: "POST", site: "none"},
		"cross-site":                 {method: "POST", site: "cross-site", origin: evil, refused: true},
		"cross-site without origin":  {method: "POST", site: "cross-site", refused: true},
		"another subdomain":          {method: "POST", site: "same-site", origin: "http://x.example.com", refused: true},
		"old browser, same origin":   {method: "POST", origin: "http://example.com"},
		"old browser, cross-site":    {method: "POST", origin: evil, refused: true},
		"opaque origin":              {method: "POST", origin: "null", refused: true},
		"the public URL":             {method: "POST", site: "cross-site", origin: "https://argus.example"},
		"begins like the public URL": {method: "POST", site: "cross-site", origin: "https://argus.example.evil.example", refused: true},
		"DELETE":                     {method: "DELETE", site: "cross-site", origin: evil, refused: true},
		"links work":                 {method: "GET", site: "cross-site"},
		"Vite":                       {method: "POST", site: "same-site", origin: vite, refused: true},
		"Vite with --dev":            {dev: true, method: "POST", site: "same-site", origin: vite},
		"other port with --dev":      {dev: true, method: "POST", site: "same-site", origin: "http://localhost:3000", refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.PublicURL, cfg.Dev = "https://argus.example", tc.dev
			rt := New(cfg)
			rt.Handle(tc.method, "/x", Public(), ok)
			h, err := rt.Build()
			require.NoError(t, err)
			req := httptest.NewRequest(tc.method, "http://example.com/x", nil)
			if tc.site != "" {
				req.Header.Set("Sec-Fetch-Site", tc.site)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			assert.Equal(t, map[bool]int{true: http.StatusForbidden, false: http.StatusTeapot}[tc.refused], w.Code)
			allowed := ""
			if tc.dev && tc.origin == vite {
				allowed = vite
			}
			assert.Equal(t, allowed, w.Header().Get("Access-Control-Allow-Origin"))
		})
	}
}

func TestTrustedOrigins(t *testing.T) {
	const public = "https://argus.example"
	assert.Empty(t, Config{}.TrustedOrigins())
	assert.Equal(t, []string{public}, Config{PublicURL: public}.TrustedOrigins())
	assert.Equal(t, []string{public, "http://localhost:5173", "http://127.0.0.1:5173"},
		Config{PublicURL: public, Dev: true}.TrustedOrigins())
}

func TestMethodNotAllowed(t *testing.T) {
	rt := New(testConfig(t))
	rt.Handle("GET", "/x/{id}", User(), ok)
	rt.Handle("DELETE", "/x/{id}", User(), ok)
	h, err := rt.Build()
	require.NoError(t, err)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/x/a%2Fb", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	assert.Equal(t, []string{"GET", "DELETE"}, w.Header().Values("Allow"))
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	assert.JSONEq(t, `{"error":"method not allowed"}`, w.Body.String())
}

func TestMetricsHandler(t *testing.T) {
	a, b := prometheus.NewRegistry(), prometheus.NewRegistry()
	a.MustRegister(prometheus.NewCounter(prometheus.CounterOpts{Name: "of_the_server"}))
	b.MustRegister(prometheus.NewCounter(prometheus.CounterOpts{Name: "of_ingest"}))
	h := NewMetricsHandler(a, b)
	for path, want := range map[string]string{"/metrics": "of_the_server", "/metrics/ingest": "of_ingest"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), want)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/debug/pprof/", nil))
	assert.Equal(t, http.StatusNotFound, w.Code)
}
