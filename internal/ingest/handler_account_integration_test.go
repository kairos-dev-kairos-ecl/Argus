//go:build integration

package ingest

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/argusxdr/argus/internal/auth"
)

const newPassword = "another horse battery"

// send makes a request with a JSON body, unless that is "".
func (e *mfaEnv) send(method, path, bearer, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.sendBody(method, path, bearer, strings.NewReader(body))
}

func (e *mfaEnv) sendBody(method, path, bearer string, body io.Reader) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, path, body)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "csrf"})
	req.Header.Set("X-CSRF-Token", "csrf")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	return w
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func (e *mfaEnv) addUser(email, role string) uuid.UUID {
	e.t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(mfaTestPassword), bcrypt.MinCost)
	require.NoError(e.t, err)
	id := uuid.New()
	e.exec(`INSERT INTO users (id, email, display_name, role, password_hash) VALUES ($1, $2, 'Added', $3, $4)`,
		id, email, role, string(hash))
	return id
}

func (e *mfaEnv) tryLogin(email, password string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.send("POST", "/api/v1/auth/login", "", toJSON(e.t, map[string]string{"email": email, "password": password}))
}

func (e *mfaEnv) signInAs(email string) (access, refresh string) {
	e.t.Helper()
	w := e.tryLogin(email, mfaTestPassword)
	require.Equal(e.t, http.StatusOK, w.Code, w.Body.String())
	return tokensOf(e.t, w)
}

func (e *mfaEnv) count(sql string, args ...any) (n int) {
	e.t.Helper()
	require.NoError(e.t, e.db.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

const activeAdmins = `SELECT count(*) FROM users WHERE role = 'admin' AND status = 'active'`

func (e *mfaEnv) invite(email, role string, by uuid.UUID) string {
	e.t.Helper()
	raw, _, err := auth.NewInviteService(auth.NewPgInviteStore(e.db), nil).CreateInvite(context.Background(), email, role, by)
	require.NoError(e.t, err)
	return raw
}

// setters are the requests that set a password. Each returns the request that
// would set this one; prepare has been done.
var setters = map[string]func(e *mfaEnv, password string) *httptest.ResponseRecorder{
	"setup": func(e *mfaEnv, password string) *httptest.ResponseRecorder {
		e.exec(`DELETE FROM users`)
		return e.send("POST", "/api/v1/auth/setup", "", toJSON(e.t, map[string]string{"email": "new@example.com",
			"password": password, "display_name": "A", "instance_name": "i", "app_name": "a"}))
	},
	"invite": func(e *mfaEnv, password string) *httptest.ResponseRecorder {
		return e.send("POST", "/api/v1/invite/"+e.invite("new@example.com", auth.RoleViewer, e.userID)+"/accept", "",
			toJSON(e.t, map[string]string{"display_name": "New", "password": password}))
	},
	"admin": func(e *mfaEnv, password string) *httptest.ResponseRecorder {
		return e.send("POST", "/api/v1/users", e.login(),
			toJSON(e.t, map[string]string{"email": "new@example.com", "display_name": "New", "password": password}))
	},
	"change": func(e *mfaEnv, password string) *httptest.ResponseRecorder {
		return e.send("POST", "/api/v1/auth/password", e.login(),
			toJSON(e.t, map[string]string{"current_password": mfaTestPassword, "new_password": password}))
	},
}

func TestPasswordRules_WhereverOneIsSet(t *testing.T) {
	for name, set := range setters {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newMFAEnv(t)
			for password, reason := range map[string]string{
				strings.Repeat("a", 14): "at least 15 characters",
				strings.Repeat("a", 73): "72 bytes",
				strings.Repeat("😀", 19): "72 bytes",
				breachedPassword:        "breach",
			} {
				w := set(e, password)
				assert.Equal(t, http.StatusBadRequest, w.Code, "%q", password)
				assert.Contains(t, w.Body.String(), reason)
				assert.Zero(t, e.count(`SELECT count(*) FROM users WHERE email = 'new@example.com'`))
			}
			w := set(e, strings.Repeat("😀", 15))
			assert.Less(t, w.Code, 300, w.Body.String())
		})
	}
}

