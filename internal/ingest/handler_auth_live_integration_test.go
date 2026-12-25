//go:build integration

package ingest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sessionsPath = "/api/v1/auth/sessions"

// call sends a request without a body and returns the status.
func (e *mfaEnv) call(method, path, bearer string) int {
	e.t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "csrf"})
	req.Header.Set("X-CSRF-Token", "csrf")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	return w.Code
}

func (e *mfaEnv) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.db.Exec(context.Background(), sql, args...)
	require.NoError(e.t, err)
}

// signIn logs in and returns both tokens.
func (e *mfaEnv) signIn(headers ...string) (access, refresh string) {
	e.t.Helper()
	body := `{"email":"user@example.com","password":"` + mfaTestPassword + `"}`
	req := httptest.NewRequest("POST", "/api/v1/auth/login", strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "csrf"})
	req.Header.Set("X-CSRF-Token", "csrf")
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	require.Equal(e.t, http.StatusOK, w.Code, w.Body.String())
	return tokensOf(e.t, w)
}

func tokensOf(t *testing.T, w *httptest.ResponseRecorder) (access, refresh string) {
	t.Helper()
	var body struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	for _, c := range w.Result().Cookies() {
		if c.Name == "refresh_token" {
			refresh = c.Value
		}
	}
	return body.AccessToken, refresh
}

// refresh returns the status and, if it is 200, both new tokens.
func (e *mfaEnv) refresh(cookie string) (status int, access, refresh string) {
	e.t.Helper()
	req := httptest.NewRequest("POST", "/api/v1/auth/refresh", nil)
	req.AddCookie(&http.Cookie{Name: "refresh_token", Value: cookie})
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		assert.NotContains(e.t, w.Body.String(), "access_token")
		return w.Code, "", ""
	}
	access, refresh = tokensOf(e.t, w)
	return w.Code, access, refresh
}

// What ends a session, and the state of the account, in the database.
var deadSessions = map[string]string{
	"revoked":        `UPDATE sessions SET revoked_at = now()`,
	"expired":        `UPDATE sessions SET expires_at = now() - interval '1 second'`,
	"idle":           `UPDATE sessions SET last_used_at = now() - interval '12 hours 1 second'`,
	"gone":           `DELETE FROM sessions`,
	"suspended user": `UPDATE users SET status = 'suspended'`,
}

func TestSession_DeadOnesGet401(t *testing.T) {
	for name, sql := range deadSessions {
		t.Run(name, func(t *testing.T) {
			e := newMFAEnv(t)
			access, cookie := e.signIn()
			e.exec(sql)
			assert.Equal(t, http.StatusUnauthorized, e.call("GET", sessionsPath, access), "access token")
			status, _, _ := e.refresh(cookie)
			assert.Equal(t, http.StatusUnauthorized, status, "refresh")
		})
	}
}

// The first request puts the session in the cache.
func TestSession_EndsAtOnce(t *testing.T) {
	for name, end := range map[string]func(e *mfaEnv, access, other string) (ended string){
		"logout": func(e *mfaEnv, access, _ string) string {
			require.Equal(e.t, http.StatusOK, e.call("POST", "/api/v1/auth/logout", access))
			return access
		},
		"revoke one": func(e *mfaEnv, access, other string) string {
			claims, err := e.svc.TokenMgr.VerifyAccessToken(other)
			require.NoError(e.t, err)
			require.Equal(e.t, http.StatusNoContent, e.call("DELETE", sessionsPath+"/"+claims.SessionID, access))
			return other
		},
		"revoke others": func(e *mfaEnv, access, other string) string {
			require.Equal(e.t, http.StatusOK, e.call("DELETE", sessionsPath, access))
			return other
		},
		"mfa on": func(e *mfaEnv, access, other string) string {
			e.enable(access)
			return other
		},
		"sixth login": func(e *mfaEnv, access, _ string) string {
			for range 4 {
				e.signIn()
			}
			return access
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMFAEnv(t)
			access, _ := e.signIn()
			other, _ := e.signIn()
			require.Equal(t, http.StatusOK, e.call("GET", sessionsPath, access))
			require.Equal(t, http.StatusOK, e.call("GET", sessionsPath, other))
			ended := end(e, access, other)
			assert.Equal(t, http.StatusUnauthorized, e.call("GET", sessionsPath, ended))
			if ended == other {
				assert.Equal(t, http.StatusOK, e.call("GET", sessionsPath, access), "the other session")
			}
		})
	}
}

