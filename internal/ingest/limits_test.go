package ingest

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/argusxdr/argus/internal/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newLimitedRouter mounts the routes with nothing behind them, so that a request
// that is not limited gets 401 or 503. All of it is as NewQueryHandler sets it up.
func newLimitedRouter(t *testing.T, trusted ...string) http.Handler {
	return newRouter(t, NewQueryHandler(nil, nil, nil), server.Config{TrustedProxies: trusted})
}

func requestFrom(h http.Handler, remoteAddr, path string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, nil)
	req.RemoteAddr = remoteAddr
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "csrf"})
	req.Header.Set("X-CSRF-Token", "csrf")
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestRoutes_LimitedByClient(t *testing.T) {
	h := newLimitedRouter(t)
	for path, limit := range map[string]int{"/api/v1/auth/login": 5, "/api/v1/auth/mfa/challenge": 5,
		"/api/v1/auth/setup": 5, "/api/v1/invite/{n}/accept": 5, "/api/v1/auth/refresh": 30, "/api/v1/auth/logout": 60} {
		t.Run(path, func(t *testing.T) {
			passed := http.StatusServiceUnavailable
			if path == "/api/v1/auth/logout" {
				passed = http.StatusOK // there is nothing to end
			}
			send := func(n int, remoteAddr string) int {
				p := path
				if p == "/api/v1/invite/{n}/accept" {
					p = "/api/v1/invite/" + strconv.Itoa(n) + "/accept"
				}
				// Nothing that the client can vary gets it another allowance
				v := strconv.Itoa(n)
				w := requestFrom(h, remoteAddr, p, "X-Forwarded-For", "203.0.113."+v, "X-Real-IP", "203.0.113."+v,
					"Forwarded", "for=203.0.113."+v, "Cookie", "csrf_token=csrf; refresh_token="+v)
				if w.Code == http.StatusTooManyRequests {
					assert.Empty(t, w.Header().Values("Set-Cookie"))
				}
				return w.Code
			}
			for n := range limit {
				require.Equal(t, passed, send(n, "192.0.2.1:"+strconv.Itoa(1000+n)))
			}
			assert.Equal(t, http.StatusTooManyRequests, send(limit, "192.0.2.1:2000"))
			assert.Equal(t, passed, send(limit, "192.0.2.2:2000"), "another client")

			for n := range limit {
				require.Equal(t, passed, send(n, "[2001:db8:0:1::"+strconv.Itoa(n)+"]:1000"))
			}
			assert.Equal(t, http.StatusTooManyRequests, send(limit, "[2001:db8:0:1:ffff::1]:1000"), "same /64")
			assert.Equal(t, passed, send(limit, "[2001:db8:0:2::1]:1000"), "another /64")
		})
	}
}

func TestRoutes_LimitedBehindAProxy(t *testing.T) {
	const login = "/api/v1/auth/login"
	for name, tc := range map[string]struct {
		first, second string // X-Forwarded-For
		shared        bool
	}{
		"two clients":              {"203.0.113.1", "203.0.113.2", false},
		"forged start":             {"1.1.1.1, 203.0.113.1", "2.2.2.2, 203.0.113.1", true},
		"clients that are unknown": {"unknown", "203.0.113.1:4711", true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newLimitedRouter(t, "10.0.0.0/8")
			for range 5 {
				require.Equal(t, http.StatusServiceUnavailable,
					requestFrom(h, "10.0.0.1:1", login, "X-Forwarded-For", tc.first).Code)
			}
			want := http.StatusServiceUnavailable
			if tc.shared {
				want = http.StatusTooManyRequests
			}
			assert.Equal(t, want, requestFrom(h, "10.0.0.1:1", login, "X-Forwarded-For", tc.second).Code)
		})
	}
}

// A page of another site must not use up what its visitors are allowed, or sign
// them in to somebody else's account.
func TestRoutes_OtherSitesAreRefusedBeforeTheLimit(t *testing.T) {
	h := newLimitedRouter(t)
	for _, path := range []string{"/api/v1/auth/refresh", "/api/v1/auth/login", "/api/v1/auth/logout", "/api/v1/invite/x/accept"} {
		for range 100 {
			require.Equal(t, http.StatusForbidden, requestFrom(h, "192.0.2.1:1", path, "Sec-Fetch-Site", "cross-site").Code)
		}
		assert.NotContains(t, []int{http.StatusForbidden, http.StatusTooManyRequests},
			requestFrom(h, "192.0.2.1:1", path, "Sec-Fetch-Site", "same-origin").Code, path)
		assert.NotContains(t, []int{http.StatusForbidden, http.StatusTooManyRequests},
			requestFrom(h, "192.0.2.1:1", path).Code, "%s, not a browser", path)
	}
}

func TestCSRFToken_SameInHeaderCookieAndBody(t *testing.T) {
	w := httptest.NewRecorder()
	newLimitedRouter(t).ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/auth/csrf-token", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Len(t, w.Result().Cookies(), 1)
	token := w.Result().Cookies()[0].Value
	assert.NotEmpty(t, token)
	assert.Equal(t, token, w.Header().Get("X-CSRF-Token"))
	assert.JSONEq(t, `{"csrf_token":"`+token+`"}`, w.Body.String())
}