func TestLogin_RefusalsLookTheSame(t *testing.T) {
	e := newMFAEnv(t)
	e.addUser("locked@example.com", auth.RoleViewer)
	e.addUser("suspended@example.com", auth.RoleViewer)
	e.exec(`UPDATE users SET locked_until = now() + interval '1 hour' WHERE email = 'locked@example.com'`)
	e.exec(`UPDATE users SET status = 'suspended' WHERE email = 'suspended@example.com'`)

	want := e.tryLogin("user@example.com", "wrong")
	require.Equal(t, http.StatusUnauthorized, want.Code)
	for _, email := range []string{"nobody@example.com", "nul\x00@example.com", "locked@example.com", "suspended@example.com"} {
		for _, password := range []string{"wrong", mfaTestPassword} {
			w := e.tryLogin(email, password)
			assert.Equal(t, want.Code, w.Code, email)
			assert.Equal(t, want.Body.String(), w.Body.String(), email)
			assert.Equal(t, want.Header(), w.Header(), email)
		}
	}
}

func TestLogin_OldShortPasswordStillWorks(t *testing.T) {
	e := newMFAEnv(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("short"), bcrypt.MinCost)
	require.NoError(t, err)
	e.exec(`UPDATE users SET password_hash = $1`, string(hash))
	w := e.tryLogin("user@example.com", "short")
	require.Equal(t, http.StatusOK, w.Code)
	access, _ := tokensOf(t, w)
	w = e.send("POST", "/api/v1/auth/password", access, `{"current_password":"short","new_password":"`+newPassword+`"}`)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func TestChangePassword(t *testing.T) {
	e := newMFAEnv(t)
	access, cookie := e.signIn()
	other, otherCookie := e.signIn()
	require.Equal(t, http.StatusOK, e.call("GET", sessionsPath, other)) // now cached

	change := func(current string) *httptest.ResponseRecorder {
		return e.send("POST", "/api/v1/auth/password", access,
			toJSON(t, map[string]string{"current_password": current, "new_password": newPassword}))
	}
	for _, wrong := range []string{"", "wrong"} {
		assert.Equal(t, http.StatusForbidden, change(wrong).Code)
	}
	assert.Equal(t, http.StatusOK, e.call("GET", sessionsPath, other), "nothing has changed yet")

	w := change(mfaTestPassword)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, `{"changed":true}`, w.Body.String())

	assert.Equal(t, http.StatusUnauthorized, e.call("GET", sessionsPath, other), "the other session")
	status, _, _ := e.refresh(otherCookie)
	assert.Equal(t, http.StatusUnauthorized, status, "its cookie")
	assert.Equal(t, http.StatusOK, e.call("GET", sessionsPath, access), "this session")
	status, _, _ = e.refresh(cookie)
	assert.Equal(t, http.StatusOK, status, "its cookie")

	assert.Equal(t, http.StatusUnauthorized, e.tryLogin("user@example.com", mfaTestPassword).Code)
	assert.Equal(t, http.StatusOK, e.tryLogin("user@example.com", newPassword).Code)
	assert.Equal(t, 1, e.count(`SELECT count(*) FROM audit_log WHERE action = 'password_change' AND user_id = $1`, e.userID))
	assert.Zero(t, e.count(`SELECT count(*) FROM audit_log WHERE detail::text LIKE '%horse%'`))
}

func TestChangePassword_Refused(t *testing.T) {
	e := newMFAEnv(t)
	access := e.login()
	body := toJSON(t, map[string]string{"current_password": mfaTestPassword, "new_password": newPassword})

	assert.Equal(t, http.StatusUnauthorized, e.send("POST", "/api/v1/auth/password", "", body).Code, "nobody")
	req := httptest.NewRequest("POST", "/api/v1/auth/password", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+access)
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code, "no CSRF token")
	assert.Equal(t, http.StatusBadRequest, e.send("POST", "/api/v1/auth/password", access, `{`).Code)

	// Guesses lock the account, as at login
	for range 5 {
		e.send("POST", "/api/v1/auth/password", access, `{"current_password":"wrong","new_password":"`+newPassword+`"}`)
	}
	assert.Equal(t, http.StatusForbidden, e.send("POST", "/api/v1/auth/password", access, body).Code, "locked")
	e.exec(`UPDATE users SET locked_until = NULL`)

	e.db.Close()
	assert.Equal(t, http.StatusServiceUnavailable, e.send("POST", "/api/v1/auth/password", access, body).Code)
}

