//go:build integration

package ingest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/httpx"
	"github.com/argusxdr/argus/internal/storage"
	"github.com/argusxdr/argus/internal/testdb"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

const (
	mfaTestPassword  = "correct horse battery"
	breachedPassword = "password password password"
)

// breaches is a BreachChecker that knows the passwords in it.
type breaches map[string]bool

func (b breaches) Breached(_ context.Context, password string) bool { return b[password] }

// mfaEnv is the real auth stack over a real database, with one user.
type mfaEnv struct {
	t      *testing.T
	db     *pgxpool.Pool
	h      http.Handler
	svc    *AuthService
	userID uuid.UUID
	key    *rsa.PrivateKey // signs the tokens
}

func newMFAEnv(t *testing.T) *mfaEnv {
	t.Helper()
	ctx := context.Background()
	pg, err := storage.NewPostgres(ctx, testdb.Postgres(t))
	require.NoError(t, err)
	t.Cleanup(pg.Close)

	hash, err := bcrypt.GenerateFromPassword([]byte(mfaTestPassword), bcrypt.MinCost)
	require.NoError(t, err)
	userID := uuid.New()
	_, err = pg.Pool.Exec(ctx, `
		INSERT INTO users (id, email, display_name, role, password_hash)
		VALUES ($1, 'user@example.com', 'User', 'admin', $2)`, userID, string(hash))
	require.NoError(t, err)

	kek := make([]byte, 32)
	_, err = rand.Read(kek)
	require.NoError(t, err)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tm := auth.NewTokenManager(auth.TokenConfig{PrivateKey: key, PublicKey: &key.PublicKey})
	users := auth.NewPgUserStore(pg.Pool)
	userSvc := auth.NewUserService(users, breaches{breachedPassword: true})
	sessions := auth.NewPgSessionStore(pg.Pool, 0)
	checker := auth.NewSessionChecker(sessions, users, auth.SessionCacheTTL)

	svc := &AuthService{
		UserSvc:    userSvc,
		UserStore:  users,
		TokenMgr:   tm,
		SessionMgr: auth.NewSessionManager(sessions, checker, 0),
		Sessions:   checker,
	}
	svc.MFA, err = auth.NewMFAService(auth.NewPgMFAStore(pg.Pool), userSvc, base64.StdEncoding.EncodeToString(kek))
	require.NoError(t, err)
	svc.AuditLog = auth.NewAuditLogger(auth.NewPgAuditStore(pg.Pool))
	return &mfaEnv{t: t, db: pg.Pool, h: newMFAServer(pg.Pool, svc), svc: svc, userID: userID, key: key}
}

func newMFAServer(db *pgxpool.Pool, svc *AuthService) http.Handler {
	h := NewQueryHandler(nil, nil, nil)
	h.SetPool(db)
	h.SetAuthService(svc)
	h.SetRateLimiter(unlimited{})
	mux := chi.NewRouter()
	mux.Use(httpx.ClientIP([]string{"192.0.2.1"})) // what httptest requests come from
	mux.Use(auth.AuthMiddleware(auth.MiddlewareConfig{
		TokenManager: svc.TokenMgr,
		Sessions:     svc.Sessions,
		ExcludedPaths: map[string]bool{"/api/v1/auth/login": true, "/api/v1/auth/mfa/challenge": true,
			"/api/v1/auth/refresh": true, "/api/v1/auth/setup": true, "/api/v1/auth/logout": true},
		ExcludedPrefixes: []string{"/api/v1/invite/"},
	}))
	h.RegisterRoutes(mux)
	return mux
}

// unlimited is a resilience.Limiter for tests that sign in often.
type unlimited struct{}

func (unlimited) Allow(context.Context, string, int, time.Duration) (bool, int, error) {
	return true, 0, nil
}

// otherServer is a second process with the same keys and database. Nobody tells
// it what the first one changes, so it trusts a session it knows for 30 seconds.
func (e *mfaEnv) otherServer() *mfaEnv {
	sessions := auth.NewPgSessionStore(e.db, 0)
	svc := *e.svc
	svc.Sessions = auth.NewSessionChecker(sessions, svc.UserStore, auth.SessionCacheTTL)
	svc.SessionMgr = auth.NewSessionManager(sessions, svc.Sessions, 0)
	return &mfaEnv{t: e.t, db: e.db, h: newMFAServer(e.db, &svc), svc: &svc, userID: e.userID}
}

