//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/storage"
	"github.com/argusxdr/argus/internal/testdb"
)

const newPassword = "another horse battery"

// usersEnv runs argus users against a database of its own.
type usersEnv struct {
	t       *testing.T
	program string
	dsn     string
	db      *pgxpool.Pool // nil until migrate
	users   *auth.PgUserStore
	svc     *auth.UserService
	mfa     *auth.MFAService
}

type result struct {
	stdout, stderr string
	code           int
}

func newUsersEnv(t *testing.T, program string) *usersEnv {
	return &usersEnv{t: t, program: program, dsn: testdb.Postgres(t)}
}

func (e *usersEnv) migrate() *usersEnv {
	e.t.Helper()
	pg, err := storage.NewPostgres(context.Background(), e.dsn)
	require.NoError(e.t, err)
	e.t.Cleanup(pg.Close)
	e.db = pg.Pool
	e.users = auth.NewPgUserStore(e.db)
	e.svc = auth.NewUserService(e.users, notBreached{})
	e.mfa, err = auth.NewMFAService(auth.NewPgMFAStore(e.db), e.svc, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(e.t, err)
	return e
}

// run runs argus users with args. No output may hold a hash or what was typed.
func (e *usersEnv) run(stdin string, args ...string) result {
	e.t.Helper()
	return e.runWith(nil, stdin, args...)
}

func (e *usersEnv) runWith(env []string, stdin string, args ...string) result {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), startLimit)
	defer cancel()
	home := e.t.TempDir()
	cmd := exec.CommandContext(ctx, e.program, append([]string{"users"}, args...)...)
	cmd.Dir = home
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &stdout, &stderr
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "ARGUS_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "HOME="+home, "USERPROFILE="+home,
		"ARGUS_DATABASE_POSTGRES_DSN="+e.dsn,
		"ARGUS_AUTH_BREACH_CHECK_URL=http://127.0.0.1:1/")
	cmd.Env = append(cmd.Env, env...)
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		require.NoError(e.t, err)
	}
	r := result{stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()}
	assert.NotContains(e.t, r.stdout+r.stderr, "$2a$", "a hash")
	if typed := strings.TrimSpace(stdin); typed != "" {
		assert.NotContains(e.t, r.stdout+r.stderr, typed, "the password")
	}
	left, err := os.ReadDir(home)
	require.NoError(e.t, err)
	assert.Empty(e.t, left, "it created files, such as keys")
	return r
}

func (e *usersEnv) requireOK(r result) {
	e.t.Helper()
	require.Zero(e.t, r.code, "%s%s", r.stdout, r.stderr)
}

func (e *usersEnv) assertFails(r result, message string) {
	e.t.Helper()
	assert.Equal(e.t, 1, r.code, "%s", r.stdout)
	assert.Contains(e.t, r.stderr, message)
	assert.Empty(e.t, r.stdout)
	assert.NotContains(e.t, r.stderr, "Usage:")
}

// addUser creates a user with testPassword and a session.
func (e *usersEnv) addUser(email string) *auth.User {
	e.t.Helper()
	user, err := e.svc.CreateUser(context.Background(), email, "Some Body", testPassword, auth.RoleAdmin, nil)
	require.NoError(e.t, err)
	e.addSession(user)
	return user
}

func (e *usersEnv) addSession(user *auth.User) {
	e.t.Helper()
	store := auth.NewPgSessionStore(e.db, 0)
	checker := auth.NewSessionChecker(store, e.users, auth.SessionCacheTTL)
	_, _, _, err := auth.NewSessionManager(store, checker, 0).CreateSession(context.Background(), user, "", "")
	require.NoError(e.t, err)
	require.Positive(e.t, e.liveSessions(user.ID))
}