func TestSession_StoreFailureGets503(t *testing.T) {
	e := newMFAEnv(t)
	access, cookie := e.signIn()
	e.db.Close()

	assert.Equal(t, http.StatusServiceUnavailable, e.call("GET", sessionsPath, access), "access token")
	status, _, _ := e.refresh(cookie)
	assert.Equal(t, http.StatusServiceUnavailable, status, "refresh")
	status, _ = e.post("login", "", map[string]string{"email": "user@example.com", "password": mfaTestPassword})
	assert.Equal(t, http.StatusServiceUnavailable, status, "login")
	status, _ = e.post("setup", "", map[string]string{"email": "a@example.com", "password": mfaTestPassword})
	assert.Equal(t, http.StatusServiceUnavailable, status, "setup")
	assert.Equal(t, http.StatusServiceUnavailable, e.call("GET", "/api/v1/invite/token", ""), "invite")
	assert.Equal(t, http.StatusServiceUnavailable, e.call("POST", "/api/v1/auth/logout", access), "logout")
}

func TestLogin_ClientAddress(t *testing.T) {
	e := newMFAEnv(t)
	for header, want := range map[string]*string{
		"203.0.113.7":            ptr("203.0.113.7/32"),
		"203.0.113.7, 10.0.0.1":  ptr("10.0.0.1/32"),
		"203.0.113.7, 192.0.2.1": ptr("203.0.113.7/32"),
		"unknown":                nil,
		"fe80::1%eth0":           ptr("fe80::1/128"),
		"2001:db8:1:2:3:4:5:6":   ptr("2001:db8:1:2:3:4:5:6/128"),
		"":                       nil,
	} {
		access, _ := e.signIn("X-Forwarded-For", header)
		claims, err := e.svc.TokenMgr.VerifyAccessToken(access)
		require.NoError(t, err)
		var got *string
		require.NoError(t, e.db.QueryRow(context.Background(),
			`SELECT ip_address::text FROM sessions WHERE id = $1`, claims.SessionID).Scan(&got))
		assert.Equal(t, want, got, header)
		require.NoError(t, e.db.QueryRow(context.Background(),
			`SELECT ip_address::text FROM audit_log ORDER BY timestamp DESC LIMIT 1`).Scan(&got))
		assert.Equal(t, want, got, "audit log, %s", header)
	}
}

// logout signs out with a refresh cookie, an access token, or neither.
func (e *mfaEnv) logout(access, cookie string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest("POST", "/api/v1/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "csrf"})
	req.Header.Set("X-CSRF-Token", "csrf")
	if access != "" {
		req.Header.Set("Authorization", "Bearer "+access)
	}
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "refresh_token", Value: cookie})
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	return w
}

func TestLogout(t *testing.T) {
	e := newMFAEnv(t)
	victim, _ := e.signIn()
	claims, err := e.svc.TokenMgr.VerifyAccessToken(victim)
	require.NoError(t, err)
	// As the access token of the victim, but expired
	expired, err := jwt.ParseWithClaims(victim, &auth.Claims{}, nil, jwt.WithoutClaimsValidation())
	require.ErrorIs(t, err, jwt.ErrTokenUnverifiable)
	expired.Claims.(*auth.Claims).ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Hour))
	old, err := expired.SignedString(e.key)
	require.NoError(t, err)
	mfaToken, err := e.svc.TokenMgr.IssueMFAToken(&auth.User{ID: claims.UserID})
	require.NoError(t, err)

	nothing := e.logout("", "")
	for name, w := range map[string]*httptest.ResponseRecorder{
		"unknown cookie":        e.logout("", "made up"),
		"session ID as cookie":  e.logout("", claims.SessionID),
		"expired access token":  e.logout(old, ""),
		"MFA token":             e.logout(mfaToken, ""),
		"no token":              e.logout("made up", ""),
		"token without a proof": e.logout(victim[:strings.LastIndex(victim, ".")+1], ""),
	} {
		assert.Equal(t, http.StatusOK, w.Code, name)
		assert.Equal(t, nothing.Body.String(), w.Body.String(), name)
		assert.Equal(t, nothing.Header(), w.Header(), name)
	}
	require.Equal(t, http.StatusOK, e.call("GET", sessionsPath, victim), "somebody else ended the session")

	access, cookie := e.signIn()
	_, _, next := e.refresh(cookie)
	w := e.logout(old, next)
	assert.Equal(t, nothing.Body.String(), w.Body.String())
	assert.Equal(t, nothing.Header(), w.Header())
	require.Len(t, w.Result().Cookies(), 1)
	assert.Negative(t, w.Result().Cookies()[0].MaxAge)
	assert.Equal(t, http.StatusUnauthorized, e.call("GET", sessionsPath, access))
	status, _, _ := e.refresh(next)
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Equal(t, http.StatusOK, e.call("GET", sessionsPath, victim))
}

