package server

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const page = "<!doctype html><title>Argus</title>"

// built is what a build of the dashboard leaves behind.
func built() fstest.MapFS {
	return fstest.MapFS{
		".gitkeep":                 {},
		"index.html":               {Data: []byte(page)},
		"logo.png":                 {Data: []byte("png")},
		"assets/index-abc123.js":   {Data: []byte("script")},
		"assets/index-abc123.css":  {Data: []byte("style")},
		"assets/font-abc123.woff2": {Data: []byte("font")},
		"assets/.hidden":           {Data: []byte("hidden")},
	}
}

// site returns a server with a few routes and the dashboard.
func site(t *testing.T, files fs.FS) http.Handler {
	t.Helper()
	dashboard, err := NewDashboard(files)
	require.NoError(t, err)
	rt := New(testConfig(t))
	rt.Handle("GET", "/health", Public(), ok)
	rt.Handle("POST", "/api/v1/auth/login", Public(), ok)
	rt.Handle("GET", "/api/v1/rules", User(), ok)
	rt.Handle("GET", Fallback, Public(), dashboard)
	rt.Handle("HEAD", Fallback, Public(), dashboard)
	h, err := rt.Build()
	require.NoError(t, err)
	return h
}

func send(h http.Handler, method, path string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/", nil)
	if u, err := req.URL.Parse("http://example.com"); err == nil {
		if u.Path, err = url.PathUnescape(path); err == nil && u.Path != path {
			u.RawPath = path
		}
		req.URL = u
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestDashboard_Pages(t *testing.T) {
	h := site(t, built())
	for _, path := range []string{"/", "/index.html", "/login", "/trace/a.b", "/invite/token", "/apis", "/v10", "/healthy",
		// No listings, and nothing that only the build needs
		"/assets-of-mine", "/.gitkeep", "/.git/config", `/..\..\go.mod`, "/%00", "/logo.png/"} {
		w := send(h, "GET", path)
		assert.Equal(t, http.StatusOK, w.Code, path)
		assert.Equal(t, page, w.Body.String(), path)
		assert.Equal(t, "text/html; charset=utf-8", w.Header().Get("Content-Type"), path)
		assert.Equal(t, "no-cache", w.Header().Get("Cache-Control"), path)
		assert.NotEmpty(t, w.Header().Get("ETag"), path)
		assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"), path)
	}
	w := send(h, "HEAD", "/login")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, w.Body.String())
	assert.Equal(t, "text/html; charset=utf-8", w.Header().Get("Content-Type"))
}

func TestDashboard_Files(t *testing.T) {
	// As the registry of a Windows computer can have it
	require.NoError(t, mime.AddExtensionType(".js", "text/plain"))
	t.Cleanup(func() { _ = mime.AddExtensionType(".js", "text/javascript; charset=utf-8") })
	h := site(t, built())
	const year = "public, max-age=31536000, immutable"
	for path, want := range map[string][3]string{
		"/assets/index-abc123.js":   {"script", "text/javascript; charset=utf-8", year},
		"/assets/index-abc123.css":  {"style", "text/css; charset=utf-8", year},
		"/assets/font-abc123.woff2": {"font", "font/woff2", year},
		"/logo.png":                 {"png", "image/png", "no-cache"},
	} {
		w := send(h, "GET", path)
		assert.Equal(t, http.StatusOK, w.Code, path)
		assert.Equal(t, want, [3]string{w.Body.String(), w.Header().Get("Content-Type"), w.Header().Get("Cache-Control")}, path)

		again := send(h, "GET", path, "If-None-Match", w.Header().Get("ETag"))
		assert.Equal(t, http.StatusNotModified, again.Code, path)
		assert.Empty(t, again.Body.String(), path)
	}
	// Another build has other pages
	other := built()
	other["index.html"] = &fstest.MapFile{Data: []byte("new")}
	assert.NotEqual(t, send(h, "GET", "/").Header().Get("ETag"), send(site(t, other), "GET", "/").Header().Get("ETag"))
}

func TestDashboard_Compression(t *testing.T) {
	files := built()
	script := strings.Repeat("the same again and again; ", 1000)
	files["assets/index-abc123.js"] = &fstest.MapFile{Data: []byte(script)}
	h := site(t, files)
	const path = "/assets/index-abc123.js"
	unpack := func(b []byte) string {
		r, err := gzip.NewReader(bytes.NewReader(b))
		require.NoError(t, err)
		text, err := io.ReadAll(r)
		require.NoError(t, err)
		return string(text)
	}

	for accept, want := range map[string]string{
		"": "", "identity": "", "br": "", "gzip": "gzip", "gzip, deflate, br, zstd": "gzip", "br;q=1.0, GZIP;q=0.5": "gzip",
		"*": "gzip", "gzip;q=0": "", "gzip; q=0.000, *": "", "*, gzip;q=0": "", "*;q=0": "", "*;q=0, gzip": "gzip",
		"gzip;q=nonsense": "", "gzipped": "",
	} {
		w := send(h, "GET", path, "Accept-Encoding", accept)
		require.Equal(t, http.StatusOK, w.Code, accept)
		assert.Equal(t, want, w.Header().Get("Content-Encoding"), accept)
		assert.Equal(t, "Accept-Encoding", w.Header().Get("Vary"), accept)
		assert.Equal(t, "text/javascript; charset=utf-8", w.Header().Get("Content-Type"), accept)
		assert.Equal(t, "public, max-age=31536000, immutable", w.Header().Get("Cache-Control"), accept)
		assert.Equal(t, strconv.Itoa(w.Body.Len()), w.Header().Get("Content-Length"), accept)
		body := w.Body.String()
		if want == "gzip" {
			assert.Less(t, w.Body.Len(), len(script)/10)
			body = unpack(w.Body.Bytes())
		}
		assert.Equal(t, script, body, accept)
	}

	plain, packed := send(h, "GET", path), send(h, "GET", path, "Accept-Encoding", "gzip")
	etag := packed.Header().Get("ETag")
	assert.NotEqual(t, plain.Header().Get("ETag"), etag)

	// HEAD tells the same as GET
	head := send(h, "HEAD", path, "Accept-Encoding", "gzip")
	assert.Equal(t, packed.Header(), head.Header())
	assert.Zero(t, head.Body.Len())

	// Only what is unchanged in the same encoding is unchanged
	again := send(h, "GET", path, "Accept-Encoding", "gzip", "If-None-Match", etag)
	assert.Equal(t, http.StatusNotModified, again.Code)
	assert.Equal(t, "Accept-Encoding", again.Header().Get("Vary"))
	assert.Zero(t, again.Body.Len())
	assert.Equal(t, http.StatusOK, send(h, "GET", path, "If-None-Match", etag).Code)

	// A range is a part of what is sent, here of the compressed file
	all := packed.Body.Bytes()
	part := send(h, "GET", path, "Accept-Encoding", "gzip", "Range", "bytes=10-", "If-Range", etag)
	require.Equal(t, http.StatusPartialContent, part.Code)
	assert.Equal(t, all[10:], part.Body.Bytes())
	assert.Equal(t, "gzip", part.Header().Get("Content-Encoding"))
	assert.Equal(t, strconv.Itoa(len(all)-10), part.Header().Get("Content-Length"))
	assert.Equal(t, fmt.Sprintf("bytes 10-%d/%d", len(all)-1, len(all)), part.Header().Get("Content-Range"))
	// ... and a part of the other one must not be added to it
	other := send(h, "GET", path, "Range", "bytes=10-", "If-Range", etag)
	assert.Equal(t, http.StatusOK, other.Code)
	assert.Equal(t, script, other.Body.String())
	assert.Equal(t, script[10:20], send(h, "GET", path, "Range", "bytes=10-19").Body.String())
	beyond := send(h, "GET", path, "Accept-Encoding", "gzip", "Range", "bytes=9999999-")
	assert.Equal(t, http.StatusRequestedRangeNotSatisfiable, beyond.Code)
	assert.Empty(t, beyond.Header().Get("Content-Encoding"))

	// Images are compressed already, and tiny files only get larger
	for _, path := range []string{"/logo.png", "/assets/index-abc123.css"} {
		w := send(h, "GET", path, "Accept-Encoding", "gzip")
		assert.Empty(t, w.Header().Get("Content-Encoding"), path)
		assert.Empty(t, w.Header().Get("Vary"), path)
	}
	// The app for another path too
	files["index.html"] = &fstest.MapFile{Data: []byte(strings.Repeat(page, 10))}
	w := send(site(t, files), "GET", "/login", "Accept-Encoding", "gzip")
	assert.Equal(t, strings.Repeat(page, 10), unpack(w.Body.Bytes()))
	assert.Equal(t, "no-cache", w.Header().Get("Cache-Control"))
}

// A page in the place of an old script would be an error that is hard to understand.
func TestDashboard_AssetsThatAreGone(t *testing.T) {
	h := site(t, built())
	for _, path := range []string{"/assets", "/assets/", "/assets/index-old.js", "/assets/.hidden", "/assets/x/y.css"} {
		w := send(h, "GET", path)
		assert.Equal(t, http.StatusNotFound, w.Code, path)
		assert.JSONEq(t, `{"error":"not found"}`, w.Body.String(), path)
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"), path)
	}
}

func TestDashboard_NotForPrograms(t *testing.T) {
	h := site(t, built())
	for request, want := range map[string]int{
		"GET /api": 404, "GET /api/": 404, "GET /api/nope": 404, "GET /v1": 404, "GET /v1/nope": 404, "HEAD /api/nope": 404,
		"GET /health/": 404, "GET /health/nope": 404, "GET /metrics": 404, "GET /metrics/ingest": 404, "GET /debug/pprof/": 404,
		// However they are written
		"GET /API/nope": 404, "GET //api/nope": 404, "GET /%61pi/nope": 404, "GET /api%2fnope": 404, "GET /x/../api/nope": 404,
		"GET /./api/nope": 404, "GET /../go.mod": 404, "GET /%2e%2e/go.mod": 404, "GET /assets/..%2findex.html": 404,
		"GET /api/../login": 404,
		// Only GET and HEAD, and a route with another method is still a route
		"POST /": 404, "POST /login": 404, "PUT /api/nope": 404, "DELETE /logo.png": 404, "OPTIONS /": 404,
		"GET /api/v1/auth/login": 405, "HEAD /health": 405, "POST /health": 405, "GET /api/v1/rules": 401,
	} {
		method, path, _ := strings.Cut(request, " ")
		w := send(h, method, path)
		assert.Equal(t, want, w.Code, request)
		assert.NotContains(t, w.Body.String(), page, request)
		if want != http.StatusUnauthorized {
			assert.Equal(t, "application/json", w.Header().Get("Content-Type"), request)
		}
	}
}

func TestDashboard_NotBuilt(t *testing.T) {
	dashboard, err := NewDashboard(fstest.MapFS{".gitkeep": {}})
	require.NoError(t, err)
	assert.False(t, dashboard.Built())
	h := site(t, fstest.MapFS{".gitkeep": {}})
	for _, path := range []string{"/", "/login"} {
		w := send(h, "GET", path)
		assert.Equal(t, http.StatusNotFound, w.Code, path)
		assert.Equal(t, "text/plain; charset=utf-8", w.Header().Get("Content-Type"), path)
		assert.Contains(t, w.Body.String(), "without the dashboard", path)
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"), path)
	}
	assert.Equal(t, http.StatusTeapot, send(h, "GET", "/health").Code)
	assert.JSONEq(t, `{"error":"not found"}`, send(h, "GET", "/api/nope").Body.String())
}

func TestFallback_FollowsItsRule(t *testing.T) {
	rt := New(testConfig(t))
	rt.Handle("GET", Fallback, User(), ok)
	h, err := rt.Build()
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, send(h, "GET", "/").Code)

	rt.Handle("GET", Fallback, Access{}, ok)
	_, err = rt.Build()
	assert.ErrorContains(t, err, "GET /* has no access rule")
}

func TestContentPolicy(t *testing.T) {
	policy := map[string]string{}
	for _, directive := range strings.Split(send(site(t, built()), "GET", "/").Header().Get("Content-Security-Policy"), ";") {
		name, sources, _ := strings.Cut(strings.TrimSpace(directive), " ")
		policy[name] = sources
	}
	assert.Equal(t, map[string]string{
		"default-src":     "'self'",
		"script-src":      "'self'",
		"style-src":       "'self' 'unsafe-inline'",
		"img-src":         "'self' data:",
		"connect-src":     "'self'",
		"object-src":      "'none'",
		"base-uri":        "'none'",
		"form-action":     "'self'",
		"frame-ancestors": "'none'",
	}, policy)
}
