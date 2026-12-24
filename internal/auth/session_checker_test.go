package auth

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

// checkerFixture is a checker with a clock the test moves, over one session and
// its user. The embedded interfaces are nil: any other call panics.
type checkerFixture struct {
	SessionStore
	*SessionChecker
	sess    Session
	status  string
	sessErr error
	userErr error
	during  func() // runs after a read of the session
	reads   int
	touches int
	clock   time.Time
}

type checkerUsers struct {
	UserStore
	f *checkerFixture
}

func (u checkerUsers) GetUserByID(_ context.Context, id uuid.UUID) (*User, error) {
	return &User{ID: id, Status: u.f.status}, u.f.userErr
}

func (f *checkerFixture) GetSessionByID(ctx context.Context, id string) (*Session, error) {
	f.reads++
	if id != f.sess.ID {
		return nil, ErrSessionInvalid
	}
	sess := f.sess
	if f.during != nil {
		f.during()
	}
	return &sess, f.sessErr
}

func (f *checkerFixture) TouchSession(context.Context, string) error {
	f.touches++
	f.sess.LastUsedAt = f.clock.Unix()
	f.sess.IdleExpiresAt = f.clock.Add(DefaultSessionIdle).Unix()
	return nil
}

func newChecker() *checkerFixture {
	now := time.Unix(1_800_000_000, 0)
	f := &checkerFixture{clock: now, status: "active", sess: Session{
		ID: "s1", UserID: uuid.NewString(), LastUsedAt: now.Unix(),
		ExpiresAt: now.Add(DefaultSessionLifetime).Unix(), IdleExpiresAt: now.Add(DefaultSessionIdle).Unix(),
	}}
	f.SessionChecker = NewSessionChecker(f, checkerUsers{f: f}, SessionCacheTTL)
	f.now = func() time.Time { return f.clock }
	return f
}

func (f *checkerFixture) check() error {
	return f.Check(context.Background(), "s1", f.sess.UserID)
}

func TestSessionChecker_CachesValidSessionsFor30Seconds(t *testing.T) {
	f := newChecker()
	for range 3 {
		assert.NoError(t, f.check())
	}
	assert.Equal(t, 1, f.reads)

	f.status = "suspended" // by another process
	f.clock = f.clock.Add(29 * time.Second)
	assert.NoError(t, f.check())
	f.clock = f.clock.Add(time.Second)
	assert.ErrorIs(t, f.check(), ErrSessionInvalid)

	// A refusal is not cached
	f.status = "active"
	assert.NoError(t, f.check())
}

func TestSessionChecker_Refuses(t *testing.T) {
	revoked := int64(1)
	for name, change := range map[string]func(f *checkerFixture){
		"revoked":        func(f *checkerFixture) { f.sess.RevokedAt = &revoked },
		"expired":        func(f *checkerFixture) { f.sess.ExpiresAt = f.clock.Unix() },
		"idle":           func(f *checkerFixture) { f.sess.IdleExpiresAt = f.clock.Unix() },
		"suspended":      func(f *checkerFixture) { f.status = "suspended" },
		"user gone":      func(f *checkerFixture) { f.userErr = ErrUserNotFound },
		"unknown":        func(f *checkerFixture) { f.sessErr = ErrSessionInvalid },
		"no idle expiry": func(f *checkerFixture) { f.sess.IdleExpiresAt = 0 },
	} {
		f := newChecker()
		change(f)
		assert.ErrorIs(t, f.check(), ErrSessionInvalid, name)
		assert.Zero(t, f.touches, name)
	}

	f := newChecker()
	assert.NoError(t, f.check())
	ctx := context.Background()
	assert.ErrorIs(t, f.Check(ctx, "s1", uuid.NewString()), ErrSessionInvalid, "the cached session of another user")
	assert.ErrorIs(t, f.Check(ctx, "", f.sess.UserID), ErrSessionInvalid)
	assert.ErrorIs(t, f.Check(ctx, "s1", ""), ErrSessionInvalid)
	assert.ErrorIs(t, f.Check(ctx, "s1", "not a UUID"), ErrSessionInvalid)
}

func TestSessionChecker_StoreFailureIsNotAnAnswer(t *testing.T) {
	for name, fail := range map[string]func(f *checkerFixture, err error){
		"session": func(f *checkerFixture, err error) { f.sessErr = err },
		"user":    func(f *checkerFixture, err error) { f.userErr = err },
	} {
		f := newChecker()
		fail(f, errors.New("connection refused"))
		err := f.check()
		assert.ErrorIs(t, err, ErrAuthUnavailable, name)
		assert.NotErrorIs(t, err, ErrSessionInvalid, name)
		fail(f, nil)
		assert.NoError(t, f.check(), "%s: works again", name)
	}
}

func TestSessionChecker_NotCachedPastItsEnd(t *testing.T) {
	f := newChecker()
	f.sess.ExpiresAt = f.clock.Add(10 * time.Second).Unix()
	assert.NoError(t, f.check())
	f.clock = f.clock.Add(10 * time.Second)
	assert.ErrorIs(t, f.check(), ErrSessionInvalid)
}

func TestSessionChecker_Invalidate(t *testing.T) {
	f := newChecker()
	assert.NoError(t, f.check())
	f.status = "suspended"
	f.Invalidate(uuid.NewString())
	assert.NoError(t, f.check(), "another user")
	f.Invalidate(f.sess.UserID)
	assert.ErrorIs(t, f.check(), ErrSessionInvalid)
}

// The check read the session before it was revoked, and finishes afterwards.
func TestSessionChecker_InvalidateDuringACheck(t *testing.T) {
	f := newChecker()
	revoked := int64(1)
	f.during = func() {
		f.during = nil
		f.sess.RevokedAt = &revoked
		f.Invalidate(f.sess.UserID)
	}
	assert.NoError(t, f.check())
	assert.ErrorIs(t, f.check(), ErrSessionInvalid, "the old answer was cached")
}

// In steady use the session stays alive, for one write a minute at most.
func TestSessionChecker_RecordsUse(t *testing.T) {
	f := newChecker()
	const hours = 13
	for range hours * 360 {
		if !assert.NoError(t, f.check()) {
			return
		}
		f.clock = f.clock.Add(10 * time.Second)
	}
	assert.LessOrEqual(t, f.touches, hours*60)
	assert.Positive(t, f.touches)
}

func TestSessionChecker_ForgetsOldSessions(t *testing.T) {
	f := newChecker()
	for i := range 100 {
		f.sess.ID = fmt.Sprint("s", i)
		assert.NoError(t, f.Check(context.Background(), f.sess.ID, f.sess.UserID))
		f.clock = f.clock.Add(time.Second)
	}
	assert.Less(t, len(f.valid), 62)
}