// If the session goes on, the browser has to keep what it needs to try again.
func TestLogout_FailedOneCanBeRepeated(t *testing.T) {
	e := newMFAEnv(t)
	access, cookie := e.signIn()
	for name, bearer := range map[string]string{"cookie only": "", "with access token": access} {
		e.exec(`ALTER TABLE sessions RENAME TO sessions_away`)
		w := e.logout(bearer, cookie)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code, name)
		assert.Empty(t, w.Header().Values("Set-Cookie"), name)
		e.exec(`ALTER TABLE sessions_away RENAME TO sessions`)
	}
	w := e.logout("", cookie)
	assert.Equal(t, http.StatusOK, w.Code)
	require.Len(t, w.Result().Cookies(), 1)
	assert.Negative(t, w.Result().Cookies()[0].MaxAge)
	status, _, _ := e.refresh(cookie)
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Zero(t, e.liveSessions())
}

func TestAudit_ShowsPlainAddresses(t *testing.T) {
	e := newMFAEnv(t)
	e.signIn("X-Forwarded-For", "203.0.113.7")
	ctx, store := context.Background(), auth.NewPgAuditStore(e.db)
	all, err := store.GetEntries(ctx, nil, 10, 0)
	require.NoError(t, err)
	byAction, err := store.GetEntriesByAction(ctx, auth.ActionLogin, 10, 0)
	require.NoError(t, err)
	e.exec(`UPDATE audit_log SET user_id = $1`, e.userID)
	byUser, err := store.GetEntriesByUser(ctx, e.userID, 10, 0)
	require.NoError(t, err)
	for _, entries := range [][]*auth.AuditLogEntry{all, byAction, byUser} {
		require.Len(t, entries, 1)
		assert.Equal(t, "203.0.113.7", entries[0].IPAddress)
	}
}

func ptr(s string) *string { return &s }

func TestLogin_RefusedOneEndsNoOtherSession(t *testing.T) {
	e := newMFAEnv(t)
	for range 5 {
		e.signIn()
	}
	hook := func() {
		e.exec(`UPDATE users SET password_hash = 'new'`)
	}
	e.beforeSave(&hook)
	status, _ := e.post("login", "", map[string]string{"email": "user@example.com", "password": mfaTestPassword})
	require.Equal(t, http.StatusUnauthorized, status)
	assert.Equal(t, 5, e.liveSessions())
}

func TestLogin_LimitCountsLiveSessionsOnly(t *testing.T) {
	e := newMFAEnv(t)
	e.signIn()
	e.exec(`UPDATE sessions SET created_at = now() - interval '3 hours'`) // the oldest live one
	first, _ := e.signIn()
	e.exec(`UPDATE sessions SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 second'
		WHERE created_at > now() - interval '1 hour'`)
	for range 4 {
		e.signIn()
	}
	assert.Equal(t, http.StatusUnauthorized, e.call("GET", sessionsPath, first), "expired")
	var live int
	require.NoError(t, e.db.QueryRow(context.Background(),
		`SELECT count(*) FROM sessions WHERE revoked_at IS NULL AND expires_at > now()`).Scan(&live))
	assert.Equal(t, 5, live, "an expired session took a place")

	e.signIn()
	require.NoError(t, e.db.QueryRow(context.Background(), `SELECT count(*) FROM sessions
		WHERE revoked_at IS NOT NULL AND created_at < now() - interval '150 minutes'`).Scan(&live))
	assert.Equal(t, 1, live, "the sixth must end the oldest")
}

