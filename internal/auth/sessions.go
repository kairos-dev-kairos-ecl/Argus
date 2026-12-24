package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultSessionIdle ends a session that was not used for this long.
	DefaultSessionIdle = 12 * time.Hour
	// DefaultSessionLifetime ends a session this long after the login.
	DefaultSessionLifetime = 7 * 24 * time.Hour

	// maxLiveSessions is how many a user can have. One more login ends the oldest.
	maxLiveSessions = 5
	// refreshGrace is how long a refresh token still works after its first use.
	refreshGrace = 10 * time.Second
)

var (
	// ErrSessionInvalid means that there is no such session, that it ended, or
	// that its user may not log in.
	ErrSessionInvalid = errors.New("session invalid")
	// ErrAuthUnavailable means that the session could not be checked. It must
	// never be taken for access.
	ErrAuthUnavailable = errors.New("authentication unavailable")
)

// RefreshTokenReusedError means that a refresh token was used again long after
// its first use, so somebody may have copied it. The session has been revoked.
// It matches ErrSessionInvalid.
type RefreshTokenReusedError struct {
	SessionID string
	UserID    string
}

func (e *RefreshTokenReusedError) Error() string { return "refresh token used again, session revoked" }
func (e *RefreshTokenReusedError) Unwrap() error { return ErrSessionInvalid }

// SessionStore persists sessions. Callers go through SessionManager, which also
// tells the SessionChecker about sessions that ended.
type SessionStore interface {
	// CreateSession inserts a session for authenticated, the user as read when
	// the login was checked, and returns the user as it is now. The database
	// sets the times of creation and last use. It returns
	// ErrInvalidCredentials and changes nothing if the account is no longer
	// active, or its password or its use of MFA has changed since. Otherwise it
	// also revokes the oldest live sessions over the limit.
	CreateSession(ctx context.Context, sess *Session, authenticated *User) (*User, error)
	// GetSessionByID returns ErrSessionInvalid if there is none. The session may
	// have ended: see Session.Live.
	GetSessionByID(ctx context.Context, id string) (*Session, error)
	// GetSessionByUserID retrieves all sessions of a user, also those that ended
	GetSessionByUserID(ctx context.Context, userID string) ([]Session, error)
	// TouchSession records that the session is in use
	TouchSession(ctx context.Context, sessionID string) error
	// RefreshSession exchanges a refresh token for the next one. The old one
	// still works for a few seconds, with the same answer. Used later than that,
	// it revokes the session and the error is a RefreshTokenReusedError. Any
	// other reason to refuse is ErrSessionInvalid.
	RefreshSession(ctx context.Context, refreshToken string) (next string, sess *Session, user *User, err error)
	// RevokeUserSession revokes one session if it belongs to the user, and
	// returns ErrSessionInvalid if not
	RevokeUserSession(ctx context.Context, userID, sessionID string) error
	// RevokeUserSessions revokes the user's sessions but the one called keep,
	// and returns how many
	RevokeUserSessions(ctx context.Context, userID, keep string) (int, error)
	// RevokeSessionByToken revokes the session of a refresh token, current or
	// used, and returns its user, or "" if there is no such session
	RevokeSessionByToken(ctx context.Context, refreshToken string) (userID string, err error)
}

// Session represents a user session
type Session struct {
	ID               string
	UserID           string
	RefreshTokenHash string
	UserAgent        string
	IPAddress        string // "" if unknown; the store drops what is not an address
	CreatedAt        int64
	ExpiresAt        int64
	RevokedAt        *int64
	LastUsedAt       int64
	IdleExpiresAt    int64 // set by the store: LastUsedAt plus the idle limit
}

// Live reports whether the session can be used. It does not look at the user.
func (s *Session) Live(now time.Time) bool {
	return s.RevokedAt == nil && now.Unix() < s.ExpiresAt && now.Unix() < s.IdleExpiresAt
}