// post returns the status and the decoded body.
func (e *mfaEnv) post(path, bearer string, body map[string]string) (int, map[string]any) {
	e.t.Helper()
	w := postJSON(e.t, e.h, "/api/v1/auth/"+path, bearer, body)
	var got map[string]any
	require.NoError(e.t, json.Unmarshal(w.Body.Bytes(), &got), w.Body.String())
	return w.Code, got
}

// login gives the right password and returns the access token or the MFA token.
func (e *mfaEnv) login() string {
	e.t.Helper()
	code, body := e.post("login", "", map[string]string{"email": "user@example.com", "password": mfaTestPassword})
	if code == http.StatusAccepted {
		assert.Equal(e.t, true, body["mfa_required"])
		return body["mfa_token"].(string)
	}
	require.Equal(e.t, http.StatusOK, code, body)
	return body["access_token"].(string)
}

func (e *mfaEnv) totp(secret string) string {
	e.t.Helper()
	code, err := totp.GenerateCode(secret, time.Now())
	require.NoError(e.t, err)
	return code
}

// enable turns MFA on through the API.
func (e *mfaEnv) enable(access string) (secret, usedCode string, backupCodes []string) {
	e.t.Helper()
	status, body := e.post("mfa/enroll", access, map[string]string{"password": mfaTestPassword})
	require.Equal(e.t, http.StatusOK, status, body)
	secret = body["secret"].(string)
	usedCode = e.totp(secret)
	status, body = e.post("mfa/verify", access, map[string]string{"code": usedCode})
	require.Equal(e.t, http.StatusOK, status, body)
	for _, c := range body["backup_codes"].([]any) {
		backupCodes = append(backupCodes, c.(string))
	}
	require.Len(e.t, backupCodes, 8)
	return secret, usedCode, backupCodes
}

func (e *mfaEnv) challenge(body map[string]string) (int, map[string]any) {
	e.t.Helper()
	body["mfa_token"] = e.login()
	return e.post("mfa/challenge", "", body)
}

// liveSessions counts the user's sessions that are not revoked.
func (e *mfaEnv) liveSessions() (n int) {
	e.t.Helper()
	require.NoError(e.t, e.db.QueryRow(context.Background(),
		`SELECT count(*) FROM sessions WHERE user_id=$1 AND revoked_at IS NULL`, e.userID).Scan(&n))
	return n
}

func TestMFAHTTP_EnrolNeedsThePassword(t *testing.T) {
	e := newMFAEnv(t)
	access := e.login()

	for _, password := range []string{"", "wrong"} {
		status, body := e.post("mfa/enroll", access, map[string]string{"password": password})
		assert.Equal(t, http.StatusForbidden, status, "password %q", password)
		assert.NotContains(t, body, "secret")
	}

	status, body := e.post("mfa/enroll", access, map[string]string{"password": mfaTestPassword})
	require.Equal(t, http.StatusOK, status)
	assert.NotEmpty(t, body["secret"])
	encoded, isPNG := strings.CutPrefix(body["qr_code_data_url"].(string), "data:image/png;base64,")
	require.True(t, isPNG)
	raw, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	_, err = png.Decode(bytes.NewReader(raw))
	assert.NoError(t, err)
}

func TestMFAHTTP_ConfirmedCodeIsUsedUp(t *testing.T) {
	e := newMFAEnv(t)
	secret, code, _ := e.enable(e.login())

	status, _ := e.challenge(map[string]string{"code": code})
	assert.Equal(t, http.StatusUnauthorized, status, "the code that confirmed enrolment worked again")

	// As if the code had been used some steps ago
	_, err := e.db.Exec(context.Background(), `UPDATE users SET mfa_last_step = mfa_last_step - 10`)
	require.NoError(t, err)
	status, body := e.challenge(map[string]string{"code": e.totp(secret)})
	require.Equal(t, http.StatusOK, status, body)
	w := postJSON(t, e.h, "/api/v1/query", body["access_token"].(string), map[string]string{"sql": "SELECT 1"})
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "past auth, stopped only by the missing database")
}

