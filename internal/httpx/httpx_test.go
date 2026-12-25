package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestClientIP(t *testing.T) {
	proxies := []string{"10.0.0.0/8", "fd00::/8"}
	for name, tc := range map[string]struct {
		trusted   []string
		peer      string
		forwarded []string
		ip, key   string
	}{
		"direct":                    {nil, "203.0.113.1:99", nil, "203.0.113.1", "203.0.113.1"},
		"forged":                    {nil, "203.0.113.1:99", []string{"1.1.1.1"}, "203.0.113.1", "203.0.113.1"},
		"forged, not from a proxy":  {proxies, "203.0.113.1:99", []string{"1.1.1.1"}, "203.0.113.1", "203.0.113.1"},
		"behind a proxy":            {proxies, "10.0.0.1:99", []string{"203.0.113.1"}, "203.0.113.1", "203.0.113.1"},
		"right-most not trusted":    {proxies, "10.0.0.1:99", []string{"1.1.1.1, 203.0.113.1, 10.0.0.2"}, "203.0.113.1", "203.0.113.1"},
		"several headers":           {proxies, "10.0.0.1:99", []string{"1.1.1.1", "203.0.113.1", "10.0.0.2"}, "203.0.113.1", "203.0.113.1"},
		"garbage before the client": {proxies, "10.0.0.1:99", []string{"x, 203.0.113.1"}, "203.0.113.1", "203.0.113.1"},
		"garbage after the client":  {proxies, "10.0.0.1:99", []string{"203.0.113.1, x"}, "", "unknown@10.0.0.1"},
		"with a port":               {proxies, "10.0.0.1:99", []string{"203.0.113.1:80"}, "", "unknown@10.0.0.1"},
		// Users inside a trusted range can name any address
		"user in a trusted range":   {proxies, "10.0.0.1:99", []string{"1.1.1.1, 10.0.0.9"}, "1.1.1.1", "1.1.1.1"},
		"only proxies":              {proxies, "10.0.0.1:99", []string{"10.0.0.7"}, "", "unknown@10.0.0.1"},
		"proxy names nobody":        {proxies, "10.0.0.1:99", nil, "", "unknown@10.0.0.1"},
		"mapped peer":               {proxies, "[::ffff:10.0.0.1]:99", []string{"::ffff:203.0.113.1"}, "203.0.113.1", "203.0.113.1"},
		"mapped proxy in the chain": {proxies, "10.0.0.1:99", []string{"203.0.113.1, ::ffff:10.0.0.2"}, "203.0.113.1", "203.0.113.1"},
		"IPv6":                      {nil, "[2001:db8:1:2:3:4:5:6]:99", nil, "2001:db8:1:2:3:4:5:6", "2001:db8:1:2::/64"},
		"IPv6 behind a proxy":       {proxies, "[fd00::1]:99", []string{"2001:db8:1:2::9"}, "2001:db8:1:2::9", "2001:db8:1:2::/64"},
		"IPv6 with a zone":          {nil, "[fe80::1%eth0]:99", nil, "fe80::1%eth0", "fe80::/64"},
		"no address":                {nil, "@", nil, "", "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr = tc.peer
			req.Header["X-Forwarded-For"] = tc.forwarded
			req.Header.Set("X-Real-IP", "9.9.9.9")
			ClientIP(tc.trusted)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.ip, RequestIP(r))
				assert.Equal(t, tc.key, ClientKey(r))
			})).ServeHTTP(httptest.NewRecorder(), req)
		})
	}
}

func TestParseTrustedProxies(t *testing.T) {
	got, err := ParseTrustedProxies([]string{"10.1.2.3/8, 192.0.2.1", " ", "::1 ::ffff:172.16.0.0/108", "::ffff:192.0.2.2"})
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.0/8", "192.0.2.1/32", "::1/128", "172.16.0.0/12", "192.0.2.2/32"}, got)

	for _, bad := range []string{"proxy", "10.0.0.0/33", "10.0.0.1:80", "fe80::1%eth0", "0.0.0.0/0", "::/0", "::ffff:0:0/95", "::ffff:0:0/96", "10.0.0.0/8;::1"} {
		_, err := ParseTrustedProxies([]string{"10.0.0.0/8", bad})
		assert.ErrorContains(t, err, bad)
		assert.Panics(t, func() { ClientIP([]string{bad}) }, bad)
	}
}

func TestBroadRanges(t *testing.T) {
	assert.Equal(t, []string{"10.0.0.0/8", "192.168.0.0/16", "0.0.0.0/1", "fd00::/8", "2001:db8::/48"}, BroadRanges([]string{
		"10.0.0.0/8", "10.0.0.5/32", "10.1.2.0/24", "192.168.0.0/16", "0.0.0.0/1", "fd00::/8", "2001:db8::/48", "fd00:1::/64", "::1/128"}))
}