// SessionManager is the way to start and end sessions. What it ends stops working
// at once in this process, and in others when their SessionChecker looks again.
//
// When an account changes, change it first and revoke its sessions afterwards,
// or do both in one transaction. In the other order a login can slip in between.
type SessionManager struct {
	store    SessionStore
	checker  *SessionChecker
	lifetime time.Duration
}

// NewSessionManager creates a new session manager. A lifetime of 0 means
// DefaultSessionLifetime.
func NewSessionManager(store SessionStore, checker *SessionChecker, lifetime time.Duration) *SessionManager {
	if lifetime == 0 {
		lifetime = DefaultSessionLifetime
	}
	return &SessionManager{store: store, checker: checker, lifetime: lifetime}
}

// CreateSession saves a session for authenticated, the user as read when every
// factor was checked. It returns the user as it is now. It returns
// ErrInvalidCredentials if the account has changed in a way that matters.
func (sm *SessionManager) CreateSession(ctx context.Context, authenticated *User, userAgent, ipAddress string) (refreshToken string, sess *Session, user *User, err error) {
	refreshToken = rand.Text()
	sess = &Session{
		ID:               uuid.New().String(),
		UserID:           authenticated.ID.String(),
		RefreshTokenHash: hashToken(refreshToken),
		UserAgent:        userAgent,
		IPAddress:        ipAddress,
		ExpiresAt:        time.Now().Add(sm.lifetime).Unix(),
	}
	user, err = sm.store.CreateSession(ctx, sess, authenticated)
	if err != nil {
		return "", nil, nil, err
	}
	sm.checker.Invalidate(sess.UserID) // the login may have ended the oldest session
	return refreshToken, sess, user, nil
}

// Refresh is SessionStore.RefreshSession.
func (sm *SessionManager) Refresh(ctx context.Context, refreshToken string) (next string, sess *Session, user *User, err error) {
	next, sess, user, err = sm.store.RefreshSession(ctx, refreshToken)
	var reused *RefreshTokenReusedError
	if errors.As(err, &reused) {
		sm.checker.Invalidate(reused.UserID)
	}
	return next, sess, user, err
}

// List returns the live sessions of a user, oldest first.
func (sm *SessionManager) List(ctx context.Context, userID uuid.UUID) ([]Session, error) {
	all, err := sm.store.GetSessionByUserID(ctx, userID.String())
	if err != nil {
		return nil, err
	}
	var live []Session
	now := time.Now()
	for _, s := range all {
		if s.Live(now) {
			live = append(live, s)
		}
	}
	return live, nil
}

// Revoke ends one session of the user. It returns ErrSessionInvalid if the user
// has no such session.
func (sm *SessionManager) Revoke(ctx context.Context, userID uuid.UUID, sessionID string) error {
	err := sm.store.RevokeUserSession(ctx, userID.String(), sessionID)
	sm.checker.Invalidate(userID.String())
	return err
}

// RevokeAll ends every session of the user but the one called keep, which can be
// "", and returns how many.
func (sm *SessionManager) RevokeAll(ctx context.Context, userID uuid.UUID, keep string) (int, error) {
	n, err := sm.store.RevokeUserSessions(ctx, userID.String(), keep)
	sm.checker.Invalidate(userID.String())
	return n, err
}

// RevokeByRefreshToken ends the session of a refresh token, if there is one.
func (sm *SessionManager) RevokeByRefreshToken(ctx context.Context, refreshToken string) error {
	userID, err := sm.store.RevokeSessionByToken(ctx, refreshToken)
	if userID != "" {
		sm.checker.Invalidate(userID)
	}
	return err
}

// nextRefreshToken derives the token that replaces refreshToken. It takes both
// the old token and the nonce, and the database holds only the nonce.
func nextRefreshToken(refreshToken string, nonce []byte) string {
	mac := hmac.New(sha256.New, []byte(refreshToken))
	mac.Write(nonce)
	return hex.EncodeToString(mac.Sum(nil))
}