func TestAccountChange_EndsAllSessions(t *testing.T) {
	for name, tc := range map[string]struct {
		method, body string
		status       int
		role, state  string // afterwards
	}{
		"role":    {"PATCH", `{"role":"analyst"}`, http.StatusOK, "analyst", "active"},
		"suspend": {"PATCH", `{"status":"suspended"}`, http.StatusOK, "viewer", "suspended"},
		"both":    {"PATCH", `{"role":"admin","status":"suspended"}`, http.StatusOK, "admin", "suspended"},
		"remove":  {"DELETE", "", http.StatusNoContent, "viewer", "deactivated"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newMFAEnv(t)
			admin := e.login()
			id := e.addUser("target@example.com", auth.RoleViewer)
			path := "/api/v1/users/" + id.String()
			access, cookie := e.signInAs("target@example.com")
			require.Equal(t, http.StatusOK, e.call("GET", sessionsPath, access)) // now cached

			w := e.send(tc.method, path, admin, tc.body)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.method == "PATCH" {
				assert.JSONEq(t, `{"id":"`+id.String()+`","email":"target@example.com","display_name":"Added","role":"`+
					tc.role+`","status":"`+tc.state+`"}`, w.Body.String())
			}
			assert.Equal(t, 1, e.count(`SELECT count(*) FROM users WHERE id = $1 AND role = $2 AND status = $3`, id, tc.role, tc.state))
			assert.Equal(t, http.StatusUnauthorized, e.call("GET", sessionsPath, access), "access token")
			status, _, _ := e.refresh(cookie)
			assert.Equal(t, http.StatusUnauthorized, status, "refresh")
			assert.Equal(t, http.StatusOK, e.call("GET", sessionsPath, admin), "the admin")
			assert.Equal(t, 1, e.count(`SELECT count(*) FROM audit_log
				WHERE user_id = $1 AND detail->>'user_id' = $2 AND action IN ('user_update', 'user_delete')`, e.userID, id.String()))

			w = e.tryLogin("target@example.com", mfaTestPassword)
			if tc.state != "active" {
				assert.Equal(t, http.StatusUnauthorized, w.Code)
				// The way back for a removed user
				require.Equal(t, http.StatusOK, e.send("PATCH", path, admin, `{"status":"active","role":"viewer"}`).Code)
				status, _, _ := e.refresh(cookie)
				assert.Equal(t, http.StatusUnauthorized, status, "an old session came back")
				e.signInAs("target@example.com")
				return
			}
			access, _ = tokensOf(t, w)
			claims, err := e.svc.TokenMgr.VerifyAccessToken(access)
			require.NoError(t, err)
			assert.Equal(t, tc.role, claims.Role)
			// A change to the same is none
			require.Equal(t, http.StatusOK, e.send("PATCH", path, admin, tc.body).Code)
			assert.Equal(t, http.StatusOK, e.call("GET", sessionsPath, access))
		})
	}
}

func TestUpdateUser_Refused(t *testing.T) {
	e := newMFAEnv(t)
	admin := e.login()
	id := e.addUser("target@example.com", auth.RoleAnalyst)
	path := "/api/v1/users/" + id.String()
	for body, want := range map[string]int{
		`{`:                     http.StatusBadRequest,
		`{}`:                    http.StatusBadRequest,
		`{"role":"root"}`:       http.StatusBadRequest,
		`{"status":"sleeping"}`: http.StatusBadRequest,
	} {
		assert.Equal(t, want, e.send("PATCH", path, admin, body).Code, body)
	}
	for _, method := range []string{"PATCH", "DELETE"} {
		assert.Equal(t, http.StatusNotFound, e.send(method, "/api/v1/users/"+uuid.NewString(), admin, `{"role":"viewer"}`).Code)
		assert.Equal(t, http.StatusBadRequest, e.send(method, "/api/v1/users/1", admin, `{"role":"viewer"}`).Code)
		assert.Equal(t, http.StatusUnauthorized, e.send(method, path, "", `{"role":"viewer"}`).Code)
	}
	analyst, _ := e.signInAs("target@example.com")
	assert.Equal(t, http.StatusForbidden, e.send("PATCH", path, analyst, `{"role":"admin"}`).Code)
	assert.Equal(t, http.StatusForbidden, e.send("DELETE", path, analyst, "").Code)
	assert.Equal(t, 1, e.count(`SELECT count(*) FROM users WHERE id = $1 AND role = 'analyst' AND status = 'active'`, id))
}

// Every way to lose an admin.
var removals = map[string][2]string{
	"demote":  {"PATCH", `{"role":"viewer"}`},
	"suspend": {"PATCH", `{"status":"suspended"}`},
	"remove":  {"DELETE", ""},
}

