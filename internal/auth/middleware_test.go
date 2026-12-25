package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// createTestTokenManager creates a token manager for testing
func createTestTokenManager(t *testing.T) *TokenManager {
	// Generate RSA key pair for testing
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err, "failed to generate RSA key")

	cfg := TokenConfig{
		PrivateKey:      privateKey,
		PublicKey:       &privateKey.PublicKey,
		AccessTokenTTL:  15 * time.Minute,
		RefreshTokenTTL: 7 * 24 * time.Hour,
		Issuer:          "argus-xdr",
	}
	return NewTokenManager(cfg)
}

// sessionCheck is a SessionValidator that always answers the same.
type sessionCheck struct{ err error }

func (c sessionCheck) Check(context.Context, string, string, string) error { return c.err }

// TestRequireAuthWithValidJWT tests successful authentication with a valid JWT
func TestRequireAuthWithValidJWT(t *testing.T) {
	tm := createTestTokenManager(t)
	log := zap.NewNop()

	// Create a valid JWT
	userID := uuid.New()
	token, err := tm.IssueAccessToken(userID, "test@example.com", "Test User", RoleAdmin, []string{PermUsersCreate}, "s1")
	require.NoError(t, err, "failed to issue token")

	// Create RequireAuth middleware
	middleware := RequireAuth(tm, sessionCheck{}, log)
	nextCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		// Verify claims are in context
		claims, ok := ClaimsFromContext(r.Context())
		assert.True(t, ok, "claims should be in context")
		assert.NotNil(t, claims, "claims should not be nil")
		assert.Equal(t, userID, claims.UserID, "user ID should match")
		w.WriteHeader(http.StatusOK)
	})

	// Create request with valid token
	req := httptest.NewRequest("GET", "/api/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()

	// Call middleware
	handler := middleware(next)
	handler.ServeHTTP(w, req)

	assert.True(t, nextCalled, "next handler should be called")
	assert.Equal(t, http.StatusOK, w.Code, "should return 200 OK")
}

// TestRequireAuthMissingAuthHeader tests rejection without Authorization header
func TestRequireAuthMissingAuthHeader(t *testing.T) {
	tm := createTestTokenManager(t)
	log := zap.NewNop()

	middleware := RequireAuth(tm, sessionCheck{}, log)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("next handler should not be called")
	})

	// Create request without Authorization header
	req := httptest.NewRequest("GET", "/api/test", nil)
	w := httptest.NewRecorder()

	handler := middleware(next)
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code, "should return 401 Unauthorized")
}

// TestRequireAuthTamperedJWT tests rejection of tampered JWT
func TestRequireAuthTamperedJWT(t *testing.T) {
	tm := createTestTokenManager(t)
	log := zap.NewNop()

	middleware := RequireAuth(tm, sessionCheck{}, log)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("next handler should not be called")
	})

	// Create request with tampered token (just a random string)
	req := httptest.NewRequest("GET", "/api/test", nil)
	req.Header.Set("Authorization", "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.invalid.tampered")
	w := httptest.NewRecorder()

	handler := middleware(next)
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code, "should return 401 Unauthorized")
}

// What the check of the session says decides, however good the token is.
func TestRequireAuth_Session(t *testing.T) {
	tm := createTestTokenManager(t)
	token, err := tm.IssueAccessToken(uuid.New(), "test@example.com", "Test User", RoleAdmin, nil, "s1")
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"live":        {nil, http.StatusOK},
		"ended":       {ErrSessionInvalid, http.StatusUnauthorized},
		"unavailable": {fmt.Errorf("%w: secret detail", ErrAuthUnavailable), http.StatusServiceUnavailable},
		"unexpected":  {errors.New("secret detail"), http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			called := false
			handler := RequireAuth(tm, sessionCheck{tc.err}, zap.NewNop())(
				http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
			req := httptest.NewRequest("GET", "/api/test", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			assert.Equal(t, tc.want, w.Code)
			assert.Equal(t, tc.err == nil, called)
			assert.NotContains(t, w.Body.String(), "detail")
		})
	}
}

