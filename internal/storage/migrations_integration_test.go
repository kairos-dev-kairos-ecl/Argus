//go:build integration

package storage_test

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/internal/storage"
	"github.com/argusxdr/argus/internal/testdb"
)

// latestVersion is the highest version among the up migrations on disk.
func latestVersion(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("migrations")
	require.NoError(t, err)

	latest := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".up.sql") {
			continue
		}
		n, err := strconv.Atoi(strings.SplitN(e.Name(), "_", 2)[0])
		require.NoError(t, err, e.Name())
		latest = max(latest, n)
	}
	return latest
}

// migratedDB returns a fresh database brought up by the server's own startup path.
func migratedDB(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := testdb.Postgres(t)
	pg, err := storage.NewPostgres(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(pg.Close)
	return pg.Pool, dsn
}

func requireVersion(t *testing.T, pool *pgxpool.Pool, want int) {
	t.Helper()
	var version int
	var dirty bool
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty))
	require.Equal(t, want, version)
	require.False(t, dirty, "migration state is dirty")
}

func TestMigrations_EmptyDatabase(t *testing.T) {
	pool, _ := migratedDB(t)
	requireVersion(t, pool, latestVersion(t))
}

func TestMigrations_Idempotent(t *testing.T) {
	pool, dsn := migratedDB(t)
	ctx := context.Background()

	_, err := pool.Exec(ctx, `INSERT INTO instance_settings (key, value) VALUES ('probe', 'kept')`)
	require.NoError(t, err)

	require.NoError(t, storage.MigrateDB(ctx, pool, dsn, nil))

	requireVersion(t, pool, latestVersion(t))
	var value string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT value FROM instance_settings WHERE key = 'probe'`).Scan(&value))
	require.Equal(t, "kept", value)
}

func TestMigrations_SchemaMatchesCode(t *testing.T) {
	pool, _ := migratedDB(t)
	ctx := context.Background()

	columns := []struct{ table, column, dataType string }{
		{"user_backup_codes", "user_id", "uuid"},
		{"user_backup_codes", "code_hash", "text"},
		{"user_backup_codes", "used_at", "timestamp with time zone"},
		// the MFA handler writes it
		{"user_backup_codes", "created_at", "timestamp with time zone"},
		{"mfa_enrollments", "user_id", "uuid"},
		{"mfa_enrollments", "secret_encrypted", "text"},
		{"mfa_enrollments", "expires_at", "timestamp with time zone"},
		{"users", "mfa_last_step", "bigint"},
		{"users", "mfa_failed_count", "integer"},
		{"users", "mfa_locked_until", "timestamp with time zone"},
		{"api_keys", "app_id", "text"},
		{"apps", "app_id", "text"},
		{"instance_settings", "key", "text"},
		{"instance_settings", "value", "text"},
	}
	for _, c := range columns {
		var dataType string
		err := pool.QueryRow(ctx,
			`SELECT data_type FROM information_schema.columns
			 WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2`,
			c.table, c.column).Scan(&dataType)
		if assert.NoError(t, err, "%s.%s is missing", c.table, c.column) {
			assert.Equal(t, c.dataType, dataType, "%s.%s", c.table, c.column)
		}
	}

	constraints := []struct{ table, definition string }{
		{"mfa_enrollments", "PRIMARY KEY (user_id)"},
		{"instance_settings", "PRIMARY KEY (key)"},
		{"user_backup_codes", "PRIMARY KEY (user_id, code_hash)"},
		{"api_keys", "FOREIGN KEY (app_id) REFERENCES apps(app_id) ON DELETE CASCADE"},
	}
	for _, c := range constraints {
		var exists bool
		err := pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_constraint
			 WHERE conrelid = to_regclass($1) AND pg_get_constraintdef(oid) = $2)`,
			c.table, c.definition).Scan(&exists)
		require.NoError(t, err)
		assert.True(t, exists, "%s: missing %s", c.table, c.definition)
	}
}