func TestLastAdmin_Stays(t *testing.T) {
	e := newMFAEnv(t)
	admin := e.login()
	// Not active, so they do not count
	for _, state := range []string{"suspended", "deactivated"} {
		id := e.addUser(state+"@example.com", auth.RoleAdmin)
		e.exec(`UPDATE users SET status = $2 WHERE id = $1`, id, state)
	}
	e.addUser("viewer@example.com", auth.RoleViewer)
	for name, r := range removals {
		w := e.send(r[0], "/api/v1/users/"+e.userID.String(), admin, r[1])
		assert.Equal(t, http.StatusConflict, w.Code, name)
		assert.Contains(t, w.Body.String(), "last active admin", name)
	}
	assert.Equal(t, 1, e.count(activeAdmins))
	assert.Equal(t, http.StatusOK, e.call("GET", sessionsPath, admin), "a refused change ended the session")

	// With another one it works
	e.addUser("second@example.com", auth.RoleAdmin)
	assert.Equal(t, http.StatusNoContent, e.send("DELETE", "/api/v1/users/"+e.userID.String(), admin, "").Code)
	assert.Equal(t, 1, e.count(activeAdmins))
}

// whileUsersAreLocked holds every row of users until each request waits for a
// lock, so that all of them have begun before any can go on. They go on in order.
func (e *mfaEnv) whileUsersAreLocked(requests ...func() int) []int {
	e.t.Helper()
	ctx := context.Background()
	tx, err := e.db.Begin(ctx)
	require.NoError(e.t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT 1 FROM users FOR UPDATE`)
	require.NoError(e.t, err)

	answers := make(chan int, len(requests))
	statuses := make([]int, len(requests))
	for i, send := range requests {
		go func() { statuses[i] = send(); answers <- i }()
		require.Eventually(e.t, func() bool { return e.waiting() == i+1 },
			4*time.Second, 10*time.Millisecond, "the request does not wait for the lock")
	}
	require.NoError(e.t, tx.Rollback(ctx))
	for range requests {
		<-answers
	}
	return statuses
}

// waiting counts the connections that wait for a lock.
func (e *mfaEnv) waiting() int {
	e.t.Helper()
	return e.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`)
}

// Two admins remove each other at the same time.
func TestLastAdmin_TwoAtOnce(t *testing.T) {
	for first, a := range removals {
		for second, b := range removals {
			t.Run(first+" and "+second, func(t *testing.T) {
				e := newMFAEnv(t)
				otherID := e.addUser("second@example.com", auth.RoleAdmin)
				one, _ := e.signIn()
				two, _ := e.signInAs("second@example.com")
				for _, token := range []string{one, two} {
					require.Equal(t, http.StatusOK, e.call("GET", sessionsPath, token))
				}
				statuses := e.whileUsersAreLocked(
					func() int { return e.send(a[0], "/api/v1/users/"+otherID.String(), one, a[1]).Code },
					func() int { return e.send(b[0], "/api/v1/users/"+e.userID.String(), two, b[1]).Code })
				assert.Less(t, statuses[0], 300)
				assert.Equal(t, http.StatusForbidden, statuses[1], "no longer an admin")
				assert.Equal(t, 1, e.count(activeAdmins), "statuses %v", statuses)
			})
		}
	}
}

func TestCreateUser(t *testing.T) {
	e := newMFAEnv(t)
	admin := e.login()
	create := func(email, role string) *httptest.ResponseRecorder {
		return e.send("POST", "/api/v1/users", admin, toJSON(t, map[string]string{
			"email": email, "display_name": "New", "password": newPassword, "role": role}))
	}
	w := create("new@example.com", auth.RoleAnalyst)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var created struct{ ID string }
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
	assert.Equal(t, 1, e.count(`SELECT count(*) FROM users WHERE id = $1 AND created_by = $2`, created.ID, e.userID))
	assert.Equal(t, 1, e.count(`SELECT count(*) FROM audit_log WHERE action = 'user_create' AND user_id = $1
		AND detail->>'created_by' = $1::text AND detail->>'user_id' = $2`, e.userID, created.ID))

	assert.Equal(t, http.StatusConflict, create("new@example.com", "").Code, "taken")
	require.Equal(t, http.StatusNoContent, e.send("DELETE", "/api/v1/users/"+created.ID, admin, "").Code)
	assert.Equal(t, http.StatusConflict, create("new@example.com", "").Code, "taken by a removed user")
	assert.Equal(t, http.StatusBadRequest, create("", "").Code)
	assert.Equal(t, http.StatusBadRequest, create("x@example.com", "root").Code)

	// Refused by the database, whose words stay here
	w = create("nul\x00@example.com", "")
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.NotContains(t, w.Body.String(), "SQLSTATE")
	assert.NotContains(t, w.Body.String(), "failed to")
}

