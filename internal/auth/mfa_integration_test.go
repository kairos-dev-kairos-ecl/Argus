//go:build integration

package auth_test

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const step = 30 * time.Second

// mfaFixture is the service with a clock the test moves, and one user.
type mfaFixture struct {
	*auth.MFAService
	t      *testing.T
	db     *pgxpool.Pool
	now    time.Time
	userID uuid.UUID
}

func newMFA(t *testing.T) *mfaFixture {
	t.Helper()
	db := newDB(t)
	svc, err := auth.NewMFAService(auth.NewPgMFAStore(db), auth.NewUserService(auth.NewPgUserStore(db), notBreached{}),
		base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)
	f := &mfaFixture{MFAService: svc, t: t, db: db, userID: insertUser(t, db), now: time.Unix(1_800_000_000, 0)}
	svc.SetClock(func() time.Time { return f.now })
	return f
}

// code returns the TOTP code of the step that is offset steps from now.
func (f *mfaFixture) code(secret string, offset int) string {
	f.t.Helper()
	code, err := totp.GenerateCode(secret, f.now.Add(time.Duration(offset)*step))
	require.NoError(f.t, err)
	return code
}

func (f *mfaFixture) enroll() string {
	f.t.Helper()
	secret, _, err := f.Enroll(context.Background(), f.userID, testPassword)
	require.NoError(f.t, err)
	return secret
}

// enable turns MFA on and moves the clock past the code this used.
func (f *mfaFixture) enable() (secret string, backupCodes []string) {
	f.t.Helper()
	secret = f.enroll()
	backupCodes, err := f.Confirm(context.Background(), f.userID, f.code(secret, 0))
	require.NoError(f.t, err)
	require.Len(f.t, backupCodes, 8)
	f.now = f.now.Add(10 * step)
	return secret, backupCodes
}

func (f *mfaFixture) challenge(code string) error {
	return f.Challenge(context.Background(), f.userID, code, "")
}

func (f *mfaFixture) backup(code string) error {
	return f.Challenge(context.Background(), f.userID, "", code)
}

func (f *mfaFixture) scan(sql string, dest ...any) {
	f.t.Helper()
	require.NoError(f.t, f.db.QueryRow(context.Background(), sql, f.userID).Scan(dest...))
}

// atOnce runs n calls that all wait for the user's row before any may proceed.
func (f *mfaFixture) atOnce(n int, call func(svc *auth.MFAService) error) []error {
	f.t.Helper()
	ctx := context.Background()
	cfg := f.db.Config()
	cfg.MaxConns = int32(n)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(f.t, err)
	defer pool.Close()
	svc, err := auth.NewMFAService(auth.NewPgMFAStore(pool), nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(f.t, err)
	svc.SetClock(func() time.Time { return f.now })

	holder, err := f.db.Begin(ctx)
	require.NoError(f.t, err)
	defer func() { _ = holder.Rollback(ctx) }()
	_, err = holder.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, f.userID)
	require.NoError(f.t, err)

	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = call(svc)
		}()
	}
	require.Eventually(f.t, func() bool {
		var waiting int
		err := f.db.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
		return err == nil && waiting == n
	}, 20*time.Second, 10*time.Millisecond, "not all calls are waiting")
	require.NoError(f.t, holder.Rollback(ctx))
	wg.Wait()
	return errs
}

func count(errs []error, target error) (n int) {
	for _, err := range errs {
		if errors.Is(err, target) {
			n++
		}
	}
	return n
}

func TestMFA_EnrolNeedsThePassword(t *testing.T) {
	f := newMFA(t)
	ctx := context.Background()

	for range 5 {
		_, _, err := f.Enroll(ctx, f.userID, "wrong")
		assert.ErrorIs(t, err, auth.ErrInvalidCredentials)
	}
	_, _, err := f.Enroll(ctx, f.userID, testPassword)
	assert.ErrorIs(t, err, auth.ErrInvalidCredentials, "guessing here must lock the account, as at login")

	_, err = f.db.Exec(ctx, `UPDATE users SET locked_until = NULL`)
	require.NoError(t, err)
	assert.NotEmpty(t, f.enroll())
}

func TestMFA_PendingSecretExpires(t *testing.T) {
	f := newMFA(t)
	ctx := context.Background()

	_, err := f.Confirm(ctx, f.userID, "123456")
	assert.ErrorIs(t, err, auth.ErrMFAEnrollmentExpired, "never enrolled")

	secret := f.enroll()
	f.now = f.now.Add(10 * time.Minute)
	_, err = f.Confirm(ctx, f.userID, f.code(secret, 0))
	assert.ErrorIs(t, err, auth.ErrMFAEnrollmentExpired)

	f.now = f.now.Add(-time.Second)
	_, err = f.Confirm(ctx, f.userID, f.code(secret, 0))
	assert.NoError(t, err)
}

