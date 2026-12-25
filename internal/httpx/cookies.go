package httpx

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CSRFCookieName is the cookie that a client must repeat in a header.
const CSRFCookieName = "csrf_token"

// ParsePublicURL checks the setting server.public_url, the address that users open,
// and returns it as browsers write an origin: in lower case, without a slash at the
// end or the usual port. It may be empty. The error does not contain the value,
// which could have a password in it.
func ParsePublicURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("must be a scheme and a host, such as https://argus.example.com")
	}
	host := strings.ToLower(u.Host)
	host = strings.TrimSuffix(host, map[string]string{"http": ":80", "https": ":443"}[u.Scheme])
	return u.Scheme + "://" + strings.TrimSuffix(host, ":"), nil
}

// CookiePolicy makes and reads the cookies of a login. PublicURL decides whether
// they are for https only. The connection cannot, since a proxy may handle TLS.
type CookiePolicy struct {
	PublicURL string // as ParsePublicURL returns it
}

func (p CookiePolicy) https() bool { return strings.HasPrefix(p.PublicURL, "https://") }

// refreshName has over https a prefix that makes browsers refuse the cookie unless
// this very host has set it, over https. So nobody else can plant one.
func (p CookiePolicy) refreshName() string {
	if p.https() {
		return "__Host-refresh_token"
	}
	return "refresh_token"
}

// RefreshCookie holds a refresh token for at least a second.
func (p CookiePolicy) RefreshCookie(value string, ttl time.Duration) *http.Cookie {
	return &http.Cookie{
		Name:     p.refreshName(),
		Value:    value,
		Path:     "/", // the prefix requires it, and no Domain
		HttpOnly: true,
		Secure:   p.https(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   max(1, int(ttl.Seconds())),
	}
}

// ClearRefreshCookie makes the browser drop the refresh token.
func (p CookiePolicy) ClearRefreshCookie() *http.Cookie {
	c := p.RefreshCookie("", 0)
	c.MaxAge = -1
	return c
}

// ReadRefresh returns the refresh token, or "" if there is none. Over https it does
// not look at a cookie without the prefix.
func (p CookiePolicy) ReadRefresh(r *http.Request) string {
	c, err := r.Cookie(p.refreshName())
	if err != nil {
		return ""
	}
	return c.Value
}

// CSRFCookie holds a CSRF token for 12 hours. Scripts can read it.
func (p CookiePolicy) CSRFCookie(token string) *http.Cookie {
	return &http.Cookie{
		Name:     CSRFCookieName,
		Value:    token,
		Path:     "/api/v1/auth",
		Secure:   p.https(),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   12 * 3600,
	}
}