func TestCreateUser_NeedsACaller(t *testing.T) {
	e := newMFAEnv(t)
	h := NewQueryHandler(nil, nil, nil)
	h.SetAuthService(e.svc)
	w := httptest.NewRecorder()
	h.handleCreateUser(w, httptest.NewRequest("POST", "/api/v1/users", strings.NewReader(
		`{"email":"new@example.com","display_name":"N","password":"`+newPassword+`","role":"admin"}`)))
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Zero(t, e.count(`SELECT count(*) FROM users WHERE email = 'new@example.com'`))
}

func TestInvite_Refused(t *testing.T) {
	e := newMFAEnv(t)
	admin := e.login()
	create := func(email, role string) *httptest.ResponseRecorder {
		return e.send("POST", "/api/v1/users/invite", admin, toJSON(t, map[string]string{"email": email, "role": role}))
	}
	require.Equal(t, http.StatusOK, create("new@example.com", "").Code)
	w := create("nul\x00@example.com", "")
	assert.Equal(t, http.StatusBadRequest, w.Code, "refused by the database")
	assert.NotContains(t, w.Body.String(), "SQLSTATE")
	assert.Equal(t, http.StatusBadRequest, create("x@example.com", "root").Code)
	assert.Equal(t, http.StatusConflict, create("user@example.com", "").Code, "has an account")

	raw := e.invite("late@example.com", auth.RoleViewer, e.userID)
	e.addUser("late@example.com", auth.RoleViewer)
	accept := toJSON(t, map[string]string{"display_name": "N", "password": newPassword})
	get := func(raw string) string { return e.send("GET", "/api/v1/invite/"+raw, "", "").Body.String() }
	assert.Equal(t, http.StatusConflict, e.send("POST", "/api/v1/invite/"+raw+"/accept", "", accept).Code)

	// Neither may a removed admin come back through an invite of their own
	secondID := e.addUser("second@example.com", auth.RoleAdmin)
	for name, r := range removals {
		raw := e.invite(name+"@example.com", auth.RoleAdmin, secondID)
		require.Less(t, e.send(r[0], "/api/v1/users/"+secondID.String(), admin, r[1]).Code, 300)
		assert.Equal(t, http.StatusBadRequest, e.send("POST", "/api/v1/invite/"+raw+"/accept", "", accept).Code, name)
		// Nor does it count again with its author
		w := e.send("PATCH", "/api/v1/users/"+secondID.String(), admin, `{"role":"admin","status":"active"}`)
		require.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, get(raw), `"valid":false`, name)
		assert.Equal(t, http.StatusBadRequest, e.send("POST", "/api/v1/invite/"+raw+"/accept", "", accept).Code, name)
	}

	e.exec(`ALTER TABLE invites RENAME TO gone`)
	assert.Equal(t, http.StatusServiceUnavailable, create("other@example.com", "").Code)
}

func TestUsersInAnswers_HaveNoSecrets(t *testing.T) {
	requests := map[string]func(e *mfaEnv) *httptest.ResponseRecorder{
		"list":   func(e *mfaEnv) *httptest.ResponseRecorder { return e.send("GET", "/api/v1/users", e.login(), "") },
		"create": func(e *mfaEnv) *httptest.ResponseRecorder { return setters["admin"](e, newPassword) },
		"setup":  func(e *mfaEnv) *httptest.ResponseRecorder { return setters["setup"](e, newPassword) },
		"invite": func(e *mfaEnv) *httptest.ResponseRecorder { return setters["invite"](e, newPassword) },
		"update": func(e *mfaEnv) *httptest.ResponseRecorder {
			id := e.addUser("target@example.com", auth.RoleViewer)
			return e.send("PATCH", "/api/v1/users/"+id.String(), e.login(), `{"role":"analyst"}`)
		},
	}
	for name, send := range requests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := send(newMFAEnv(t))
			require.Less(t, w.Code, 300, w.Body.String())
			answer, err := io.ReadAll(w.Body)
			require.NoError(t, err)
			assert.Contains(t, string(answer), "@example.com")
			for _, secret := range []string{"$2a$", "password", "mfa", "failed_login", "FailedLogin"} {
				assert.NotContains(t, strings.ToLower(string(answer)), strings.ToLower(secret))
			}
		})
	}
}

