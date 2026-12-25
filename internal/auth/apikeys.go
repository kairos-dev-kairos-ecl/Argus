package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mr-tron/base58"
)

const APIKeyPrefix = "argus_sk_"

// What a key may do. A key needs at least one of them.
const (
	ScopeSignalsWrite = "signals:write"
	ScopeSignalsRead  = "signals:read"
)

// ValidScopes are all scopes there are.
var ValidScopes = []string{ScopeSignalsWrite, ScopeSignalsRead}

var (
	ErrAPIKeyNotFound = errors.New("api key not found")
	ErrAPIKeyRevoked  = errors.New("api key revoked")
	ErrAPIKeyExpired  = errors.New("api key expired")
	// ErrAppNotFound means that a key was to be made for an app that does not exist
	ErrAppNotFound = errors.New("app not found")
)

type APIKey struct {
	ID         uuid.UUID
	UserID     uuid.UUID // the key works only while this user is active
	AppID      string    // the app that its signals belong to, and that it can read
	Name       string
	KeyPrefix  string
	KeyHash    string
	Scopes     []string
	LastUsedAt *time.Time
	ExpiresAt  *time.Time
	RevokedAt  *time.Time
	CreatedAt  time.Time
}

// HasScope reports whether the key has the scope.
func (k *APIKey) HasScope(scope string) bool { return slices.Contains(k.Scopes, scope) }

type ApiKeyStore interface {
	// Create saves a key for its user. It returns ErrNotPermitted if they are no
	// longer allowed to create keys, and ErrAppNotFound if there is no such app.
	Create(ctx context.Context, k *APIKey) error
	// GetByHash returns nil or ErrAPIKeyNotFound if there is no such key, or if the
	// user it belongs to is not active.
	GetByHash(ctx context.Context, hash string) (*APIKey, error)
	ListByUser(ctx context.Context, userID uuid.UUID) ([]*APIKey, error)
	// Revoke ends a key for actorID: their own, or for an admin any. It returns
	// ErrNotPermitted if they are not active or may not, and ErrAPIKeyNotFound.
	Revoke(ctx context.Context, actorID, id uuid.UUID) error
	TouchLastUsed(ctx context.Context, id uuid.UUID, t time.Time) error
}

// CheckScopes returns the scopes without repetitions, or an InputError if there are
// none or one does not exist.
func CheckScopes(scopes []string) ([]string, error) {
	var checked []string
	for _, scope := range scopes {
		if !slices.Contains(ValidScopes, scope) {
			return nil, &InputError{"unknown scope; the scopes are " + strings.Join(ValidScopes, " and ")}
		}
		if !slices.Contains(checked, scope) {
			checked = append(checked, scope)
		}
	}
	if len(checked) == 0 {
		return nil, &InputError{"at least one scope is required: " + strings.Join(ValidScopes, " or ")}
	}
	return checked, nil
}

// NewAPIKey returns a new key, which is not saved yet, and what its owner sends,
// which cannot be had again.
func NewAPIKey(userID uuid.UUID, appID, name string, scopes []string) (*APIKey, string, error) {
	full, prefix, hash, err := GenerateAPIKey()
	if err != nil {
		return nil, "", err
	}
	return &APIKey{ID: uuid.New(), UserID: userID, AppID: appID, Name: name, KeyPrefix: prefix, KeyHash: hash,
		Scopes: scopes, CreatedAt: time.Now()}, full, nil
}

// GenerateAPIKey returns (fullKey, prefix12, hashHex).
// fullKey = "argus_sk_" + base58(32 random bytes). Shown to user once.
// prefix12 = first 12 chars of fullKey (for UI display).
// hashHex = sha256(fullKey) as lowercase hex.
func GenerateAPIKey() (string, string, string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", "", fmt.Errorf("rand: %w", err)
	}
	full := APIKeyPrefix + base58.Encode(buf)
	prefix := full
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	return full, prefix, HashAPIKey(full), nil
}

// HashAPIKey returns sha256 hex (lowercase, 64 chars)
func HashAPIKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// ValidateAPIKey is a package-level function, NOT a method on ApiKeyStore.
// It hashes the raw key internally (callers pass the raw key from the header),
// looks it up, and returns error if not found, revoked, or expired. A key whose
// owner is not active is not found. If the store fails the error matches
// ErrAuthUnavailable.
// Updates last_used_at on success (best-effort), at most once a minute.
// Nothing is cached, so a key stops working at once.
func ValidateAPIKey(ctx context.Context, store ApiKeyStore, rawKey string) (*APIKey, error) {
	k, err := store.GetByHash(ctx, HashAPIKey(rawKey))
	if err != nil && !errors.Is(err, ErrAPIKeyNotFound) {
		return nil, fmt.Errorf("%w: %w", ErrAuthUnavailable, err)
	}
	if err != nil || k == nil {
		return nil, ErrAPIKeyNotFound
	}
	if k.RevokedAt != nil {
		return nil, ErrAPIKeyRevoked
	}
	if k.ExpiresAt != nil && k.ExpiresAt.Before(time.Now()) {
		return nil, ErrAPIKeyExpired
	}
	// Best-effort touch; do not fail validation if it errors.
	if k.LastUsedAt == nil || time.Since(*k.LastUsedAt) >= touchInterval {
		_ = store.TouchLastUsed(ctx, k.ID, time.Now())
	}
	return k, nil
}