func TestMFAHTTP_EveryBackupCodeWorksOnce(t *testing.T) {
	e := newMFAEnv(t)
	_, _, codes := e.enable(e.login())

	for i := len(codes) - 1; i >= 0; i-- {
		status, _ := e.challenge(map[string]string{"backup_code": codes[i]})
		assert.Equal(t, http.StatusOK, status, "backup code %d", i+1)
		status, _ = e.challenge(map[string]string{"backup_code": codes[i]})
		assert.Equal(t, http.StatusUnauthorized, status, "backup code %d again", i+1)
	}
}

func TestMFAHTTP_LockSurvivesTheRightPassword(t *testing.T) {
	e := newMFAEnv(t)
	access := e.login()
	_, _, codes := e.enable(access)

	for range 5 {
		status, _ := e.challenge(map[string]string{"backup_code": "WRONG"})
		assert.Equal(t, http.StatusUnauthorized, status)
	}
	// Each challenge logs in with the right password first
	rightStatus, right := e.challenge(map[string]string{"backup_code": codes[0]})
	wrongStatus, wrong := e.challenge(map[string]string{"backup_code": "WRONG"})
	assert.Equal(t, http.StatusTooManyRequests, rightStatus)
	assert.Equal(t, rightStatus, wrongStatus)
	assert.Equal(t, right, wrong, "the answer tells a right code from a wrong one")

	status, _ := e.post("mfa/disable", access, map[string]string{"code": codes[0]})
	assert.Equal(t, http.StatusTooManyRequests, status, "disable")
}

func TestMFAHTTP_ChangesEndOtherSessions(t *testing.T) {
	e := newMFAEnv(t)
	e.login()
	current := e.login()
	require.Equal(t, 2, e.liveSessions())

	_, _, codes := e.enable(current)
	assert.Equal(t, 1, e.liveSessions(), "after confirming")

	// This time the current session comes from the MFA challenge
	status, body := e.challenge(map[string]string{"backup_code": codes[0]})
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, 2, e.liveSessions())
	current = body["access_token"].(string)

	status, _ = e.post("mfa/disable", current, map[string]string{"code": codes[1]})
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, 1, e.liveSessions(), "after disabling")

	status, body = e.post("mfa/enroll", current, map[string]string{"password": mfaTestPassword})
	require.Equal(t, http.StatusOK, status, body)
	var live string
	require.NoError(t, e.db.QueryRow(context.Background(),
		`SELECT id FROM sessions WHERE revoked_at IS NULL`).Scan(&live))
	payload, err := base64.RawURLEncoding.DecodeString(strings.Split(current, ".")[1])
	require.NoError(t, err)
	assert.Contains(t, string(payload), live, "the session left is not the current one")
}

// pausingSessions runs before once, after a login has checked every factor and
// before its session is saved.
type pausingSessions struct {
	auth.SessionStore
	before *func()
}

func (p pausingSessions) CreateSession(ctx context.Context, sess *auth.Session, user *auth.User) (*auth.User, error) {
	if hook := *p.before; hook != nil {
		*p.before = nil
		hook()
	}
	return p.SessionStore.CreateSession(ctx, sess, user)
}

func (e *mfaEnv) beforeSave(hook *func()) {
	store := pausingSessions{auth.NewPgSessionStore(e.db, 0), hook}
	e.svc.SessionMgr = auth.NewSessionManager(store, e.svc.Sessions, 0)
}

