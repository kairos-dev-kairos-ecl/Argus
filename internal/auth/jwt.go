package auth

import (
	"crypto/rsa"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// Each kind of token has its own typ header and audience, so one kind can never
// be accepted where the other is expected.
const (
	// TypeAccess is the typ header of an access token (RFC 9068).
	TypeAccess = "at+jwt"
	// TypeMFA is the typ header of a token that proves only a password.
	TypeMFA = "argus-mfa+jwt"

	// AudienceAccess is the audience of an access token.
	AudienceAccess = "argus-api"
	// AudienceMFA is the audience of a token that proves only a password.
	AudienceMFA = "argus-mfa"
)

var (
	errTokenType  = errors.New("unexpected token type")
	errMFAPending = errors.New("unexpected mfa_pending claim")
)

// Claims represents JWT claims for Argus access and MFA tokens
type Claims struct {
	UserID      uuid.UUID `json:"sub"`
	Email       string    `json:"email"`
	DisplayName string    `json:"name"`
	Role        string    `json:"role"`
	Permissions []string  `json:"permissions"`
	TokenID     string    `json:"jti"`
	SessionID   string    `json:"session_id"`
	MFAPending  bool      `json:"mfa_pending,omitempty"`
	// PasswordChangedAt is set in MFA tokens only: the time in microseconds at
	// which the password that was checked had been set, or 0.
	PasswordChangedAt int64 `json:"pwd_at,omitempty"`
	jwt.RegisteredClaims
}

// TokenConfig holds JWT signing/verification configuration
type TokenConfig struct {
	PrivateKey      *rsa.PrivateKey
	PublicKey       *rsa.PublicKey
	AccessTokenTTL  time.Duration
	RefreshTokenTTL time.Duration
	Issuer          string
}

// TokenManager handles JWT signing, verification, and refresh logic
type TokenManager struct {
	config TokenConfig
}

// NewTokenManager creates a new token manager
func NewTokenManager(cfg TokenConfig) *TokenManager {
	if cfg.AccessTokenTTL == 0 {
		cfg.AccessTokenTTL = 15 * time.Minute
	}
	if cfg.RefreshTokenTTL == 0 {
		cfg.RefreshTokenTTL = 7 * 24 * time.Hour
	}
	if cfg.Issuer == "" {
		cfg.Issuer = "argus-xdr"
	}
	return &TokenManager{config: cfg}
}

// IssueAccessToken creates a signed JWT access token for a saved session
func (tm *TokenManager) IssueAccessToken(userID uuid.UUID, email, displayName, role string, permissions []string, sessionID string) (string, error) {
	if sessionID == "" {
		return "", errors.New("an access token needs a session")
	}
	now := time.Now()
	expiresAt := now.Add(tm.config.AccessTokenTTL)

	claims := Claims{
		UserID:      userID,
		Email:       email,
		DisplayName: displayName,
		Role:        role,
		Permissions: permissions,
		TokenID:     uuid.New().String(),
		SessionID:   sessionID,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    tm.config.Issuer,
			Audience:  jwt.ClaimStrings{AudienceAccess},
			Subject:   userID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			NotBefore: jwt.NewNumericDate(now),
		},
	}

	return tm.sign(TypeAccess, claims)
}

// IssueRefreshToken creates a refresh token (just a random string, content not important)
// The hash is stored in the database; the token string is returned
func (tm *TokenManager) IssueRefreshToken() string {
	return uuid.New().String()
}

// sign signs claims with RS256 and marks the token as the given type.
func (tm *TokenManager) sign(typ string, claims Claims) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["typ"] = typ
	return token.SignedString(tm.config.PrivateKey)
}

// verify checks the signature and every property that tells one kind of token
// from another. It returns nil claims on any error.
func (tm *TokenManager) verify(tokenString, typ, audience string, mfaPending bool) (*Claims, error) {
	claims := &Claims{}
	token, err := jwt.ParseWithClaims(tokenString, claims,
		func(*jwt.Token) (interface{}, error) { return tm.config.PublicKey, nil },
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(tm.config.Issuer),
		jwt.WithAudience(audience),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return nil, fmt.Errorf("token parsing failed: %w", err)
	}
	if got, ok := token.Header["typ"].(string); !ok || got != typ {
		return nil, errTokenType
	}
	if claims.MFAPending != mfaPending {
		return nil, errMFAPending
	}
	return claims, nil
}

// VerifyAccessToken verifies and parses a JWT access token.
// It rejects MFA tokens, which prove only a password.
func (tm *TokenManager) VerifyAccessToken(tokenString string) (*Claims, error) {
	return tm.verify(tokenString, TypeAccess, AudienceAccess, false)
}

// VerifyTokenSignature verifies only the signature without checking expiry
// Used for refresh token validation (we allow expired tokens if refresh is valid)
func (tm *TokenManager) VerifyTokenSignature(tokenString string) (*Claims, error) {
	claims := &Claims{}
	token, err := jwt.ParseWithClaims(tokenString, claims, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return tm.config.PublicKey, nil
	}, jwt.WithoutClaimsValidation())

	if err != nil {
		return nil, fmt.Errorf("token parsing failed: %w", err)
	}

	if !token.Valid {
		return nil, fmt.Errorf("invalid token signature")
	}

	return claims, nil
}

// IsTokenExpired checks if a token's expiry claim has passed
func (tm *TokenManager) IsTokenExpired(claims *Claims) bool {
	if claims.ExpiresAt == nil {
		return false
	}
	return claims.ExpiresAt.Before(time.Now())
}

// GetTokenTTL calculates remaining TTL for a token
func (tm *TokenManager) GetTokenTTL(claims *Claims) time.Duration {
	if claims.ExpiresAt == nil {
		return 0
	}
	ttl := claims.ExpiresAt.Time.Sub(time.Now())
	if ttl < 0 {
		return 0
	}
	return ttl
}

// IssueMFAToken creates a signed JWT MFA token with a 2-minute TTL and mfa_pending claim.
// Used when a user with MFA enabled has successfully authenticated with their password,
// but still needs to provide a valid TOTP code or backup code.
func (tm *TokenManager) IssueMFAToken(user *User) (string, error) {
	now := time.Now()
	expiresAt := now.Add(2 * time.Minute)

	claims := Claims{
		UserID:            user.ID,
		MFAPending:        true,
		PasswordChangedAt: passwordVersion(user),
		TokenID:           uuid.New().String(),
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    tm.config.Issuer,
			Audience:  jwt.ClaimStrings{AudienceMFA},
			Subject:   user.ID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			NotBefore: jwt.NewNumericDate(now),
		},
	}

	return tm.sign(TypeMFA, claims)
}

// VerifyMFAToken verifies an MFA token and returns its claims. It rejects access
// tokens. The caller must also check IsForPasswordOf.
func (tm *TokenManager) VerifyMFAToken(tokenString string) (*Claims, error) {
	return tm.verify(tokenString, TypeMFA, AudienceMFA, true)
}

// IsForPasswordOf reports whether the user still has the password that the MFA
// token was issued for. It compares the time of the last change itself: the
// token's issue time has whole seconds, and comes from another clock.
func (c *Claims) IsForPasswordOf(user *User) bool {
	return c.PasswordChangedAt == passwordVersion(user)
}

func passwordVersion(user *User) int64 {
	if user.PasswordChangedAt == nil {
		return 0
	}
	return user.PasswordChangedAt.UnixMicro()
}
