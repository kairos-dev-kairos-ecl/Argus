package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJWTSigningAndVerification(t *testing.T) {
	// Generate RSA key pair for testing
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	config := TokenConfig{
		PrivateKey:      privateKey,
		PublicKey:       &privateKey.PublicKey,
		AccessTokenTTL:  15 * time.Minute,
		RefreshTokenTTL: 7 * 24 * time.Hour,
		Issuer:          "test-issuer",
	}

	tm := NewTokenManager(config)

	userID := uuid.New()
	email := "test@example.com"
	displayName := "Test User"
	role := "admin"
	permissions := []string{"users:create", "rules:create"}

	// Test token issuance
	token, err := tm.IssueAccessToken(userID, email, displayName, role, permissions, "s1")
	require.NoError(t, err)
	assert.NotEmpty(t, token)

	// Test token verification
	claims, err := tm.VerifyAccessToken(token)
	require.NoError(t, err)
	assert.Equal(t, userID, claims.UserID)
	assert.Equal(t, email, claims.Email)
	assert.Equal(t, displayName, claims.DisplayName)
	assert.Equal(t, role, claims.Role)
	assert.Equal(t, permissions, claims.Permissions)

	// Verify not expired
	assert.False(t, tm.IsTokenExpired(claims))
}

func TestTokenExpiration(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	config := TokenConfig{
		PrivateKey:      privateKey,
		PublicKey:       &privateKey.PublicKey,
		AccessTokenTTL:  1 * time.Millisecond, // Very short TTL for testing
		RefreshTokenTTL: 7 * 24 * time.Hour,
	}

	tm := NewTokenManager(config)

	userID := uuid.New()
	token, err := tm.IssueAccessToken(userID, "test@example.com", "Test", "admin", []string{}, "s1")
	require.NoError(t, err)

	// Wait for token to expire
	time.Sleep(10 * time.Millisecond)

	claims, err := tm.VerifyAccessToken(token)
	// Should fail due to expiration
	assert.Error(t, err)
	_ = claims
}

func TestRefreshTokenGeneration(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	config := TokenConfig{
		PrivateKey: privateKey,
		PublicKey:  &privateKey.PublicKey,
	}

	tm := NewTokenManager(config)

	token1 := tm.IssueRefreshToken()
	token2 := tm.IssueRefreshToken()

	assert.NotEmpty(t, token1)
	assert.NotEmpty(t, token2)
	assert.NotEqual(t, token1, token2) // Tokens should be unique
}

func TestTokenTTLCalculation(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	config := TokenConfig{
		PrivateKey:     privateKey,
		PublicKey:      &privateKey.PublicKey,
		AccessTokenTTL: 15 * time.Minute,
	}

	tm := NewTokenManager(config)

	userID := uuid.New()
	token, err := tm.IssueAccessToken(userID, "test@example.com", "Test", "admin", []string{}, "s1")
	require.NoError(t, err)

	claims, err := tm.VerifyAccessToken(token)
	require.NoError(t, err)

	ttl := tm.GetTokenTTL(claims)
	assert.Greater(t, ttl, 14*time.Minute) // Should be close to 15 minutes
	assert.Less(t, ttl, 15*time.Minute)
}

func TestInvalidTokenRejection(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	config := TokenConfig{
		PrivateKey: privateKey,
		PublicKey:  &privateKey.PublicKey,
	}

	tm := NewTokenManager(config)

	// Try to verify invalid token
	_, err = tm.VerifyAccessToken("invalid.token.string")
	assert.Error(t, err)
}

func TestMFATokenIssuance(t *testing.T) {
	// Behavior 1: IssueMFAToken signs a JWT with sub=userID, mfa_pending=true, exp=now+2min
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	config := TokenConfig{
		PrivateKey:      privateKey,
		PublicKey:       &privateKey.PublicKey,
		AccessTokenTTL:  15 * time.Minute,
		RefreshTokenTTL: 7 * 24 * time.Hour,
		Issuer:          "test-issuer",
	}

	tm := NewTokenManager(config)
	userID := uuid.New()

	token, err := tm.IssueMFAToken(&User{ID: userID})
	require.NoError(t, err)
	assert.NotEmpty(t, token)
}