func (e *usersEnv) count(sql string, args ...any) (n int) {
	e.t.Helper()
	require.NoError(e.t, e.db.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func (e *usersEnv) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.db.Exec(context.Background(), sql, args...)
	require.NoError(e.t, err)
}

func (e *usersEnv) liveSessions(id uuid.UUID) int {
	e.t.Helper()
	return e.count(`SELECT count(*) FROM sessions WHERE user_id = $1 AND revoked_at IS NULL`, id)
}

func (e *usersEnv) login(email, password string) (*auth.User, error) {
	return e.svc.AuthenticateUser(context.Background(), email, password, "")
}

// requireAudited checks that the audit log has one entry, made by the command
// line for this user.
func (e *usersEnv) requireAudited(action string, id uuid.UUID) {
	e.t.Helper()
	entries, err := auth.NewPgAuditStore(e.db).GetEntries(context.Background(), nil, 10, 0)
	require.NoError(e.t, err)
	require.Len(e.t, entries, 1)
	assert.Equal(e.t, action, entries[0].Action)
	assert.Nil(e.t, entries[0].UserID, "nobody is signed in")
	assert.Equal(e.t, "cli", entries[0].Detail["actor"])
	assert.Equal(e.t, id.String(), entries[0].Detail["user_id"])
	detail, err := json.Marshal(entries[0].Detail)
	require.NoError(e.t, err)
	assert.NotContains(e.t, string(detail), newPassword)
}

func TestUsersCommands(t *testing.T) {
	program := buildProgram(t)
	ctx := context.Background()

	t.Run("list", func(t *testing.T) {
		t.Parallel()
		e := newUsersEnv(t, program).migrate()
		e.requireOK(e.run("", "list"))

		user := e.addUser("someone@example.com")
		e.exec(`UPDATE users SET display_name = $1, status = 'suspended', mfa_secret_encrypted = 'c2VjcmV0'`,
			"Zoë \x1b[2J\nadmin\u202e")
		r := e.run("", "list")
		e.requireOK(r)
		assert.Contains(t, r.stdout, user.ID.String())
		assert.Contains(t, r.stdout, "someone@example.com")
		assert.Contains(t, r.stdout, `Zoë \x1b[2J\nadmin\u202e`)
		assert.NotContains(t, r.stdout, "\x1b")
		assert.Contains(t, r.stdout, "suspended")
		assert.NotContains(t, r.stdout, "c2VjcmV0")
		assert.NotContains(t, r.stdout, "analyst@example.com", "a made-up user")
		assert.Len(t, strings.Split(strings.TrimSpace(r.stdout), "\n"), 2, "a heading and one user")
	})

	t.Run("create", func(t *testing.T) {
		t.Parallel()
		e := newUsersEnv(t, program).migrate()
		e.addUser("admin@example.com")
		r := e.run(newPassword+"\r\n", "create", "New@Example.com", "New User", "--role", "viewer", "--password-stdin")
		e.requireOK(r)
		assert.Contains(t, r.stdout, "new@example.com")
		assert.Contains(t, r.stderr, "not checked against known breaches", "as in the server")

		user, err := e.login("new@example.com", newPassword)
		require.NoError(t, err)
		assert.Equal(t, "new@example.com", user.Email)
		assert.Equal(t, "New User", user.DisplayName)
		assert.Equal(t, auth.RoleViewer, user.Role)
		assert.Nil(t, user.CreatedBy)
		e.requireAudited(auth.ActionUserCreate, user.ID)
	})

	// Setup in the browser is over as soon as there is a user
	t.Run("the first user must be an admin", func(t *testing.T) {
		t.Parallel()
		e := newUsersEnv(t, program).migrate()
		for _, args := range [][]string{{}, {"--role", "viewer"}, {"--password-stdin"}} {
			args = append([]string{"create", "first@example.com", "First"}, args...)
			e.assertFails(e.run(newPassword, args...), "the first user must be an admin; use --role admin, or finish setup in the browser")
		}
		assert.Zero(t, e.count(`SELECT count(*) FROM users`))
		e.requireOK(e.run(newPassword, "create", "first@example.com", "First", "--role", "admin", "--password-stdin"))
		e.requireOK(e.run(newPassword, "create", "second@example.com", "Second", "--password-stdin"))
	})

	t.Run("audit log cannot be written", func(t *testing.T) {
		t.Parallel()
		e := newUsersEnv(t, program).migrate()
		user := e.addUser("user@example.com")
		e.exec(`ALTER TABLE audit_log RENAME TO gone`)
		for _, args := range [][]string{{"create", "new@example.com", "New", "--password-stdin"},
			{"reset-password", "user@example.com", "--password-stdin"}, {"reset-mfa", "user@example.com"}} {
			r := e.run(newPassword, args...)
			assert.Equal(t, 1, r.code, args[0])
			assert.Contains(t, r.stderr, "the change was made, but is missing in the audit log")
			assert.Contains(t, r.stdout, "@example.com", "what was done")
		}
		for _, email := range []string{"new@example.com", "user@example.com"} {
			_, err := e.login(email, newPassword)
			assert.NoError(t, err)
		}
		assert.Zero(t, e.liveSessions(user.ID))
	})

	t.Run("interrupted before the audit entry", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Go cannot send an interrupt to a process on Windows")
		}
		t.Parallel()
		e := newUsersEnv(t, program).migrate()
		user := e.addUser("user@example.com")
		tx, err := e.db.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, `LOCK TABLE audit_log`)
		require.NoError(t, err)

		cmd := exec.Command(program, "users", "reset-mfa", "user@example.com")
		var stderr bytes.Buffer
		cmd.Dir, cmd.Stderr = t.TempDir(), &stderr
		cmd.Env = append(os.Environ(), "ARGUS_DATABASE_POSTGRES_DSN="+e.dsn)
		startCommand(t, cmd)
		require.Eventually(t, func() bool { return e.liveSessions(user.ID) == 0 }, time.Minute, 10*time.Millisecond)
		require.NoError(t, cmd.Process.Signal(os.Interrupt))
		time.Sleep(300 * time.Millisecond)
		require.NoError(t, tx.Rollback(ctx))
		assert.NoError(t, cmd.Wait())
		assert.Contains(t, stderr.String(), "finishing, please wait")
		e.requireAudited(auth.ActionMFAReset, user.ID)
	})

	// As with "| true". Printing then ends a process that is not prepared, but for
	// Windows
	t.Run("nobody reads the output", func(t *testing.T) {
		t.Parallel()
		e := newUsersEnv(t, program).migrate()
		user := e.addUser("user@example.com")
		r, w, err := os.Pipe()
		require.NoError(t, err)
		require.NoError(t, r.Close())
		cmd := exec.Command(program, "users", "reset-mfa", "user@example.com")
		cmd.Dir, cmd.Stdout, cmd.Stderr = t.TempDir(), w, w
		cmd.Env = append(os.Environ(), "ARGUS_DATABASE_POSTGRES_DSN="+e.dsn)
		assert.NoError(t, cmd.Run())
		require.NoError(t, w.Close())
		e.requireAudited(auth.ActionMFAReset, user.ID)
	})

	t.Run("prints nothing before the audit entry", func(t *testing.T) {
		t.Parallel()
		for action, args := range map[string][]string{
			auth.ActionUserCreate:    {"create", "new@example.com", "New", "--role", "admin", "--password-stdin"},
			auth.ActionPasswordReset: {"reset-password", "user@example.com", "--password-stdin"},
			auth.ActionMFAReset:      {"reset-mfa", "user@example.com"},
		} {
			t.Run(action, func(t *testing.T) {
				t.Parallel()
				e := newUsersEnv(t, program).migrate()
				e.addUser("user@example.com")
				tx, err := e.db.Begin(ctx)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback(ctx) }()
				_, err = tx.Exec(ctx, `LOCK TABLE audit_log`)
				require.NoError(t, err)

				var stdout logBuffer
				cmd := exec.Command(program, append([]string{"users"}, args...)...)
				cmd.Dir, cmd.Stdin, cmd.Stdout = t.TempDir(), strings.NewReader(newPassword), &stdout
				cmd.Env = append(os.Environ(), "ARGUS_DATABASE_POSTGRES_DSN="+e.dsn, "ARGUS_AUTH_BREACH_CHECK_URL=http://127.0.0.1:1/")
				startCommand(t, cmd)
				require.Eventually(t, func() bool {
					return e.count(`SELECT count(*) FROM pg_locks WHERE relation = 'audit_log'::regclass AND NOT granted`) == 1
				}, time.Minute, 10*time.Millisecond)
				time.Sleep(100 * time.Millisecond)
				assert.Empty(t, stdout.String())
				require.NoError(t, tx.Rollback(ctx))
				assert.NoError(t, cmd.Wait())
				assert.Contains(t, stdout.String(), "@example.com")
				assert.Equal(t, 1, e.count(`SELECT count(*) FROM audit_log WHERE action = $1`, action))
			})
		}
	})

	t.Run("create refuses", func(t *testing.T) {
		t.Parallel()
		e := newUsersEnv(t, program).migrate()
		e.addUser("taken@example.com")
		sum := sha1.Sum([]byte(newPassword))
		hash := strings.ToUpper(hex.EncodeToString(sum[:]))
		breaches := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, "%s:3\r\n", hash[5:])
		}))
		t.Cleanup(breaches.Close)

		create := []string{"create", "new@example.com", "New", "--password-stdin"}
		e.assertFails(e.run(newPassword, "create", "TAKEN@example.com", "New", "--password-stdin"), "already exists")
		e.assertFails(e.run("14 characters!\n", create...), "at least 15")
		e.assertFails(e.run("", create...), "empty")
		e.assertFails(e.run("\r\n", create...), "empty")
		e.assertFails(e.run(newPassword+"\nand more", create...), "one line")
		e.assertFails(e.run(newPassword, append(create, "--role", "root")...), "invalid role")
		e.assertFails(e.run(newPassword, "create", "New User", "new@example.com", "--password-stdin"), "email address")
		e.assertFails(e.run(newPassword, "create", "new@example.com", "New"), "--password-stdin")
		e.assertFails(e.runWith([]string{"ARGUS_AUTH_BREACH_CHECK_URL=" + breaches.URL}, newPassword, create...), "breach")
		e.assertFails(e.runWith([]string{"ARGUS_AUTH_BREACH_CHECK_URL=http://breaches.example/"}, newPassword, create...),
			"auth.breach_check.url")
		e.requireOK(e.runWith([]string{"ARGUS_AUTH_BREACH_CHECK_URL=http://breaches.example/"}, "", "list"))
		assert.Equal(t, 1, e.count(`SELECT count(*) FROM users`))
		assert.Zero(t, e.count(`SELECT count(*) FROM audit_log`))
	})

	t.Run("reset-password", func(t *testing.T) {
		t.Parallel()
		e := newUsersEnv(t, program).migrate()
		user, other := e.addUser("user@example.com"), e.addUser("other@example.com")
		e.exec(`UPDATE users SET failed_login_count = 5, locked_until = now() + interval '1 hour'`)

		e.assertFails(e.run(newPassword, "reset-password", "nobody@example.com", "--password-stdin"), "no user")
		e.assertFails(e.run("14 characters!", "reset-password", "user@example.com", "--password-stdin"), "at least 15")
		e.assertFails(e.run(newPassword, "reset-password", "user@example.com"), "--password-stdin")
		assert.Equal(t, 1, e.liveSessions(user.ID), "a refused password ended the session")
		assert.Zero(t, e.count(`SELECT count(*) FROM audit_log`))

		r := e.run(newPassword+"\n", "reset-password", "USER@example.com", "--password-stdin")
		e.requireOK(r)
		assert.Contains(t, r.stdout, "30 seconds")
		assert.Zero(t, e.liveSessions(user.ID))
		_, err := e.login("user@example.com", newPassword)
		assert.NoError(t, err, "still locked, or the password was not set")
		_, err = e.login("user@example.com", testPassword)
		assert.ErrorIs(t, err, auth.ErrInvalidCredentials)
		e.requireAudited(auth.ActionPasswordReset, user.ID)

		assert.Equal(t, 1, e.liveSessions(other.ID), "somebody else's session")
		assert.Equal(t, 1, e.count(`SELECT count(*) FROM users WHERE id = $1 AND locked_until > now()`, other.ID))
	})

	t.Run("reset-mfa", func(t *testing.T) {
		t.Parallel()
		e := newUsersEnv(t, program).migrate()
		user := e.addUser("user@example.com")
		secret, _, err := e.mfa.Enroll(ctx, user.ID, testPassword)
		require.NoError(t, err)
		code, err := totp.GenerateCode(secret, time.Now())
		require.NoError(t, err)
		backup, err := e.mfa.Confirm(ctx, user.ID, code)
		require.NoError(t, err)
		user, err = e.login("user@example.com", testPassword)
		require.NoError(t, err)
		require.True(t, user.MFAEnabled)
		e.addSession(user)
		e.exec(`UPDATE users SET mfa_failed_count = 5, mfa_locked_until = now() + interval '1 hour'`)

		e.assertFails(e.run("", "reset-mfa", "nobody@example.com"), "no user")
		assert.Equal(t, 1, e.liveSessions(user.ID))

		r := e.run("", "reset-mfa", "User@example.com")
		e.requireOK(r)
		assert.Zero(t, e.liveSessions(user.ID))
		assert.Contains(t, r.stdout, "30 seconds")
		assert.Zero(t, e.count(`SELECT count(*) FROM user_backup_codes`))
		e.requireAudited(auth.ActionMFAReset, user.ID)
		assert.NotContains(t, r.stdout+r.stderr, secret)

		// The user can sign in and enrol again
		user, err = e.login("user@example.com", testPassword)
		require.NoError(t, err)
		assert.False(t, user.MFAEnabled)
		assert.ErrorIs(t, e.mfa.Challenge(ctx, user.ID, "", backup[0]), auth.ErrMFANotEnabled)
		secret, _, err = e.mfa.Enroll(ctx, user.ID, testPassword)
		require.NoError(t, err)
		code, err = totp.GenerateCode(secret, time.Now())
		require.NoError(t, err)
		_, err = e.mfa.Confirm(ctx, user.ID, code)
		assert.NoError(t, err)
	})

	t.Run("database that is not ready", func(t *testing.T) {
		t.Parallel()
		commands := [][]string{{"list"}, {"create", "new@example.com", "New", "--password-stdin"},
			{"reset-password", "new@example.com", "--password-stdin"}, {"reset-mfa", "new@example.com"}}
		e := newUsersEnv(t, program)
		for _, args := range commands {
			e.assertFails(e.run(newPassword, args...), "start the server")
		}
		pool, err := pgxpool.New(ctx, e.dsn)
		require.NoError(t, err)
		defer pool.Close()
		var tables int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public'`).Scan(&tables))
		assert.Zero(t, tables, "it ran migrations")

		e.migrate()
		e.exec(`UPDATE schema_migrations SET dirty = true`)
		e.assertFails(e.run("", "list"), "migration")
		e.exec(`UPDATE schema_migrations SET dirty = false, version = 21`)
		e.assertFails(e.run("", "list"), "start the server")
		assert.Equal(t, 21, e.count(`SELECT version FROM schema_migrations`))

		for dsn, message := range map[string]string{
			"": "ARGUS_DATABASE_POSTGRES_DSN",
			"postgres://argus:hunter2@127.0.0.1:1/argus":    "cannot reach",
			"postgres://argus:hunter/2@127.0.0.1:1/argus":   "postgres:// URL",
			"host=127.0.0.1 port=1 password=hunter2 user=a": "postgres:// URL",
		} {
			for _, args := range commands {
				r := e.runWith([]string{"ARGUS_DATABASE_POSTGRES_DSN=" + dsn}, newPassword, args...)
				e.assertFails(r, message)
				assert.NotContains(t, r.stderr, "hunter")
			}
		}
	})

	t.Run("with a running server", func(t *testing.T) {
		t.Parallel()
		e := newUsersEnv(t, program)
		s := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": e.dsn})
		s.waitUntilListening(t)
		e.migrate()
		user := signIn(t, s, e.dsn)
		create := `{"email":"x@example.com","password":"` + newPassword + `","role":"admin"}`

		require.Equal(t, http.StatusOK, user.refresh())
		e.requireOK(e.run(newPassword, "reset-password", testEmail, "--password-stdin"))
		assert.Equal(t, http.StatusUnauthorized, user.refresh(), "the session goes on")
		assert.Equal(t, http.StatusUnauthorized, user.login(nil), "the old password works")

		user.token = ""
		assert.Equal(t, http.StatusUnauthorized, user.call("POST", "/api/v1/users", create, nil), "no caller")
		assert.Equal(t, 1, e.count(`SELECT count(*) FROM users`))
	})
}