// Two tabs share one cookie. Whichever answer the browser handles last, the
// cookie it is left with must go on working.
func TestRefresh_TwoTabsAtOnce(t *testing.T) {
	e := newMFAEnv(t)
	_, cookie := e.signIn()

	const tabs = 8
	cookies := make([]string, tabs)
	var wg sync.WaitGroup
	for i := range tabs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, access, next := e.refresh(cookie)
			assert.Equal(t, http.StatusOK, status)
			assert.Equal(t, http.StatusOK, e.call("GET", sessionsPath, access))
			cookies[i] = next
		}()
	}
	wg.Wait()

	// Long after, every tab still holds the current cookie
	e.exec(`UPDATE session_used_tokens SET used_at = used_at - interval '1 hour'`)
	for _, c := range cookies[1:] {
		assert.Equal(t, cookies[0], c)
	}
	assert.NotEqual(t, cookie, cookies[0])
	status, _, _ := e.refresh(cookies[0])
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, 1, e.liveSessions())
}

// A tab that is a few refreshes behind gets the current cookie too.
func TestRefresh_BehindWithinTheGracePeriod(t *testing.T) {
	e := newMFAEnv(t)
	_, first := e.signIn()
	_, _, second := e.refresh(first)
	_, _, third := e.refresh(second)
	status, _, got := e.refresh(first)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, third, got)
}

func TestRefresh_ReuseEndsTheSession(t *testing.T) {
	for name, rotations := range map[string]int{"after one refresh": 1, "after several": 3} {
		t.Run(name, func(t *testing.T) {
			e := newMFAEnv(t)
			_, stolen := e.signIn()
			access, current := "", stolen
			for range rotations {
				_, access, current = e.refresh(current)
			}
			require.Equal(t, http.StatusOK, e.call("GET", sessionsPath, access))
			e.exec(`UPDATE session_used_tokens SET used_at = used_at - interval '11 seconds'`)

			status, _, _ := e.refresh(stolen)
			assert.Equal(t, http.StatusUnauthorized, status, "the old cookie")
			assert.Zero(t, e.liveSessions())
			assert.Equal(t, http.StatusUnauthorized, e.call("GET", sessionsPath, access), "access token")
			status, _, _ = e.refresh(current)
			assert.Equal(t, http.StatusUnauthorized, status, "the current cookie")
		})
	}
}

// Setup and invites sign the new user in, which takes a session like any other.
func TestNewAccounts_GetASession(t *testing.T) {
	t.Run("invite", func(t *testing.T) {
		e := newMFAEnv(t)
		raw, _, err := auth.NewInviteService(auth.NewPgInviteStore(e.db), nil).
			CreateInvite(context.Background(), "new@example.com", auth.RoleViewer, e.userID)
		require.NoError(t, err)
		w := postJSON(t, e.h, "/api/v1/invite/"+raw+"/accept", "",
			map[string]string{"display_name": "New", "password": uuid.NewString()})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		access, cookie := tokensOf(t, w)
		assert.Equal(t, http.StatusOK, e.call("GET", sessionsPath, access))
		status, _, _ := e.refresh(cookie)
		assert.Equal(t, http.StatusOK, status)
	})
	t.Run("setup", func(t *testing.T) {
		e := newMFAEnv(t)
		e.exec(`DELETE FROM users`)
		w := postJSON(t, e.h, "/api/v1/auth/setup", "", map[string]string{"email": "admin@example.com",
			"password": uuid.NewString(), "display_name": "A", "instance_name": "i", "app_name": "a"})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		access, cookie := tokensOf(t, w)
		assert.Equal(t, http.StatusOK, e.call("GET", sessionsPath, access))
		status, _, _ := e.refresh(cookie)
		assert.Equal(t, http.StatusOK, status)
	})
}