func TestMFATokenVerification(t *testing.T) {
	// Behavior 2: VerifyMFAToken accepts a fresh mfa token and returns the userID
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	config := TokenConfig{
		PrivateKey:      privateKey,
		PublicKey:       &privateKey.PublicKey,
		AccessTokenTTL:  15 * time.Minute,
		RefreshTokenTTL: 7 * 24 * time.Hour,
		Issuer:          "test-issuer",
	}

	tm := NewTokenManager(config)
	userID := uuid.New()

	token, err := tm.IssueMFAToken(&User{ID: userID})
	require.NoError(t, err)

	claims, err := tm.VerifyMFAToken(token)
	require.NoError(t, err)
	assert.Equal(t, userID, claims.UserID)

	changed := time.Now()
	assert.True(t, claims.IsForPasswordOf(&User{ID: userID}))
	assert.False(t, claims.IsForPasswordOf(&User{ID: userID, PasswordChangedAt: &changed}))
}

func TestMFATokenExpiration(t *testing.T) {
	// Behavior 3: VerifyMFAToken rejects an expired token
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	config := TokenConfig{
		PrivateKey: privateKey,
		PublicKey:  &privateKey.PublicKey,
		Issuer:     "test-issuer",
	}

	tm := NewTokenManager(config)
	userID := uuid.New()

	// The MFA token lifetime is fixed, so sign an already-expired one here
	past := time.Now().Add(-time.Minute)
	unsigned := jwt.NewWithClaims(jwt.SigningMethodRS256, Claims{
		UserID:     userID,
		MFAPending: true,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    config.Issuer,
			Audience:  jwt.ClaimStrings{AudienceMFA},
			Subject:   userID.String(),
			IssuedAt:  jwt.NewNumericDate(past.Add(-2 * time.Minute)),
			ExpiresAt: jwt.NewNumericDate(past),
		},
	})
	unsigned.Header["typ"] = TypeMFA
	token, err := unsigned.SignedString(privateKey)
	require.NoError(t, err)

	_, err = tm.VerifyMFAToken(token)
	assert.ErrorIs(t, err, jwt.ErrTokenExpired, "expired MFA token should be rejected")
	assert.NotErrorIs(t, err, jwt.ErrTokenInvalidAudience, "expiry must be the only reason")
}

func TestMFATokenWithoutClaimRejected(t *testing.T) {
	// Behavior 4 & 5: VerifyMFAToken rejects a token whose `mfa_pending` claim is missing/false
	// AND rejects a normal access token (no mfa_pending claim)
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	config := TokenConfig{
		PrivateKey:      privateKey,
		PublicKey:       &privateKey.PublicKey,
		AccessTokenTTL:  15 * time.Minute,
		RefreshTokenTTL: 7 * 24 * time.Hour,
		Issuer:          "test-issuer",
	}

	tm := NewTokenManager(config)
	userID := uuid.New()

	// Issue a normal access token (no mfa_pending claim)
	accessToken, err := tm.IssueAccessToken(userID, "test@example.com", "Test", "admin", []string{}, "s1")
	require.NoError(t, err)

	// Try to verify it as an MFA token — should fail
	_, err = tm.VerifyMFAToken(accessToken)
	assert.Error(t, err, "access token without mfa_pending claim should be rejected")
}

// signTestToken signs a well-formed access token after mutate has altered it.
// The wire values are spelled out so a change to the constants is noticed.
func signTestToken(t *testing.T, key *rsa.PrivateKey, method jwt.SigningMethod, mutate func(*jwt.Token, *Claims)) string {
	t.Helper()
	now := time.Now()
	userID := uuid.New()
	claims := &Claims{
		UserID: userID,
		Role:   RoleAdmin,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "test-issuer",
			Audience:  jwt.ClaimStrings{"argus-api"},
			Subject:   userID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute)),
		},
	}
	token := jwt.NewWithClaims(method, claims)
	token.Header["typ"] = "at+jwt"
	if mutate != nil {
		mutate(token, claims)
	}
	signed, err := token.SignedString(key)
	require.NoError(t, err)
	return signed
}