func TestMFA_EnabledSecretCannotBeReplaced(t *testing.T) {
	f := newMFA(t)
	ctx := context.Background()
	secret, codes := f.enable()

	_, _, err := f.Enroll(ctx, f.userID, testPassword)
	assert.ErrorIs(t, err, auth.ErrMFAAlreadyEnabled)
	_, err = f.Confirm(ctx, f.userID, f.code(secret, 0))
	assert.ErrorIs(t, err, auth.ErrMFAAlreadyEnabled)

	assert.NoError(t, f.challenge(f.code(secret, 0)))
	assert.NoError(t, f.backup(codes[0]))
}

func TestMFA_StoresNoPlaintext(t *testing.T) {
	f := newMFA(t)
	secret, codes := f.enable()

	var stored string
	f.scan(`SELECT u::text || (SELECT string_agg(b::text, '') FROM user_backup_codes b WHERE user_id = u.id)
		FROM users u WHERE id = $1`, &stored)
	assert.NotContains(t, stored, secret)
	for _, code := range codes {
		assert.NotContains(t, stored, code)
	}
	var pending int
	f.scan(`SELECT count(*) FROM mfa_enrollments WHERE user_id = $1`, &pending)
	assert.Zero(t, pending)
}

func TestMFA_CodeWindow(t *testing.T) {
	f := newMFA(t)
	secret, _ := f.enable()

	for _, offset := range []int{-3, -2, 1, 2} {
		assert.ErrorIs(t, f.challenge(f.code(secret, offset)), auth.ErrMFACodeInvalid, "step %d", offset)
	}
	assert.NoError(t, f.challenge(f.code(secret, -1)), "previous step")
	assert.ErrorIs(t, f.challenge(f.code(secret, -1)), auth.ErrMFACodeInvalid, "previous step again")
	assert.NoError(t, f.challenge(f.code(secret, 0)), "current step")
	assert.ErrorIs(t, f.challenge(f.code(secret, 0)), auth.ErrMFACodeInvalid, "current step again")
	f.now = f.now.Add(step)
	assert.ErrorIs(t, f.challenge(f.code(secret, -1)), auth.ErrMFACodeInvalid, "used code one step later")
}

func TestMFA_EighthBackupCodeWorksOnce(t *testing.T) {
	f := newMFA(t)
	_, codes := f.enable()

	assert.NoError(t, f.backup(codes[7]))
	assert.ErrorIs(t, f.backup(codes[7]), auth.ErrMFACodeInvalid)
	assert.NoError(t, f.backup(codes[6]))
}

func TestMFA_BackupCodeAsTyped(t *testing.T) {
	f := newMFA(t)
	_, codes := f.enable()

	assert.NoError(t, f.backup("  "+strings.ToLower(codes[0])+" \n"))
	assert.ErrorIs(t, f.backup(codes[0]), auth.ErrMFACodeInvalid, "same code")
	assert.NoError(t, f.Disable(context.Background(), f.userID, " "+strings.ToLower(codes[1])))
}

// pausingUsers runs after once, between a read of the user by ID and its use.
type pausingUsers struct {
	auth.UserStore
	after *func()
}

func (p pausingUsers) GetUserByID(ctx context.Context, id uuid.UUID) (*auth.User, error) {
	user, err := p.UserStore.GetUserByID(ctx, id)
	if hook := *p.after; hook != nil {
		*p.after = nil
		hook()
	}
	return user, err
}

func TestMFA_EnabledWhileEnrollingAgain(t *testing.T) {
	ctx := context.Background()
	f := newMFA(t)
	first := f.enroll()
	hook := func() {
		_, err := f.Confirm(ctx, f.userID, f.code(first, 0))
		require.NoError(t, err)
	}
	second, err := auth.NewMFAService(auth.NewPgMFAStore(f.db),
		auth.NewUserService(pausingUsers{auth.NewPgUserStore(f.db), &hook}, notBreached{}),
		base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)

	secret, _, err := second.Enroll(ctx, f.userID, testPassword)
	assert.ErrorIs(t, err, auth.ErrMFAAlreadyEnabled)
	assert.Empty(t, secret)
	var pending int
	f.scan(`SELECT count(*) FROM mfa_enrollments WHERE user_id = $1`, &pending)
	assert.Zero(t, pending)
}