// An admin who was removed has a request under way, or a server that has not
// noticed. Nothing they do then may last.
func TestFormerAdmin_CannotAct(t *testing.T) {
	actions := map[string]struct {
		method, path, body string
		effect             string // counts it
	}{
		"make themselves admin": {"PATCH", "/{self}", `{"role":"admin","status":"active"}`,
			`SELECT count(*) FROM users WHERE email = 'second@example.com' AND role = 'admin' AND status = 'active'`},
		"make somebody admin": {"PATCH", "/{target}", `{"role":"admin"}`,
			`SELECT count(*) FROM users WHERE email = 'target@example.com' AND role = 'admin'`},
		"remove somebody": {"DELETE", "/{target}", "",
			`SELECT count(*) FROM users WHERE email = 'target@example.com' AND status <> 'active'`},
		"create a user": {"POST", "", `{"email":"new@example.com","display_name":"N","role":"admin","password":"` + newPassword + `"}`,
			`SELECT count(*) FROM users WHERE email = 'new@example.com'`},
		"invite": {"POST", "/invite", `{"email":"new@example.com","role":"admin"}`, `SELECT count(*) FROM invites`},
	}
	for removal, r := range removals {
		t.Run(removal, func(t *testing.T) {
			t.Parallel()
			e := newMFAEnv(t)
			admin := e.login()
			second := e.addUser("second@example.com", auth.RoleAdmin).String()
			target := e.addUser("target@example.com", auth.RoleViewer).String()
			remove := func() {
				require.Less(t, e.send(r[0], "/api/v1/users/"+second, admin, r[1]).Code, 300)
			}
			for name, a := range actions {
				path := "/api/v1/users" + strings.NewReplacer("{self}", second, "{target}", target).Replace(a.path)
				check := func(w *httptest.ResponseRecorder, how string) {
					assert.Equal(t, http.StatusForbidden, w.Code, "%s, %s: %s", name, how, w.Body)
					assert.Zero(t, e.count(a.effect), "%s, %s", name, how)
					e.exec(`DELETE FROM users WHERE email = 'new@example.com'`)
					e.exec(`DELETE FROM invites`)
					e.exec(`UPDATE users SET role = 'admin', status = 'active' WHERE email = 'second@example.com'`)
					e.exec(`UPDATE users SET role = 'viewer', status = 'active' WHERE email = 'target@example.com'`)
				}
				if a.body != "" {
					access, _ := e.signInAs("second@example.com")
					body := &lateBody{Reader: strings.NewReader(a.body), before: sync.OnceFunc(remove)}
					check(e.sendBody(a.method, path, access, body), "body held back")
				}

				access, _ := e.signInAs("second@example.com")
				other := e.otherServer()
				require.Equal(t, http.StatusOK, other.call("GET", sessionsPath, access))
				remove()
				require.Equal(t, http.StatusOK, other.call("GET", sessionsPath, access), "should still be cached")
				check(other.send(a.method, path, access, a.body), "other server")
			}
		})
	}
}

// lateBody is a request body that arrives after something else has happened.
type lateBody struct {
	io.Reader
	before func()
}

func (b *lateBody) Read(p []byte) (int, error) {
	b.before()
	return b.Reader.Read(p)
}

// Both admins want to go. The second to try is the last one by then.
func TestLastAdmin_TwoLeaveAtOnce(t *testing.T) {
	e := newMFAEnv(t)
	otherID := e.addUser("second@example.com", auth.RoleAdmin)
	one, _ := e.signIn()
	two, _ := e.signInAs("second@example.com")
	statuses := e.whileUsersAreLocked(
		func() int { return e.send("DELETE", "/api/v1/users/"+e.userID.String(), one, "").Code },
		func() int { return e.send("DELETE", "/api/v1/users/"+otherID.String(), two, "").Code })
	assert.Equal(t, []int{http.StatusNoContent, http.StatusConflict}, statuses)
	assert.Equal(t, 1, e.count(activeAdmins))
}