func TestWarnProxies(t *testing.T) {
	const ignored, unknown = "ignored a forwarding header", "cannot tell which client"
	for name, tc := range map[string]struct {
		trusted                    []string
		method, peer, header, want string
		value                      string
	}{
		"no proxies set":       {nil, "GET", "10.0.0.1:1", "X-Forwarded-For", ignored, "1.1.1.1"},
		"no proxies, real IP":  {nil, "GET", "10.0.0.1:1", "X-Real-Ip", ignored, "1.1.1.1"},
		"another proxy":        {[]string{"10.0.0.2"}, "GET", "10.0.0.1:1", "X-Forwarded-For", ignored, "1.1.1.1"},
		"no header":            {nil, "POST", "10.0.0.1:1", "Accept", "", "x"},
		"works":                {[]string{"10.0.0.1"}, "POST", "10.0.0.1:1", "X-Forwarded-For", "", "1.1.1.1"},
		"proxy names nobody":   {[]string{"10.0.0.1"}, "POST", "10.0.0.1:1", "Accept", unknown, "x"},
		"check by the proxy":   {[]string{"10.0.0.1"}, "GET", "10.0.0.1:1", "Accept", "", "x"},
		"proxy adds the port":  {[]string{"10.0.0.1"}, "POST", "10.0.0.1:1", "X-Forwarded-For", unknown, "1.1.1.1:5"},
		"clients are in range": {[]string{"10.0.0.0/8"}, "POST", "10.0.0.1:1", "X-Forwarded-For", unknown, "10.0.0.9"},
	} {
		t.Run(name, func(t *testing.T) {
			core, logs := observer.New(zap.WarnLevel)
			h := ClientIP(tc.trusted)(WarnProxies(tc.trusted, zap.New(core))(http.NotFoundHandler()))
			for range 3 {
				req := httptest.NewRequest(tc.method, "/", nil)
				req.RemoteAddr = tc.peer
				req.Header.Set(tc.header, tc.value)
				h.ServeHTTP(httptest.NewRecorder(), req)
			}
			if tc.want == "" {
				assert.Empty(t, logs.All())
				return
			}
			require.Len(t, logs.All(), 1)
			assert.Contains(t, logs.All()[0].Message, tc.want)
			assert.Equal(t, "10.0.0.1", logs.All()[0].ContextMap()["address"])
		})
	}
}

func TestParsePublicURL(t *testing.T) {
	for raw, want := range map[string]string{"": "", "https://argus.example.com": "https://argus.example.com",
		"HTTPS://argus.example.com:8443/": "https://argus.example.com:8443", "http://[::1]:8080": "http://[::1]:8080",
		// As browsers write it in Origin
		"https://Argus.Example.com:443": "https://argus.example.com", "http://a:80/": "http://a", "https://a:80": "https://a:80",
		"https://[::1]:443": "https://[::1]", "https://a:": "https://a"} {
		got, err := ParsePublicURL(raw)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, bad := range []string{"argus.example.com", "ftp://a", "https://", "https://:443", "https://a/argus", "https://a?b",
		"https://a#b", "https://u:hunter2@a", "https://u:hunter2@a b"} {
		_, err := ParsePublicURL(bad)
		require.Error(t, err, bad)
		assert.NotContains(t, err.Error(), "hunter2")
	}
}

func TestCookiePolicy(t *testing.T) {
	https, plain := CookiePolicy{PublicURL: "https://argus.example.com"}, CookiePolicy{}
	c := https.RefreshCookie("secret", time.Hour)
	assert.Equal(t, "__Host-refresh_token=secret; Path=/; Max-Age=3600; HttpOnly; Secure; SameSite=Lax", c.String())
	assert.Equal(t, "__Host-refresh_token=; Path=/; Max-Age=0; HttpOnly; Secure; SameSite=Lax", https.ClearRefreshCookie().String())
	for _, p := range []CookiePolicy{plain, {PublicURL: "http://argus.example.com"}} {
		assert.Equal(t, "refresh_token=secret; Path=/; Max-Age=1; HttpOnly; SameSite=Lax", p.RefreshCookie("secret", 0).String())
		assert.Equal(t, "refresh_token=; Path=/; Max-Age=0; HttpOnly; SameSite=Lax", p.ClearRefreshCookie().String())
		assert.Equal(t, "csrf_token=t; Path=/api/v1/auth; Max-Age=43200; SameSite=Strict", p.CSRFCookie("t").String())
	}
	assert.Equal(t, "csrf_token=t; Path=/api/v1/auth; Max-Age=43200; Secure; SameSite=Strict", https.CSRFCookie("t").String())

	req := httptest.NewRequest("POST", "/", nil)
	req.AddCookie(&http.Cookie{Name: "refresh_token", Value: "planted"})
	assert.Equal(t, "planted", plain.ReadRefresh(req))
	assert.Empty(t, https.ReadRefresh(req))
	req.AddCookie(&http.Cookie{Name: "__Host-refresh_token", Value: "real"})
	assert.Equal(t, "real", https.ReadRefresh(req))
}
