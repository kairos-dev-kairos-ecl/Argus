package auth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// SessionCacheTTL is how long a session that was found valid is trusted, and
	// so how long another process may accept one that has ended.
	SessionCacheTTL = 30 * time.Second

	// touchInterval is how old the recorded last use may get before it is
	// written again. The idle limit can be early by this and the cache time.
	touchInterval = time.Minute
)

// SessionChecker decides whether the session of an access token still counts.
type SessionChecker struct {
	store SessionStore
	users UserStore
	ttl   time.Duration
	now   func() time.Time

	mu    sync.Mutex
	valid map[string]validSession // by session ID
	// invalidations counts calls of Invalidate, so that a check that began
	// before one does not cache what it read
	invalidations uint64
	nextSweep     time.Time
}

type validSession struct {
	userID string
	role   string
	until  time.Time
}

// NewSessionChecker creates a checker that trusts a valid session for ttl.
func NewSessionChecker(store SessionStore, users UserStore, ttl time.Duration) *SessionChecker {
	return &SessionChecker{store: store, users: users, ttl: ttl, now: time.Now, valid: map[string]validSession{}}
}

// Check returns nil if the session is live, belongs to the user, and the user is
// active and has the role, which is the one in the access token. It returns
// ErrSessionInvalid if not, and an error that matches ErrAuthUnavailable if it
// cannot tell. Only valid sessions are cached.
func (c *SessionChecker) Check(ctx context.Context, sessionID, userID, role string) error {
	if sessionID == "" || userID == "" {
		return ErrSessionInvalid
	}
	now := c.now()
	c.mu.Lock()
	cached, ok := c.valid[sessionID]
	invalidations := c.invalidations
	c.mu.Unlock()
	if ok && cached.userID == userID && cached.role == role && now.Before(cached.until) {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, storeTimeout) // for the whole check
	defer cancel()
	sess, err := c.load(ctx, sessionID, userID, role, now)
	if errors.Is(err, ErrSessionInvalid) {
		return ErrSessionInvalid
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAuthUnavailable, err)
	}

	until := now.Add(c.ttl)
	if expires := time.Unix(sess.ExpiresAt, 0); expires.Before(until) {
		until = expires
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.invalidations == invalidations {
		c.sweep(now)
		c.valid[sessionID] = validSession{userID: userID, role: role, until: until}
	}
	return nil
}

func (c *SessionChecker) load(ctx context.Context, sessionID, userID, role string, now time.Time) (*Session, error) {
	id, err := uuid.Parse(userID)
	if err != nil {
		return nil, ErrSessionInvalid
	}
	sess, err := c.store.GetSessionByID(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if sess.UserID != userID || !sess.Live(now) {
		return nil, ErrSessionInvalid
	}
	user, err := c.users.GetUserByID(ctx, id)
	if errors.Is(err, ErrUserNotFound) || (err == nil && (user.Status != "active" || user.Role != role)) {
		return nil, ErrSessionInvalid
	}
	if err != nil {
		return nil, err
	}
	if now.Sub(time.Unix(sess.LastUsedAt, 0)) >= touchInterval {
		if err := c.store.TouchSession(ctx, sessionID); err != nil {
			return nil, err
		}
	}
	return sess, nil
}

// Invalidate makes the next Check of every session of the user look at the
// database. Call it after the change is committed.
func (c *SessionChecker) Invalidate(userID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.invalidations++
	for id, s := range c.valid {
		if s.userID == userID {
			delete(c.valid, id)
		}
	}
}

// sweep drops entries that ran out, at most once per ttl.
func (c *SessionChecker) sweep(now time.Time) {
	if now.Before(c.nextSweep) {
		return
	}
	c.nextSweep = now.Add(c.ttl)
	for id, s := range c.valid {
		if !now.Before(s.until) {
			delete(c.valid, id)
		}
	}
}