func TestCheckPassword_ChangeWhileItRuns(t *testing.T) {
	ctx := context.Background()
	db := newDB(t)
	users := auth.NewPgUserStore(db)
	for name, change := range map[string]func(id uuid.UUID) error{
		"password": func(id uuid.UUID) error { return users.SetPasswordHash(ctx, id, "new") },
		"lock":     func(id uuid.UUID) error { return users.RecordLoginFailure(ctx, id, 1, time.Minute) },
		"status":   func(id uuid.UUID) error { _, err := users.SetAccessByOperator(ctx, id, "", "suspended"); return err },
	} {
		t.Run(name, func(t *testing.T) {
			id := insertUser(t, db)
			hook := func() { require.NoError(t, change(id)) }
			err := auth.NewUserService(pausingUsers{users, &hook}, notBreached{}).CheckPassword(ctx, id, testPassword)
			assert.ErrorIs(t, err, auth.ErrInvalidCredentials)
		})
	}
}

func TestMFA_FiveWrongCodesLock(t *testing.T) {
	ctx := context.Background()
	// The five wrong codes come from different routes, which share one counter
	for name, rightCode := range map[string]func(f *mfaFixture, secret, backup string) error{
		"totp":        func(f *mfaFixture, secret, _ string) error { return f.challenge(f.code(secret, 0)) },
		"backup code": func(f *mfaFixture, _, backup string) error { return f.backup(backup) },
		"disable":     func(f *mfaFixture, _, backup string) error { return f.Disable(ctx, f.userID, backup) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newMFA(t)
			secret, codes := f.enable()

			require.ErrorIs(t, f.challenge("000000"), auth.ErrMFACodeInvalid)
			require.ErrorIs(t, f.backup("WRONG"), auth.ErrMFACodeInvalid)
			require.ErrorIs(t, f.Challenge(ctx, f.userID, "000000", "WRONG"), auth.ErrMFACodeInvalid)
			require.ErrorIs(t, f.Disable(ctx, f.userID, "000000"), auth.ErrMFACodeInvalid)
			require.ErrorIs(t, f.Disable(ctx, f.userID, "WRONG"), auth.ErrMFACodeInvalid)

			_, err := auth.NewUserService(auth.NewPgUserStore(f.db), notBreached{}).AuthenticateUser(ctx, email(f.userID), testPassword, "")
			require.NoError(t, err)
			assert.ErrorIs(t, rightCode(f, secret, codes[0]), auth.ErrMFALocked)
			assert.ErrorIs(t, f.challenge("000000"), auth.ErrMFALocked)

			f.now = f.now.Add(15*time.Minute - time.Second)
			assert.ErrorIs(t, rightCode(f, secret, codes[0]), auth.ErrMFALocked, "a second before the end")
			f.now = f.now.Add(time.Second)
			assert.NoError(t, rightCode(f, secret, codes[0]), "after 15 minutes")
		})
	}
}

func TestMFA_WrongConfirmationsLock(t *testing.T) {
	f := newMFA(t)
	ctx := context.Background()
	f.enroll()
	for range 5 {
		_, err := f.Confirm(ctx, f.userID, "000000")
		require.ErrorIs(t, err, auth.ErrMFACodeInvalid)
	}
	secret := f.enroll() // starting again does not lift the lock
	_, err := f.Confirm(ctx, f.userID, f.code(secret, 0))
	assert.ErrorIs(t, err, auth.ErrMFALocked)
}

func TestMFA_RightCodeResetsTheCount(t *testing.T) {
	f := newMFA(t)
	_, codes := f.enable()
	for _, right := range codes[:3] {
		for range 4 {
			require.ErrorIs(t, f.challenge("000000"), auth.ErrMFACodeInvalid)
		}
		require.NoError(t, f.backup(right))
	}
}

func TestMFA_ParallelRightCodeSucceedsOnce(t *testing.T) {
	ctx := context.Background()
	f := newMFA(t)
	secret, codes := f.enable()
	code := f.code(secret, 0)

	errs := f.atOnce(20, func(svc *auth.MFAService) error { return svc.Challenge(ctx, f.userID, code, "") })
	assert.Equal(t, 1, count(errs, nil), "totp")

	f.now = f.now.Add(time.Hour) // the repeats above count as wrong codes
	errs = f.atOnce(20, func(svc *auth.MFAService) error { return svc.Challenge(ctx, f.userID, "", codes[0]) })
	assert.Equal(t, 1, count(errs, nil), "backup code")
}