func TestMFAHTTP_ChangeBeforeTheSessionIsSaved(t *testing.T) {
	ctx := context.Background()
	users := func(e *mfaEnv) *auth.PgUserStore { return auth.NewPgUserStore(e.db) }

	for name, tc := range map[string]struct {
		mfa    bool // log in with a second factor
		change func(e *mfaEnv, access, unusedCode string) error
	}{
		"password only, enrolment": {false, func(e *mfaEnv, access, _ string) error { e.enable(access); return nil }},
		"password only, suspension": {false, func(e *mfaEnv, _, _ string) error {
			e.exec(`UPDATE users SET status = 'suspended'`)
			return nil
		}},
		"password only, new password": {false, func(e *mfaEnv, _, _ string) error {
			return users(e).SetPasswordHash(ctx, e.userID, "new")
		}},
		"after challenge, disable": {true, func(e *mfaEnv, _, code string) error {
			return e.svc.MFA.Disable(ctx, e.userID, code)
		}},
		"after challenge, reset": {true, func(e *mfaEnv, _, _ string) error { return e.svc.MFA.Reset(ctx, e.userID) }},
		"after challenge, suspension": {true, func(e *mfaEnv, _, _ string) error {
			e.exec(`UPDATE users SET status = 'suspended'`)
			return nil
		}},
		"after challenge, new password": {true, func(e *mfaEnv, _, _ string) error {
			return users(e).SetPasswordHash(ctx, e.userID, "new")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMFAEnv(t)
			access := e.login()
			path, body, unused := "login", map[string]string{"email": "user@example.com", "password": mfaTestPassword}, ""
			if tc.mfa {
				_, _, codes := e.enable(access)
				path, body, unused = "mfa/challenge", map[string]string{"mfa_token": e.login(), "backup_code": codes[0]}, codes[1]
			}
			var sessions int
			hook := func() {
				require.NoError(t, tc.change(e, access, unused))
				sessions = e.liveSessions()
			}
			e.beforeSave(&hook)

			w := postJSON(t, e.h, "/api/v1/auth/"+path, "", body)

			assert.Equal(t, http.StatusUnauthorized, w.Code)
			assert.NotContains(t, w.Body.String(), "access_token")
			assert.Empty(t, w.Result().Cookies())
			assert.Equal(t, sessions, e.liveSessions(), "the login left a session")
		})
	}

	for _, mfa := range []bool{false, true} {
		t.Run("role", func(t *testing.T) {
			e := newMFAEnv(t)
			var codes []string
			if mfa {
				_, _, codes = e.enable(e.login())
			}
			hook := func() { e.exec(`UPDATE users SET role = $1`, auth.RoleViewer) }
			e.beforeSave(&hook)

			var access string
			if mfa {
				_, body := e.challenge(map[string]string{"backup_code": codes[0]})
				access = body["access_token"].(string)
			} else {
				access = e.login()
			}
			claims, err := e.svc.TokenMgr.VerifyAccessToken(access)
			require.NoError(t, err)
			assert.Equal(t, auth.RoleViewer, claims.Role)
			assert.Equal(t, auth.NewPermissionChecker().GetPermissionsForRole(auth.RoleViewer), claims.Permissions)
		})
	}
}

func TestMFAHTTP_MFATokenEndsWithThePassword(t *testing.T) {
	e := newMFAEnv(t)
	_, _, codes := e.enable(e.login())
	setPassword := func() {
		hash, err := bcrypt.GenerateFromPassword([]byte(mfaTestPassword), bcrypt.MinCost)
		require.NoError(t, err)
		require.NoError(t, auth.NewPgUserStore(e.db).SetPasswordHash(context.Background(), e.userID, string(hash)))
	}

	// Mostly within one second, where the issue time cannot tell them apart
	for range 2 {
		old := e.login()
		setPassword()
		status, _ := e.post("mfa/challenge", "", map[string]string{"mfa_token": old, "backup_code": codes[0]})
		assert.Equal(t, http.StatusUnauthorized, status, "token from before the change")
	}
	status, _ := e.challenge(map[string]string{"backup_code": codes[0]})
	assert.Equal(t, http.StatusOK, status, "login right after the change")
}

func TestMFAHTTP_LoginFailsWithoutASession(t *testing.T) {
	e := newMFAEnv(t)
	hook := func() {
		_, err := e.db.Exec(context.Background(), `ALTER TABLE sessions RENAME TO gone`)
		require.NoError(t, err)
	}
	e.beforeSave(&hook)
	w := postJSON(t, e.h, "/api/v1/auth/login", "", map[string]string{"email": "user@example.com", "password": mfaTestPassword})
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.NotContains(t, w.Body.String(), "access_token")
}
