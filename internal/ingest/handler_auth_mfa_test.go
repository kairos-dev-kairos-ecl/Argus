package ingest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeMFAStore holds one user. Its nil MFATx makes any write panic, and the
// tests check that none is even tried.
type fakeMFAStore struct {
	state auth.MFAState
}

func (f fakeMFAStore) InTx(ctx context.Context, _ uuid.UUID, fn func(context.Context, auth.MFAState, auth.MFATx) error) error {
	return fn(ctx, f.state, nil)
}

// newMFATestRouter mounts the real routes behind the real JWT middleware, with
// one user who has MFA enabled.
func newMFATestRouter(t *testing.T) (http.Handler, *auth.TokenManager) {
	t.Helper()

	kek := make([]byte, 32)
	_, err := rand.Read(kek)
	require.NoError(t, err)
	mfa, err := auth.NewMFAService(fakeMFAStore{auth.MFAState{Active: true, Enabled: true}},
		auth.NewUserService(nil, nil), base64.StdEncoding.EncodeToString(kek))
	require.NoError(t, err)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tm := auth.NewTokenManager(auth.TokenConfig{PrivateKey: key, PublicKey: &key.PublicKey})

	h := NewQueryHandler(nil, nil, nil)
	h.SetAuthService(&AuthService{
		MFA:        mfa,
		TokenMgr:   tm,
		SessionMgr: NewFakeSessionStore().manager(),
		Sessions:   auth.NewSessionChecker(nil, nil, 0),
	})

	mux := chi.NewRouter()
	mux.Use(auth.AuthMiddleware(auth.MiddlewareConfig{
		TokenManager:  tm,
		Sessions:      anySession{},
		ExcludedPaths: map[string]bool{"/api/v1/auth/mfa/challenge": true},
	}))
	h.RegisterRoutes(mux)
	return mux, tm
}

func postJSON(t *testing.T, h http.Handler, path, bearer string, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "csrf"})
	req.Header.Set("X-CSRF-Token", "csrf")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func issueAccess(t *testing.T, tm *auth.TokenManager, userID uuid.UUID) string {
	t.Helper()
	token, err := tm.IssueAccessToken(userID, "victim@example.com", "Victim", auth.RoleAdmin, nil, "s1")
	require.NoError(t, err)
	return token
}

func TestMFAVerify_AlreadyEnabled_409(t *testing.T) {
	h, tm := newMFATestRouter(t)

	w := postJSON(t, h, "/api/v1/auth/mfa/verify", issueAccess(t, tm, uuid.New()), mfaVerifyRequest{Code: "123456"})

	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), "mfa already enabled")
	assert.NotContains(t, w.Body.String(), "backup_codes")
}

func TestMFAEnroll_AlreadyEnabled_409(t *testing.T) {
	h, tm := newMFATestRouter(t)

	w := postJSON(t, h, "/api/v1/auth/mfa/enroll", issueAccess(t, tm, uuid.New()), struct{}{})

	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), "mfa already enabled")
	assert.NotContains(t, w.Body.String(), "secret")
}

// The reported attack: with only the password, replace the MFA secret or query data.
func TestMFAToken_CannotReachProtectedRoutes(t *testing.T) {
	h, tm := newMFATestRouter(t)
	mfaToken, err := tm.IssueMFAToken(&auth.User{ID: uuid.New()})
	require.NoError(t, err)

	for _, path := range []string{"auth/mfa/enroll", "auth/mfa/verify", "auth/mfa/disable", "query"} {
		w := postJSON(t, h, "/api/v1/"+path, mfaToken, map[string]string{"code": "123456", "sql": "SELECT 1"})
		assert.Equal(t, http.StatusUnauthorized, w.Code, path)
	}
}

func TestMFA_NoService_503(t *testing.T) {
	h := NewQueryHandler(nil, nil, nil)
	h.SetAuthService(&AuthService{})
	for _, handle := range []http.HandlerFunc{h.handleMFAEnroll, h.handleMFAVerify, h.handleMFADisable, h.handleMFAChallenge} {
		w := httptest.NewRecorder()
		handle(w, httptest.NewRequest(http.MethodPost, "/", nil))
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	}
}
