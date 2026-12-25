package ingest

import (
	"errors"
	"net/http"
	"strings"
)

// maxSmallBody is far more than any request about accounts or rules needs.
const maxSmallBody = 64 << 10

// hasSmallBody reports whether the route is for logins, invites, users, detection
// rules, apps or API keys. The bodies of these are limited by limitBody, whoever may call them.
func hasSmallBody(pattern string) bool {
	for _, path := range []string{"/api/v1/auth", "/api/v1/invite", "/api/v1/users", "/api/v1/rules",
		"/api/v1/apps", "/api/v1/api-keys"} {
		if pattern == path || strings.HasPrefix(pattern, path+"/") {
			return true
		}
	}
	return false
}

// limitBody refuses a request that announces a body over maxSmallBody. If the size
// is not known, reading stops there with an error, which is for badBody or badRule.
func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxSmallBody {
			badBody(w, &http.MaxBytesError{Limit: maxSmallBody})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxSmallBody)
		next.ServeHTTP(w, r)
	})
}

// badBody answers a request whose body could not be read or decoded.
func badBody(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		jsonError(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	jsonError(w, "invalid request body", http.StatusBadRequest)
}

// badRule is badBody for a detection rule. It says what is wrong with the JSON, which
// the rule editor shows.
func badRule(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		badBody(w, err)
		return
	}
	jsonError(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
}
