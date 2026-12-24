package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	// BearerScheme is the authorization scheme for JWT tokens
	BearerScheme = "Bearer"
	// ContextKeyUser is the context key for storing the authenticated user claims
	ContextKeyUser = "user"
)

// claimsKey is the private type used to avoid collisions on context.Context.
type contextKey string

const claimsKey contextKey = "argus_claims"

// SessionValidator checks the session of an access token, as SessionChecker does.
type SessionValidator interface {
	// Check returns nil for a valid session. An error that matches
	// ErrSessionInvalid is answered with 401 and any other with 503.
	Check(ctx context.Context, sessionID, userID string) error
}

// MiddlewareConfig holds configuration for auth middleware
type MiddlewareConfig struct {
	TokenManager     *TokenManager
	Sessions         SessionValidator // required
	Logger           *zap.Logger
	ExcludedPaths    map[string]bool
	ExcludedPrefixes []string // path prefix exclusions for parameterised routes
}

// AuthMiddleware validates JWT tokens, and the sessions they belong to, in HTTP
// requests. It panics if it is given nothing to check them with.
func AuthMiddleware(cfg MiddlewareConfig) func(next http.Handler) http.Handler {
	if cfg.TokenManager == nil || cfg.Sessions == nil {
		panic("auth: AuthMiddleware needs a TokenManager and Sessions")
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Check if path is excluded (exact match)
			if cfg.ExcludedPaths != nil && cfg.ExcludedPaths[r.URL.Path] {
				next.ServeHTTP(w, r)
				return
			}
			// Check if path starts with an excluded prefix (parameterised routes)
			for _, prefix := range cfg.ExcludedPrefixes {
				if strings.HasPrefix(r.URL.Path, prefix) {
					next.ServeHTTP(w, r)
					return
				}
			}

			// Extract token from Authorization header
			authHeader := r.Header.Get("Authorization")
			if authHeader == "" {
				http.Error(w, "missing authorization header", http.StatusUnauthorized)
				return
			}

			parts := strings.SplitN(authHeader, " ", 2)
			if len(parts) != 2 || parts[0] != BearerScheme {
				http.Error(w, "invalid authorization header", http.StatusUnauthorized)
				return
			}

			tokenString := parts[1]

			// Verify token
			claims, err := cfg.TokenManager.VerifyAccessToken(tokenString)
			if err != nil {
				if cfg.Logger != nil {
					cfg.Logger.Debug("token verification failed", zap.Error(err))
				}
				http.Error(w, "invalid token", http.StatusUnauthorized)
				return
			}

			// The token alone does not tell whether its session has ended
			if err := cfg.Sessions.Check(r.Context(), claims.SessionID, claims.UserID.String()); err != nil {
				if errors.Is(err, ErrSessionInvalid) {
					http.Error(w, "session ended", http.StatusUnauthorized)
					return
				}
				if cfg.Logger != nil {
					cfg.Logger.Error("failed to check session", zap.Error(err))
				}
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				return
			}

			// Token is valid, add to context and continue
			ctx := context.WithValue(r.Context(), ContextKeyUser, claims)
			// Also add to the new claimsKey for context extractors
			ctx = context.WithValue(ctx, claimsKey, claims)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// GetUserFromContext retrieves the authenticated user claims from the request context
func GetUserFromContext(r *http.Request) *Claims {
	claims, ok := r.Context().Value(ContextKeyUser).(*Claims)
	if !ok {
		return nil
	}
	return claims
}

// GetClaimsFromContext retrieves Claims from a plain context.Context.
// Used by audit logging code that has a context but not an *http.Request.
func GetClaimsFromContext(ctx context.Context) *Claims {
	claims, ok := ctx.Value(ContextKeyUser).(*Claims)
	if !ok {
		return nil
	}
	return claims
}

// RequireRole middleware ensures user has the specified role
func RequireRole(roles ...string) func(next http.Handler) http.Handler {
	roleMap := make(map[string]bool)
	for _, r := range roles {
		roleMap[r] = true
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := GetUserFromContext(r)
			if claims == nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}

			if !roleMap[claims.Role] {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// RequirePermission middleware ensures user has the specified permission
func RequirePermission(permission string) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := GetUserFromContext(r)
			if claims == nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}

			hasPermission := false
			for _, p := range claims.Permissions {
				if p == permission {
					hasPermission = true
					break
				}
			}

			if !hasPermission {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// hashToken creates a SHA256 hash of a token for secure storage.
func hashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// HashToken is the exported version of hashToken for use by other packages.
func HashToken(token string) string { return hashToken(token) }

// RequireAuth is AuthMiddleware without excluded paths: the outer router attaches
// it only to protected subtrees.
func RequireAuth(tm *TokenManager, sessions SessionValidator, log *zap.Logger) func(http.Handler) http.Handler {
	return AuthMiddleware(MiddlewareConfig{TokenManager: tm, Sessions: sessions, Logger: log})
}

// ClaimsFromContext retrieves Claims from a plain context.Context.
// Returns (nil, false) if no claims are in the context.
func ClaimsFromContext(ctx context.Context) (*Claims, bool) {
	c, ok := ctx.Value(claimsKey).(*Claims)
	return c, ok && c != nil
}

// UserIDFromContext retrieves the user ID from context.
// Returns (uuid.Nil, false) if no claims are in the context.
func UserIDFromContext(ctx context.Context) (uuid.UUID, bool) {
	c, ok := ClaimsFromContext(ctx)
	if !ok {
		return uuid.Nil, false
	}
	return c.UserID, true
}

// SessionIDFromContext retrieves the session ID from context.
// Returns ("", false) if no claims or session ID are in the context.
func SessionIDFromContext(ctx context.Context) (string, bool) {
	c, ok := ClaimsFromContext(ctx)
	if !ok || c.SessionID == "" {
		return "", false
	}
	return c.SessionID, true
}

// ContextWithClaims is a test helper that injects claims into a context
// using the internal claimsKey so that UserIDFromContext and SessionIDFromContext work.
func ContextWithClaims(ctx context.Context, claims *Claims) context.Context {
	return context.WithValue(ctx, claimsKey, claims)
}