// The admin may go, because the one before them has made another.
func TestLastAdmin_SeesTheOneJustMade(t *testing.T) {
	e := newMFAEnv(t)
	id := e.addUser("second@example.com", auth.RoleViewer)
	admin := e.login()
	statuses := e.whileUsersAreLocked(
		func() int { return e.send("PATCH", "/api/v1/users/"+id.String(), admin, `{"role":"admin"}`).Code },
		func() int { return e.send("DELETE", "/api/v1/users/"+e.userID.String(), admin, "").Code })
	assert.Equal(t, []int{http.StatusOK, http.StatusNoContent}, statuses)
	assert.Equal(t, 1, e.count(activeAdmins))
}

// The first request begins before target is an admin, and the second after. If
// each locked the admins in order and then its target, they would do so in
// different orders.
func TestUpdateUser_NoDeadlock(t *testing.T) {
	ctx := context.Background()
	e := newMFAEnv(t)
	admin := e.login()
	target := uuid.UUID{15: 1} // before every other
	e.exec(`INSERT INTO users (id, email, display_name, role, password_hash) VALUES ($1, 'target@example.com', 'T', 'viewer', '')`, target)
	hold := func(sql string, args ...any) pgx.Tx {
		tx, err := e.db.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(ctx) })
		_, err = tx.Exec(ctx, sql, args...)
		require.NoError(t, err)
		return tx
	}
	const lockAdmin = `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`
	statuses := make(chan int, 2)
	patch := func(body string) {
		go func() { statuses <- e.send("PATCH", "/api/v1/users/"+target.String(), admin, body).Code }()
	}
	settled := func(n int) {
		require.Eventually(t, func() bool { return e.waiting()+len(statuses) == n }, 4*time.Second, 10*time.Millisecond)
	}

	promotion := hold(lockAdmin, e.userID)
	_, err := promotion.Exec(ctx, `UPDATE users SET role = 'admin' WHERE id = $1`, target)
	require.NoError(t, err)
	holder := make(chan pgx.Tx, 1)
	go func() { holder <- hold(lockAdmin, e.userID) }()
	settled(1)
	patch(`{"role":"analyst"}`)
	settled(2)
	require.NoError(t, promotion.Commit(ctx))
	held := <-holder
	settled(1)
	patch(`{"status":"suspended"}`)
	settled(2)
	require.NoError(t, held.Rollback(ctx))
	assert.Equal(t, []int{http.StatusOK, http.StatusOK}, []int{<-statuses, <-statuses})
}

type brokenStore struct{ auth.UserStore }

func (brokenStore) GetUserByEmail(context.Context, string) (*auth.User, error) {
	return nil, errors.New("a bug")
}

// 503 tells clients to try again, so it is only for a database that is away.
func TestErrors_NotAllAreUnavailable(t *testing.T) {
	accept := func(e *mfaEnv) *httptest.ResponseRecorder { return setters["invite"](e, newPassword) }
	login := func(e *mfaEnv) *httptest.ResponseRecorder { return e.tryLogin("user@example.com", mfaTestPassword) }
	noSigning := func(e *mfaEnv) {
		key := &rsa.PrivateKey{PublicKey: rsa.PublicKey{N: big.NewInt(15), E: 3}, D: big.NewInt(3)}
		e.svc.TokenMgr = auth.NewTokenManager(auth.TokenConfig{PrivateKey: key, PublicKey: &key.PublicKey})
	}
	for name, tc := range map[string]struct {
		prepare func(e *mfaEnv)
		send    func(e *mfaEnv) *httptest.ResponseRecorder
		want    int
	}{
		"login, bug": {func(e *mfaEnv) {
			e.svc.UserSvc = auth.NewUserService(brokenStore{e.svc.UserStore}, breaches{})
		}, login, http.StatusInternalServerError},
		"login, no token":  {noSigning, login, http.StatusInternalServerError},
		"invite, no token": {noSigning, accept, http.StatusInternalServerError},
		"invite, account gone": {func(e *mfaEnv) {
			e.exec(`CREATE FUNCTION suspend() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.status = 'suspended'; RETURN NEW; END $$`)
			e.exec(`CREATE TRIGGER t BEFORE INSERT ON users FOR EACH ROW EXECUTE FUNCTION suspend()`)
		}, accept, http.StatusUnauthorized},
		"login, no sessions table": {func(e *mfaEnv) { e.exec(`ALTER TABLE sessions RENAME TO gone`) },
			login, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newMFAEnv(t)
			tc.prepare(e)
			w := tc.send(e)
			assert.Equal(t, tc.want, w.Code, w.Body.String())
			assert.NotContains(t, w.Body.String(), "bug")
			assert.Empty(t, w.Header().Values("Set-Cookie"))
		})
	}
	t.Run("list users", func(t *testing.T) {
		e := newMFAEnv(t)
		admin := e.login()
		list := func() int { return e.send("GET", "/api/v1/users", admin, "").Code }
		require.Equal(t, http.StatusOK, list())
		e.exec(`ALTER TABLE users ALTER display_name DROP NOT NULL`)
		e.exec(`UPDATE users SET display_name = NULL`) // which the code cannot read
		assert.Equal(t, http.StatusInternalServerError, list())
		e.db.Close()
		assert.Equal(t, http.StatusServiceUnavailable, list())
	})
}

