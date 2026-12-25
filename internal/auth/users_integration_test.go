//go:build integration

package auth_test

import (
	"context"
	"encoding/base64"
	"sync"
	"testing"
	"time"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/storage"
	"github.com/argusxdr/argus/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

const testPassword = "correct horse battery"

func newDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pg, err := storage.NewPostgres(context.Background(), testdb.Postgres(t))
	require.NoError(t, err)
	t.Cleanup(pg.Close)
	return pg.Pool
}

func insertUser(t *testing.T, db *pgxpool.Pool) uuid.UUID {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	require.NoError(t, err)
	id := uuid.New()
	_, err = db.Exec(context.Background(), `
		INSERT INTO users (id, email, display_name, role, status, password_hash)
		VALUES ($1, $2, 'Test User', 'analyst', 'active', $3)`, id, id.String()+"@example.com", string(hash))
	require.NoError(t, err)
	return id
}

func setAccess(t *testing.T, users *auth.PgUserStore, id uuid.UUID, role, status string) {
	t.Helper()
	_, err := users.SetAccessByOperator(context.Background(), id, role, status)
	require.NoError(t, err)
}

func email(id uuid.UUID) string { return id.String() + "@example.com" }

// pausingStore runs afterRead between a login's read of the user and everything
// the login does with it, so the interleaving does not depend on timing.
type pausingStore struct {
	auth.UserStore
	afterRead func()
}

func (s pausingStore) GetUserByEmail(ctx context.Context, email string) (*auth.User, error) {
	user, err := s.UserStore.GetUserByEmail(ctx, email)
	s.afterRead()
	return user, err
}

func TestLogin_KeepsChangesMadeWhileItRuns(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	users := auth.NewPgUserStore(db)
	mfa, err := auth.NewMFAService(auth.NewPgMFAStore(db), auth.NewUserService(users, notBreached{}),
		base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)

	for _, password := range []string{testPassword, "wrong"} {
		// login reads the user, then change happens, then the login finishes
		login := func(id uuid.UUID, change func()) (*auth.User, error) {
			store := pausingStore{UserStore: auth.NewPgUserStore(db), afterRead: change}
			return auth.NewUserService(store, notBreached{}).AuthenticateUser(ctx, email(id), password, "192.0.2.1")
		}
		ok := password == testPassword

		t.Run("enrolment/"+password, func(t *testing.T) {
			id := insertUser(t, db)
			var codes []string
			user, err := login(id, func() {
				secret, _, err := mfa.Enroll(ctx, id, testPassword)
				require.NoError(t, err)
				code, err := totp.GenerateCode(secret, time.Now())
				require.NoError(t, err)
				codes, err = mfa.Confirm(ctx, id, code)
				require.NoError(t, err)
			})
			assert.Equal(t, ok, err == nil)
			if ok {
				assert.True(t, user.MFAEnabled, "the login would skip the second factor")
			}

			assert.NoError(t, mfa.Challenge(ctx, id, "", codes[0]), "MFA is no longer on")
		})

		t.Run("role change/"+password, func(t *testing.T) {
			id := insertUser(t, db)
			user, err := login(id, func() { setAccess(t, users, id, "viewer", "") })
			assert.Equal(t, ok, err == nil)
			if ok {
				assert.Equal(t, "viewer", user.Role, "the login would issue a token for the old role")
			}

			var role string
			require.NoError(t, db.QueryRow(ctx, `SELECT role FROM users WHERE id=$1`, id).Scan(&role))
			assert.Equal(t, "viewer", role)
		})

		t.Run("suspension/"+password, func(t *testing.T) {
			id := insertUser(t, db)
			_, err := login(id, func() { setAccess(t, users, id, "", "suspended") })
			assert.Error(t, err, "a suspended user logged in")

			var status string
			require.NoError(t, db.QueryRow(ctx, `SELECT status FROM users WHERE id=$1`, id).Scan(&status))
			assert.Equal(t, "suspended", status)
		})

		t.Run("password change/"+password, func(t *testing.T) {
			id := insertUser(t, db)
			_, err := login(id, func() { require.NoError(t, users.SetPasswordHash(ctx, id, "new")) })
			assert.Error(t, err, "logged in with a password that is no longer set")

			var hash string
			require.NoError(t, db.QueryRow(ctx, `SELECT password_hash FROM users WHERE id=$1`, id).Scan(&hash))
			assert.Equal(t, "new", hash)
		})
	}
}

func TestLogin_ParallelWrongPasswordsLock(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	id := insertUser(t, db)

	// Nobody continues until all five have read the user
	var read, done sync.WaitGroup
	read.Add(5)
	svc := auth.NewUserService(pausingStore{
		UserStore: auth.NewPgUserStore(db),
		afterRead: func() { read.Done(); read.Wait() },
	}, notBreached{})
	for range 5 {
		done.Add(1)
		go func() {
			defer done.Done()
			_, err := svc.AuthenticateUser(ctx, email(id), "wrong", "192.0.2.1")
			assert.Error(t, err)
		}()
	}
	done.Wait()

	var count int
	var lockedUntil *time.Time
	require.NoError(t, db.QueryRow(ctx,
		`SELECT failed_login_count, locked_until FROM users WHERE id=$1`, id).Scan(&count, &lockedUntil))
	assert.Equal(t, 5, count)
	require.NotNil(t, lockedUntil, "not locked")
	assert.WithinDuration(t, time.Now().Add(15*time.Minute), *lockedUntil, time.Minute)

	_, err := auth.NewUserService(auth.NewPgUserStore(db), notBreached{}).AuthenticateUser(ctx, email(id), testPassword, "")
	assert.Error(t, err, "the right password worked while locked")
}