// Tokens issued before sessions were checked have no session ID.
func TestRequireAuth_TokenWithoutASession(t *testing.T) {
	tm := createTestTokenManager(t)
	_, err := tm.IssueAccessToken(uuid.New(), "test@example.com", "Test User", RoleAdmin, nil, "")
	assert.Error(t, err)

	now := time.Now()
	token, err := tm.sign(TypeAccess, Claims{UserID: uuid.New(), RegisteredClaims: jwt.RegisteredClaims{
		Issuer: "argus-xdr", Audience: jwt.ClaimStrings{AudienceAccess}, ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
	}})
	require.NoError(t, err)
	_, err = tm.VerifyAccessToken(token)
	require.NoError(t, err, "or the test proves nothing")

	handler := RequireAuth(tm, NewSessionChecker(nil, nil, time.Minute), zap.NewNop())(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("next handler must not run") }))
	req := httptest.NewRequest("GET", "/api/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestAuthMiddleware_NeedsACheck(t *testing.T) {
	assert.Panics(t, func() { AuthMiddleware(MiddlewareConfig{TokenManager: createTestTokenManager(t)}) })
}

// TestAuthMiddleware_MFATokenGets401 tests that a token issued after only a
// password cannot reach a protected handler.
func TestAuthMiddleware_MFATokenGets401(t *testing.T) {
	tm := createTestTokenManager(t)
	token, err := tm.IssueMFAToken(&User{ID: uuid.New()})
	require.NoError(t, err)

	nextCalled := false
	handler := AuthMiddleware(MiddlewareConfig{TokenManager: tm, Sessions: sessionCheck{}})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { nextCalled = true }))

	req := httptest.NewRequest("GET", "/api/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.False(t, nextCalled, "next handler must not run")
}

// TestClaimsFromContext tests retrieving claims from context
func TestClaimsFromContext(t *testing.T) {
	userID := uuid.New()
	claims := &Claims{
		UserID:      userID,
		Email:       "test@example.com",
		DisplayName: "Test User",
		Role:        RoleAdmin,
	}

	// Create context with claims
	ctx := context.WithValue(context.Background(), claimsKey, claims)

	// Retrieve claims
	retrieved, ok := ClaimsFromContext(ctx)
	assert.True(t, ok, "should find claims in context")
	assert.Equal(t, claims, retrieved, "claims should match")
}

// TestClaimsFromContextNil tests retrieving claims from context without claims
func TestClaimsFromContextNil(t *testing.T) {
	ctx := context.Background()

	retrieved, ok := ClaimsFromContext(ctx)
	assert.False(t, ok, "should not find claims in empty context")
	assert.Nil(t, retrieved, "claims should be nil")
}

// TestUserIDFromContext tests retrieving user ID from context
func TestUserIDFromContext(t *testing.T) {
	userID := uuid.New()
	claims := &Claims{
		UserID: userID,
		Email:  "test@example.com",
	}
	ctx := context.WithValue(context.Background(), claimsKey, claims)

	retrieved, ok := UserIDFromContext(ctx)
	assert.True(t, ok, "should find user ID in context")
	assert.Equal(t, userID, retrieved, "user ID should match")
}

// TestUserIDFromContextNil tests retrieving user ID when claims are absent
func TestUserIDFromContextNil(t *testing.T) {
	ctx := context.Background()

	retrieved, ok := UserIDFromContext(ctx)
	assert.False(t, ok, "should not find user ID in empty context")
	assert.Equal(t, uuid.Nil, retrieved, "should return nil UUID")
}

// TestSessionIDFromContext tests retrieving session ID from context
func TestSessionIDFromContext(t *testing.T) {
	sessionID := "session-123"
	claims := &Claims{
		UserID:    uuid.New(),
		SessionID: sessionID,
	}
	ctx := context.WithValue(context.Background(), claimsKey, claims)

	retrieved, ok := SessionIDFromContext(ctx)
	assert.True(t, ok, "should find session ID in context")
	assert.Equal(t, sessionID, retrieved, "session ID should match")
}

// TestSessionIDFromContextNil tests retrieving session ID when claims are absent
func TestSessionIDFromContextNil(t *testing.T) {
	ctx := context.Background()

	retrieved, ok := SessionIDFromContext(ctx)
	assert.False(t, ok, "should not find session ID in empty context")
	assert.Empty(t, retrieved, "should return empty string")
}