type duringCheck func()

func (f duringCheck) Breached(context.Context, string) bool { f(); return false }

func TestInviteAccept_AllOrNothing(t *testing.T) {
	const newUsers = `SELECT count(*) FROM users WHERE email = 'new@example.com'`
	t.Run("the author goes while the password is checked", func(t *testing.T) {
		e := newMFAEnv(t)
		e.addUser("second@example.com", auth.RoleAdmin)
		admin, _ := e.signInAs("second@example.com")
		e.svc.UserSvc = auth.NewUserService(e.svc.UserStore, duringCheck(func() {
			require.Equal(t, http.StatusNoContent, e.send("DELETE", "/api/v1/users/"+e.userID.String(), admin, "").Code)
		}))
		assert.Equal(t, http.StatusBadRequest, setters["invite"](e, newPassword).Code)
		assert.Zero(t, e.count(newUsers))
	})
	t.Run("the invite cannot be marked", func(t *testing.T) {
		e := newMFAEnv(t)
		e.exec(`CREATE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE 'no'; END $$`)
		e.exec(`CREATE TRIGGER t BEFORE UPDATE ON invites FOR EACH ROW EXECUTE FUNCTION fail()`)
		assert.Equal(t, http.StatusServiceUnavailable, setters["invite"](e, newPassword).Code)
		assert.Zero(t, e.count(newUsers))
	})
	t.Run("once", func(t *testing.T) {
		e := newMFAEnv(t)
		path := "/api/v1/invite/" + e.invite("new@example.com", auth.RoleViewer, e.userID) + "/accept"
		body := toJSON(t, map[string]string{"display_name": "New", "password": newPassword})
		require.Equal(t, http.StatusOK, e.send("POST", path, "", body).Code)
		assert.Equal(t, 1, e.count(`SELECT count(*) FROM invites WHERE accepted_at IS NOT NULL`))
		w := e.send("POST", path, "", body)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "already accepted")
	})
}

func TestEmail_CaseDoesNotMatter(t *testing.T) {
	e := newMFAEnv(t)
	admin := e.login()
	create := func(path, email string) *httptest.ResponseRecorder {
		return e.send("POST", "/api/v1/users"+path, admin, toJSON(t, map[string]string{
			"email": email, "display_name": "New", "password": newPassword, "role": "viewer"}))
	}
	w := create("", "Alice@Example.COM")
	require.Equal(t, http.StatusCreated, w.Code)
	assert.Contains(t, w.Body.String(), `"alice@example.com"`)
	assert.Equal(t, 1, e.count(`SELECT count(*) FROM users WHERE email = 'alice@example.com'`))
	assert.Equal(t, http.StatusOK, e.tryLogin("ALICE@example.com", newPassword).Code)

	e.exec(`UPDATE users SET status = 'deactivated' WHERE lower(email) = 'alice@example.com'`)
	assert.Equal(t, http.StatusConflict, create("", "aLICE@example.com").Code)
	assert.Equal(t, http.StatusConflict, create("/invite", "aLICE@example.com").Code)

	// From before addresses were changed to lower case
	e.addUser("Old@Example.com", auth.RoleViewer)
	for _, email := range []string{"Old@Example.com", "old@example.com"} {
		assert.Equal(t, http.StatusOK, e.tryLogin(email, mfaTestPassword).Code, email)
		assert.Equal(t, http.StatusConflict, create("", email).Code, email)
	}

	raw := e.invite("Bob@Example.com", auth.RoleViewer, e.userID)
	w = e.send("POST", "/api/v1/invite/"+raw+"/accept", "", toJSON(t, map[string]string{"display_name": "B", "password": newPassword}))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, e.count(`SELECT count(*) FROM users WHERE email = 'bob@example.com'`))
}