// A right guess sent together with the wrong ones must not outrun the lock.
func TestLogin_RefusedIfLockedWhileItRuns(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	id := insertUser(t, db)
	store := pausingStore{UserStore: auth.NewPgUserStore(db), afterRead: func() {
		_, err := db.Exec(ctx, `UPDATE users SET failed_login_count=5, locked_until=now()+interval '15 minutes' WHERE id=$1`, id)
		require.NoError(t, err)
	}}

	_, err := auth.NewUserService(store, notBreached{}).AuthenticateUser(ctx, email(id), testPassword, "")
	assert.Error(t, err)

	var locked bool
	require.NoError(t, db.QueryRow(ctx, `SELECT locked_until > now() FROM users WHERE id=$1`, id).Scan(&locked))
	assert.True(t, locked, "the login removed the lock")
}

func TestUserStore_UnknownUser(t *testing.T) {
	store := auth.NewPgUserStore(newDB(t))
	ctx, id := context.Background(), uuid.New()
	assert.ErrorIs(t, store.RecordLoginFailure(ctx, id, 5, time.Minute), auth.ErrUserNotFound)
	assert.ErrorIs(t, store.SetPasswordHash(ctx, id, "hash"), auth.ErrUserNotFound)
	assert.ErrorIs(t, store.ChangePassword(ctx, id, "old", "new", ""), auth.ErrInvalidCredentials)
	_, err := store.SetAccessByOperator(ctx, id, "viewer", "active")
	assert.ErrorIs(t, err, auth.ErrUserNotFound)
	for _, actor := range []uuid.UUID{id, {}} {
		_, err = store.SetAccess(ctx, actor, id, "viewer", "active")
		assert.ErrorIs(t, err, auth.ErrNotAdmin)
	}
	_, err = store.RecordLoginSuccess(ctx, id, "hash", "")
	assert.ErrorIs(t, err, auth.ErrInvalidCredentials)
}

// A role is in the token. Another server, which nobody tells about the change,
// may take the token for 30 more seconds and no longer.
func TestSetRole_ReachesOtherServersIn30Seconds(t *testing.T) {
	ctx := context.Background()
	db := newDB(t)
	users := auth.NewPgUserStore(db)
	svc := auth.NewUserService(users, notBreached{})
	store := auth.NewPgSessionStore(db, 0)
	for name, change := range map[string]func(id uuid.UUID) error{
		"role": func(id uuid.UUID) error { _, err := svc.SetAccessByOperator(ctx, id, auth.RoleViewer, ""); return err },
		"status": func(id uuid.UUID) error {
			_, err := svc.SetAccessByOperator(ctx, id, "", auth.StatusSuspended)
			return err
		},
		"password reset": func(id uuid.UUID) error { return svc.ResetPassword(ctx, id, "another horse battery") },
	} {
		t.Run(name, func(t *testing.T) {
			id := insertUser(t, db)
			user, err := users.GetUserByID(ctx, id)
			require.NoError(t, err)
			now := time.Now()
			other := auth.NewSessionChecker(store, users, auth.SessionCacheTTL)
			other.SetClock(func() time.Time { return now })
			_, sess, _, err := auth.NewSessionManager(store, other, 0).CreateSession(ctx, user, "", "")
			require.NoError(t, err)
			require.NoError(t, other.Check(ctx, sess.ID, id.String(), user.Role))

			require.NoError(t, change(id))
			now = now.Add(30 * time.Second)
			assert.ErrorIs(t, other.Check(ctx, sess.ID, id.String(), user.Role), auth.ErrSessionInvalid)
		})
	}
}

// The old password was right when it was checked, but no longer counts when the
// new one is saved.
func TestChangePassword_AccountChangesWhileItRuns(t *testing.T) {
	ctx := context.Background()
	db := newDB(t)
	users := auth.NewPgUserStore(db)
	for name, change := range map[string]string{
		"reset":     `UPDATE users SET password_hash = 'reset' WHERE id = $1`,
		"suspended": `UPDATE users SET status = 'suspended' WHERE id = $1`,
		"locked":    `UPDATE users SET locked_until = now() + interval '1 hour' WHERE id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			id := insertUser(t, db)
			var before string
			// The breach check is the last step before the password is saved
			svc := auth.NewUserService(users, duringCheck(func() {
				_, err := db.Exec(ctx, change, id)
				require.NoError(t, err)
				require.NoError(t, db.QueryRow(ctx, `SELECT password_hash FROM users WHERE id = $1`, id).Scan(&before))
			}))
			assert.ErrorIs(t, svc.ChangePassword(ctx, id, testPassword, "another horse battery", ""), auth.ErrInvalidCredentials)
			var after string
			require.NoError(t, db.QueryRow(ctx, `SELECT password_hash FROM users WHERE id = $1`, id).Scan(&after))
			assert.Equal(t, before, after)
		})
	}
}

// duringCheck is a BreachChecker that runs a function and knows no password.
type duringCheck func()

func (f duringCheck) Breached(context.Context, string) bool { f(); return false }

func TestResetPassword_FollowsTheRules(t *testing.T) {
	ctx := context.Background()
	db := newDB(t)
	id := insertUser(t, db)
	users := auth.NewPgUserStore(db)
	var refused *auth.InputError
	assert.ErrorAs(t, auth.NewUserService(users, notBreached{}).ResetPassword(ctx, id, "14 characters!"), &refused)
	assert.ErrorAs(t, auth.NewUserService(users, allBreached{}).ResetPassword(ctx, id, "another horse battery"), &refused)
	_, err := auth.NewUserService(users, notBreached{}).AuthenticateUser(ctx, email(id), testPassword, "")
	assert.NoError(t, err, "the old password is gone")
}