func TestVerifyAccessToken_RejectsMFAToken(t *testing.T) {
	tm := createTestTokenManager(t)

	token, err := tm.IssueMFAToken(&User{ID: uuid.New()})
	require.NoError(t, err)

	claims, err := tm.VerifyAccessToken(token)
	assert.Error(t, err, "a password-only token must not verify as an access token")
	assert.Nil(t, claims)
}

func TestVerifyMFAToken_RejectsAccessToken(t *testing.T) {
	t.Run("issued access token", func(t *testing.T) {
		tm := createTestTokenManager(t)
		token, err := tm.IssueAccessToken(uuid.New(), "test@example.com", "Test", RoleAdmin, nil, "s1")
		require.NoError(t, err)

		claims, err := tm.VerifyMFAToken(token)
		assert.Error(t, err)
		assert.Nil(t, claims)
	})

	// The type and audience must be enough on their own, without the flag.
	t.Run("access type and audience with mfa_pending set", func(t *testing.T) {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)
		tm := NewTokenManager(TokenConfig{PrivateKey: key, PublicKey: &key.PublicKey, Issuer: "test-issuer"})
		token := signTestToken(t, key, jwt.SigningMethodRS256, func(_ *jwt.Token, c *Claims) { c.MFAPending = true })

		claims, err := tm.VerifyMFAToken(token)
		assert.Error(t, err)
		assert.Nil(t, claims)
	})
}

func TestVerifyAccessToken_RejectsWrongIssuerAudienceTypeAlg(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tm := NewTokenManager(TokenConfig{PrivateKey: key, PublicKey: &key.PublicKey, Issuer: "test-issuer"})

	// Control: the unaltered token verifies, so each case fails only for its own field.
	_, err = tm.VerifyAccessToken(signTestToken(t, key, jwt.SigningMethodRS256, nil))
	require.NoError(t, err)

	tests := []struct {
		name   string
		method jwt.SigningMethod
		mutate func(*jwt.Token, *Claims)
		want   error
	}{
		{"wrong issuer", jwt.SigningMethodRS256, func(_ *jwt.Token, c *Claims) { c.Issuer = "other" }, jwt.ErrTokenInvalidIssuer},
		{"missing issuer", jwt.SigningMethodRS256, func(_ *jwt.Token, c *Claims) { c.Issuer = "" }, jwt.ErrTokenRequiredClaimMissing},
		{"wrong audience", jwt.SigningMethodRS256, func(_ *jwt.Token, c *Claims) { c.Audience = jwt.ClaimStrings{"argus-mfa"} }, jwt.ErrTokenInvalidAudience},
		{"missing audience", jwt.SigningMethodRS256, func(_ *jwt.Token, c *Claims) { c.Audience = nil }, jwt.ErrTokenRequiredClaimMissing},
		{"mfa typ", jwt.SigningMethodRS256, func(tok *jwt.Token, _ *Claims) { tok.Header["typ"] = "argus-mfa+jwt" }, errTokenType},
		{"generic typ", jwt.SigningMethodRS256, func(tok *jwt.Token, _ *Claims) { tok.Header["typ"] = "JWT" }, errTokenType},
		{"missing typ", jwt.SigningMethodRS256, func(tok *jwt.Token, _ *Claims) { delete(tok.Header, "typ") }, errTokenType},
		{"non-string typ", jwt.SigningMethodRS256, func(tok *jwt.Token, _ *Claims) { tok.Header["typ"] = 1 }, errTokenType},
		{"mfa_pending set", jwt.SigningMethodRS256, func(_ *jwt.Token, c *Claims) { c.MFAPending = true }, errMFAPending},
		{"missing expiry", jwt.SigningMethodRS256, func(_ *jwt.Token, c *Claims) { c.ExpiresAt = nil }, jwt.ErrTokenRequiredClaimMissing},
		{"PS256", jwt.SigningMethodPS256, nil, jwt.ErrTokenSignatureInvalid},
		{"RS512", jwt.SigningMethodRS512, nil, jwt.ErrTokenSignatureInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claims, err := tm.VerifyAccessToken(signTestToken(t, key, tt.method, tt.mutate))
			assert.ErrorIs(t, err, tt.want)
			assert.Nil(t, claims)
		})
	}
}
