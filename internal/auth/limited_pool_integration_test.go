//go:build integration

package auth_test

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/internal/auth"
)

// Locked tables stand for a database that does not answer. No operation may wait
// for it without end, whatever the caller's context says.
func TestStores_GiveUpAfterFiveSeconds(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(newDB(t).Config().ConnString())
	require.NoError(t, err)
	cfg.MaxConns = 30 // so that none of the calls below waits for a connection
	db, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(db.Close)
	id := insertUser(t, db)
	users, sessions := auth.NewPgUserStore(db), auth.NewPgSessionStore(db, 0)
	keys, audit, invites := auth.NewPgAPIKeyStore(db), auth.NewPgAuditStore(db), auth.NewPgInviteStore(auth.Limited(db))
	userSvc := auth.NewUserService(users, notBreached{})
	mfa, err := auth.NewMFAService(auth.NewPgMFAStore(db), userSvc, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)
	user, err := users.GetUserByID(context.Background(), id)
	require.NoError(t, err)

	conn, err := db.Acquire(context.Background())
	require.NoError(t, err)
	locked := conn.Hijack()
	t.Cleanup(func() { _ = locked.Close(context.Background()) })
	_, err = locked.Exec(context.Background(), `BEGIN;
		LOCK TABLE users, sessions, session_used_tokens, api_keys, audit_log, invites IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)

	userID := id.String()
	for name, call := range map[string]func(ctx context.Context) error{
		"login": func(ctx context.Context) error {
			_, err := userSvc.AuthenticateUser(ctx, email(id), testPassword, "")
			return err
		},
		"wrong password": func(ctx context.Context) error {
			return users.RecordLoginFailure(context.WithoutCancel(ctx), id, 5, time.Minute)
		},
		"suspend": func(ctx context.Context) error {
			_, err := userSvc.SetAccess(ctx, id, id, "", "suspended")
			return err
		},
		"create user": func(ctx context.Context) error {
			return users.CreateUser(ctx, &auth.User{ID: uuid.New(), Email: "x", CreatedBy: &id})
		},
		"reset password":  func(ctx context.Context) error { return users.SetPasswordHash(ctx, id, "new") },
		"change password": func(ctx context.Context) error { return users.ChangePassword(ctx, id, "old", "new", "") },
		"list users":      func(ctx context.Context) error { _, err := users.ListUsers(ctx, nil); return err },
		"MFA enroll":      func(ctx context.Context) error { _, _, err := mfa.Enroll(ctx, id, testPassword); return err },
		"MFA confirm":     func(ctx context.Context) error { _, err := mfa.Confirm(ctx, id, "123456"); return err },
		"MFA code":        func(ctx context.Context) error { return mfa.Challenge(ctx, id, "123456", "") },
		"MFA disable":     func(ctx context.Context) error { return mfa.Disable(ctx, id, "123456") },
		"new session": func(ctx context.Context) error {
			_, err := sessions.CreateSession(ctx, &auth.Session{ID: "s", UserID: userID, ExpiresAt: time.Now().Unix() + 60}, user)
			return err
		},
		"refresh":       func(ctx context.Context) error { _, _, _, err := sessions.RefreshSession(ctx, "token"); return err },
		"list sessions": func(ctx context.Context) error { _, err := sessions.GetSessionByUserID(ctx, userID); return err },
		"revoke":        func(ctx context.Context) error { return sessions.RevokeUserSession(ctx, userID, "s") },
		"revoke all":    func(ctx context.Context) error { _, err := sessions.RevokeUserSessions(ctx, userID, ""); return err },
		"logout":        func(ctx context.Context) error { _, err := sessions.RevokeSessionByToken(ctx, "token"); return err },
		"API key":       func(ctx context.Context) error { _, err := auth.ValidateAPIKey(ctx, keys, "key"); return err },
		"new API key":   func(ctx context.Context) error { return keys.Create(ctx, &auth.APIKey{ID: uuid.New(), UserID: id}) },
		"revoke key":    func(ctx context.Context) error { return keys.Revoke(ctx, id, uuid.New()) },
		"audit":         func(ctx context.Context) error { return audit.LogEntry(ctx, &auth.AuditLogEntry{ID: uuid.New()}) },
		"invite": func(ctx context.Context) error {
			_, err := auth.NewInviteService(invites, userSvc).GetByToken(ctx, "token")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			done := make(chan error, 1)
			began := time.Now()
			go func() { done <- call(context.Background()) }()
			select {
			case err := <-done:
				assert.ErrorIs(t, err, context.DeadlineExceeded)
				assert.ErrorIs(t, err, auth.ErrAuthUnavailable)
				assert.InDelta(t, 5, time.Since(began).Seconds(), 2)
			case <-time.After(10 * time.Second):
				t.Error("still waits")
			}
		})
	}
}

// Handlers tell a database that is gone from a request that is wrong by the error.
func TestStores_TellUnavailableFromWrong(t *testing.T) {
	db := newDB(t)
	id := insertUser(t, db)
	userSvc := auth.NewUserService(auth.NewPgUserStore(db), notBreached{})
	invites := auth.NewInviteService(auth.NewPgInviteStore(auth.Limited(db)), userSvc)
	ctx := context.Background()
	users := auth.NewPgUserStore(db)
	taken := &auth.User{ID: uuid.New(), Email: email(id), Role: "viewer", Status: "active", PasswordHash: "x"}

	err := users.CreateUser(ctx, taken)
	assert.ErrorIs(t, err, auth.ErrEmailTaken)
	taken.Email = strings.ToUpper(taken.Email)
	assert.ErrorIs(t, users.CreateUser(ctx, taken), auth.ErrEmailTaken)
	_, err = invites.GetByToken(ctx, "unknown")
	require.Error(t, err)
	assert.NotErrorIs(t, err, auth.ErrAuthUnavailable)

	db.Close()
	assert.ErrorIs(t, users.CreateUser(ctx, taken), auth.ErrAuthUnavailable)
	_, err = invites.GetByToken(ctx, "unknown")
	assert.ErrorIs(t, err, auth.ErrAuthUnavailable)
}

// Whoever loses a permission must not finish a change afterwards that needs it, and
// must not be told that they have lost it while the change goes on.
func TestInTxAs_SetAccessWaits(t *testing.T) {
	db := newDB(t)
	admin, actor := insertUser(t, db), insertUser(t, db)
	_, err := db.Exec(context.Background(), `UPDATE users SET role = 'admin' WHERE id = ANY($1)`, []uuid.UUID{admin, actor})
	require.NoError(t, err)
	userSvc, pool := auth.NewUserService(auth.NewPgUserStore(db), notBreached{}), auth.Limited(db)
	nothing := func(context.Context, pgx.Tx) error { return nil }

	inside, leave := make(chan struct{}), make(chan struct{})
	change, demote := make(chan error, 1), make(chan error, 1)
	go func() {
		change <- pool.InTxAs(context.Background(), actor, auth.PermRulesCreate, func(context.Context, pgx.Tx) error {
			close(inside)
			<-leave
			return nil
		})
	}()
	<-inside
	// Others who only change something do not wait
	require.NoError(t, pool.InTxAs(context.Background(), admin, auth.PermRulesCreate, nothing))
	go func() {
		_, err := userSvc.SetAccess(context.Background(), admin, actor, auth.RoleViewer, "")
		demote <- err
	}()
	select {
	case err := <-demote:
		close(leave) // or closing the database waits for the change
		t.Fatalf("SetAccess did not wait: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	close(leave)
	require.NoError(t, <-change)
	require.NoError(t, <-demote)

	assert.ErrorIs(t, pool.InTxAs(context.Background(), actor, auth.PermRulesCreate, nothing), auth.ErrNotPermitted)
	assert.NoError(t, pool.InTxAs(context.Background(), actor, auth.PermRulesRead, nothing))
	assert.ErrorIs(t, pool.InTxAs(context.Background(), uuid.New(), auth.PermRulesRead, nothing), auth.ErrNotPermitted)
}