// Migration 022 may delete API keys and sessions, and nothing else.
func TestMigration022_DeletesOnlyKeysAndSessions(t *testing.T) {
	ctx := context.Background()
	dsn := testdb.Postgres(t)

	source, err := iofs.New(os.DirFS("migrations"), ".")
	require.NoError(t, err)
	m, err := migrate.NewWithSourceInstance("iofs", source, dsn)
	require.NoError(t, err)
	defer func() { _, _ = m.Close() }()
	require.NoError(t, m.Migrate(21))

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()

	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, email, display_name, mfa_enabled, mfa_secret_encrypted)
		VALUES ('00000000-0000-0000-0000-000000000001', 'a@example.test', 'A', TRUE, 'sealed');
		INSERT INTO apps (app_id, name) VALUES ('my-app', 'My app');
		INSERT INTO api_keys (app_id, key_hash, name) VALUES ('my-app', 'h1', 'k'), ('no-such-app', 'h2', 'orphan');
		INSERT INTO sessions (id, user_id, refresh_token_hash, expires_at)
		VALUES ('s1', '00000000-0000-0000-0000-000000000001', 'r1', NOW() + INTERVAL '1 day');
		INSERT INTO token_revocations (token_hash, expires_at) VALUES ('t1', NOW() + INTERVAL '1 day');
		INSERT INTO audit_log (user_id, action, resource)
		VALUES ('00000000-0000-0000-0000-000000000001', 'login', 'user');`)
	require.NoError(t, err)

	count := func(table string) (n int) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n))
		return n
	}
	requireKept := func() {
		t.Helper()
		for _, table := range []string{"users", "apps", "token_revocations", "audit_log"} {
			require.Equal(t, 1, count(table), table)
		}
		var secret string
		require.NoError(t, pool.QueryRow(ctx, `SELECT mfa_secret_encrypted FROM users`).Scan(&secret))
		require.Equal(t, "sealed", secret)
	}

	require.NoError(t, m.Migrate(22))
	require.Zero(t, count("api_keys"))
	require.Zero(t, count("sessions"))
	requireKept()

	// Down removes what 022 added, and 022 applies again afterwards
	require.NoError(t, m.Migrate(21))
	requireKept()
	var left int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND (
			table_name IN ('user_backup_codes', 'mfa_enrollments', 'instance_settings')
			OR column_name IN ('mfa_last_step', 'mfa_failed_count', 'mfa_locked_until'))`).Scan(&left))
	require.Zero(t, left)
	_, err = pool.Exec(ctx, `INSERT INTO api_keys (app_id, key_hash, name) VALUES ('no-such-app', 'h3', 'k')`)
	require.NoError(t, err, "down must drop the foreign key")

	require.NoError(t, m.Migrate(22))
	requireKept()
}

// Every up migration has a down migration that works, in order.
func TestMigrations_DownAndUpAgain(t *testing.T) {
	pool, dsn := migratedDB(t)

	source, err := iofs.New(os.DirFS("migrations"), ".")
	require.NoError(t, err)
	m, err := migrate.NewWithSourceInstance("iofs", source, dsn)
	require.NoError(t, err)
	defer func() { _, _ = m.Close() }()

	require.NoError(t, m.Down())
	require.NoError(t, m.Up())
	requireVersion(t, pool, latestVersion(t))
}

// Two accounts whose addresses differ only by letter case: which one is right is
// for the operator to say.
func TestMigration024_RefusesDuplicates(t *testing.T) {
	ctx := context.Background()
	dsn := testdb.Postgres(t)
	source, err := iofs.New(os.DirFS("migrations"), ".")
	require.NoError(t, err)
	m, err := migrate.NewWithSourceInstance("iofs", source, dsn)
	require.NoError(t, err)
	defer func() { _, _ = m.Close() }()
	require.NoError(t, m.Migrate(23))
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()
	_, err = pool.Exec(ctx, `INSERT INTO users (email, display_name)
		VALUES ('Alice@example.test', 'A'), ('alice@example.test', 'B'), ('Bob@example.test', 'C')`)
	require.NoError(t, err)

	_, err = storage.NewPostgres(ctx, dsn)
	require.ErrorContains(t, err, "differ only by letter case")
	assert.NotContains(t, err.Error(), "example.test", "addresses do not belong in the log")
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n))
	assert.Equal(t, 3, n)

	// What the message says to do
	_, err = pool.Exec(ctx, `UPDATE users SET email = 'alice2@example.test' WHERE display_name = 'B';
		UPDATE schema_migrations SET version = 23, dirty = false`)
	require.NoError(t, err)
	pg, err := storage.NewPostgres(ctx, dsn)
	require.NoError(t, err)
	pg.Close()
	_, err = pool.Exec(ctx, `INSERT INTO users (email, display_name) VALUES ('BOB@example.test', 'D')`)
	require.ErrorContains(t, err, "users_email_lower_key")
}