func TestMFA_ParallelWrongCodesAllCount(t *testing.T) {
	ctx := context.Background()
	f := newMFA(t)
	f.enable()

	errs := f.atOnce(20, func(svc *auth.MFAService) error { return svc.Challenge(ctx, f.userID, "000000", "") })
	assert.Equal(t, 5, count(errs, auth.ErrMFACodeInvalid), "codes checked before the lock")
	assert.Equal(t, 15, count(errs, auth.ErrMFALocked))
}

func TestMFA_ParallelConfirmSucceedsOnce(t *testing.T) {
	ctx := context.Background()
	f := newMFA(t)
	secret := f.enroll()
	code := f.code(secret, 0)

	errs := f.atOnce(5, func(svc *auth.MFAService) error {
		_, err := svc.Confirm(ctx, f.userID, code)
		return err
	})
	assert.Equal(t, 1, count(errs, nil))
	assert.Equal(t, 4, count(errs, auth.ErrMFAAlreadyEnabled))
	var codes int
	f.scan(`SELECT count(*) FROM user_backup_codes WHERE user_id = $1`, &codes)
	assert.Equal(t, 8, codes)
}

func TestMFA_SuspendedOrUnknownUser(t *testing.T) {
	f := newMFA(t)
	secret, _ := f.enable()

	setAccess(t, auth.NewPgUserStore(f.db), f.userID, "", "suspended")
	assert.ErrorIs(t, f.challenge(f.code(secret, 0)), auth.ErrUserNotActive)
	assert.ErrorIs(t, f.Challenge(context.Background(), uuid.New(), "000000", ""), auth.ErrUserNotFound)
}

func TestMFA_DisableAndReset(t *testing.T) {
	ctx := context.Background()
	for name, off := range map[string]func(f *mfaFixture, secret string) error{
		"disable": func(f *mfaFixture, secret string) error { return f.Disable(ctx, f.userID, f.code(secret, 0)) },
		"reset": func(f *mfaFixture, _ string) error {
			for range 5 {
				_ = f.challenge("000000")
			}
			return f.Reset(ctx, f.userID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMFA(t)
			secret, _ := f.enable()
			sessions := auth.NewPgSessionStore(f.db, 0)
			user, err := auth.NewPgUserStore(f.db).GetUserByID(ctx, f.userID)
			require.NoError(t, err)
			for _, id := range []string{"current", "other"} {
				_, err := sessions.CreateSession(ctx, newSession(id, f.userID), user)
				require.NoError(t, err)
			}

			require.NoError(t, off(f, secret))

			// Without a session in the context there is none to keep
			var live, codes int
			f.scan(`SELECT count(*) FROM sessions WHERE user_id = $1 AND revoked_at IS NULL`, &live)
			f.scan(`SELECT count(*) FROM user_backup_codes WHERE user_id = $1`, &codes)
			assert.Zero(t, live)
			assert.Zero(t, codes)
			assert.ErrorIs(t, f.challenge(f.code(secret, 1)), auth.ErrMFANotEnabled)
			_, codesAgain := f.enable() // possible at once, in the same step
			assert.NoError(t, f.backup(codesAgain[0]))
		})
	}
}

func newSession(id string, userID uuid.UUID) *auth.Session {
	return &auth.Session{
		ID: id, UserID: userID.String(), RefreshTokenHash: id, ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}
}

// A change that has not committed yet must hold the login up, not be missed.
func TestCreateSession_WaitsForAChangeInProgress(t *testing.T) {
	ctx := context.Background()
	db := newDB(t)
	for name, change := range map[string]string{
		"enrolment":  `UPDATE users SET mfa_enabled = true WHERE id = $1`,
		"suspension": `UPDATE users SET status = 'suspended' WHERE id = $1`,
		"password":   `UPDATE users SET password_hash = 'new' WHERE id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			id := insertUser(t, db)
			user, err := auth.NewPgUserStore(db).GetUserByID(ctx, id)
			require.NoError(t, err)
			tx, err := db.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(ctx) }()
			_, err = tx.Exec(ctx, change, id)
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() {
				_, err := auth.NewPgSessionStore(db, 0).CreateSession(ctx, newSession(name, id), user)
				done <- err
			}()
			require.Eventually(t, func() bool {
				var waiting bool
				err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting)
				return err == nil && waiting
			}, 20*time.Second, 10*time.Millisecond, "the login did not wait")
			require.NoError(t, tx.Commit(ctx))

			assert.ErrorIs(t, <-done, auth.ErrInvalidCredentials)
			var sessions int
			require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE user_id = $1`, id).Scan(&sessions))
			assert.Zero(t, sessions)
		})
	}
}
