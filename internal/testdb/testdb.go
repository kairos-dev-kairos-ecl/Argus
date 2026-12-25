//go:build integration

// Package testdb gives integration tests their own databases on the servers
// named by the ARGUS_TEST_* variables. A missing variable fails the test.
//
// Every file here carries the integration build tag, so the package is not part
// of any production build.
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

const (
	// redisLock holds the random token of the test using a logical database.
	// It is renewed while that test runs and expires if the run is killed.
	redisLock = "argus-testdb:lock"
	// redisOwned marks a logical database whose contents came from tests and
	// may therefore be flushed. It outlives the lock of a killed run.
	redisOwned    = "argus-testdb:owned"
	redisOwnedTTL = time.Hour
)

// adminTimeout is for one step, such as DROP DATABASE, on a server that many tests
// use at once.
const adminTimeout = 2 * time.Minute

// redisLockTTL is a variable so that tests can shorten it.
var redisLockTTL = time.Minute

// Each script runs atomically. KEYS are redisLock and redisOwned, ARGV[1] is
// the holder's token.
var (
	// A free database is claimed if it is empty or tests filled it
	claimScript = redis.NewScript(`
		if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
		if redis.call('EXISTS', KEYS[2]) == 0 and redis.call('DBSIZE') > 0 then return 0 end
		redis.call('FLUSHDB')
		redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
		redis.call('SET', KEYS[2], '1', 'PX', ARGV[3])
		return 1`)
	renewScript = redis.NewScript(`
		if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
		redis.call('PEXPIRE', KEYS[1], ARGV[2])
		redis.call('PEXPIRE', KEYS[2], ARGV[3])
		return 1`)
	releaseScript = redis.NewScript(`
		if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
		redis.call('FLUSHDB')
		return 1`)
)

// Env returns the value of an ARGUS_TEST_* variable and fails the test if it
// is not set.
func Env(t testing.TB, name string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		t.Fatalf("%s must be set for integration tests", name)
	}
	return value
}

// Postgres creates an empty database on the server named by
// ARGUS_TEST_POSTGRES_DSN and returns its DSN. The database is dropped when the
// test ends. No migrations are run.
func Postgres(t testing.TB) string {
	t.Helper()
	admin := Env(t, "ARGUS_TEST_POSTGRES_DSN")
	name := "argus_test_" + randomHex(t)
	dsn, err := rewriteDSN(admin, name)
	require.NoError(t, err)

	adminExec(t, admin, "CREATE DATABASE "+name)
	// FORCE disconnects anything a failed test left connected
	t.Cleanup(func() { adminExec(t, admin, "DROP DATABASE "+name+" WITH (FORCE)") })

	// Tests drop tables, so make sure of where the DSN really leads
	requireDatabase(t, dsn, name)
	return dsn
}

// rewriteDSN returns base pointing at the database called name. It refuses any
// form in which something other than the URL path could choose the database.
// Errors do not quote the DSN, which holds a password.
func rewriteDSN(base, name string) (string, error) {
	dsn, err := url.Parse(base)
	if err != nil || (dsn.Scheme != "postgres" && dsn.Scheme != "postgresql") ||
		dsn.Opaque != "" || dsn.Fragment != "" {
		return "", errors.New("ARGUS_TEST_POSTGRES_DSN must be a plain postgres:// URL")
	}
	query, err := url.ParseQuery(dsn.RawQuery)
	if err != nil {
		return "", errors.New("ARGUS_TEST_POSTGRES_DSN has a query that cannot be rewritten")
	}
	// A service file can name a database of its own
	if query.Has("service") || os.Getenv("PGSERVICE") != "" {
		return "", errors.New("ARGUS_TEST_POSTGRES_DSN and PGSERVICE must not name a service")
	}
	// Either of these would override the path
	query.Del("dbname")
	query.Del("database")

	dsn.Path, dsn.RawPath = "/"+name, ""
	dsn.RawQuery = query.Encode()
	return dsn.String(), nil
}

func requireDatabase(t testing.TB, dsn, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), adminTimeout)
	defer cancel()

	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err, "connect to the new test database")
	defer func() { _ = conn.Close(ctx) }()

	var current string
	require.NoError(t, conn.QueryRow(ctx, "SELECT current_database()").Scan(&current))
	if current != name {
		t.Fatalf("test DSN leads to database %q, not the new %q", current, name)
	}
}

func randomHex(t testing.TB) string {
	t.Helper()
	b := make([]byte, 8)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}

func adminExec(t testing.TB, dsn, statement string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), adminTimeout)
	defer cancel()

	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err, "connect to the test Postgres server")
	defer func() { _ = conn.Close(ctx) }()

	_, err = conn.Exec(ctx, statement)
	require.NoError(t, err, statement)
}

// ClickHouse creates an empty database on the server named by
// ARGUS_TEST_CLICKHOUSE_DSN and returns its DSN. The database is dropped when
// the test ends. The argus_query user cannot read it: its grant is for the
// signals table in default.
func ClickHouse(t testing.TB) string {
	t.Helper()
	admin := Env(t, "ARGUS_TEST_CLICKHOUSE_DSN")
	name := "argus_test_" + randomHex(t)
	dsn, err := url.Parse(admin)
	// A database parameter would override the path
	if err != nil || dsn.Scheme != "clickhouse" || dsn.Query().Has("database") {
		t.Fatal("ARGUS_TEST_CLICKHOUSE_DSN must be a clickhouse:// URL without a database parameter")
	}
	dsn.Path = "/" + name

	clickHouseExec(t, admin, "CREATE DATABASE "+name)
	t.Cleanup(func() { clickHouseExec(t, admin, "DROP DATABASE "+name+" SYNC") })
	return dsn.String()
}

// QueryUser creates a ClickHouse user with the limits of argus_query, who can read
// the signals table of the database that dsn names and nothing else. It returns
// the user's DSN. Limits per user then count this test alone. The user is dropped
// when the test ends.
func QueryUser(t testing.TB, dsn string) string {
	t.Helper()
	admin := Env(t, "ARGUS_TEST_CLICKHOUSE_DSN")
	user, password := "argus_test_"+randomHex(t), randomHex(t)
	own, err := url.Parse(dsn)
	require.NoError(t, err)
	database := strings.TrimPrefix(own.Path, "/")
	if database == "" {
		database = "default"
	}

	clickHouseExec(t, admin, "CREATE USER "+user+" IDENTIFIED BY '"+password+"' SETTINGS PROFILE 'argus_query'")
	t.Cleanup(func() { clickHouseExec(t, admin, "DROP USER "+user) })
	clickHouseExec(t, admin, "GRANT SELECT ON "+database+".signals TO "+user)
	own.User = url.UserPassword(user, password)
	return own.String()
}

func clickHouseExec(t testing.TB, dsn, statement string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), adminTimeout)
	defer cancel()

	opts, err := clickhouse.ParseDSN(dsn)
	require.NoError(t, err)
	conn, err := clickhouse.Open(opts)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.Exec(ctx, statement), statement)
}

// Redis claims a logical database, other than 0, on the server named by
// ARGUS_TEST_REDIS_ADDR and returns a client for it. No two tests hold the same
// database at once, across packages too. It is flushed and released when the
// test ends. A database holding anything tests did not put there is left alone.
// The test must not flush the database itself: that would give up the claim.
func Redis(t testing.TB) *redis.Client {
	t.Helper()
	addr := Env(t, "ARGUS_TEST_REDIS_ADDR")
	token := randomHex(t)
	ctx := context.Background()
	deadline := time.Now().Add(time.Minute)

	for {
		for db := 1; db < 16; db++ {
			client := redis.NewClient(&redis.Options{Addr: addr, DB: db})
			claimed, err := claimRedis(ctx, client, token)
			require.NoError(t, err, "connect to the test Redis server")
			if claimed {
				hold(t, client, token)
				return client
			}
			require.NoError(t, client.Close())
		}
		if time.Now().After(deadline) {
			t.Fatal("no free logical database on the test Redis server")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// claimRedis reports whether client's database is now held under token.
func claimRedis(ctx context.Context, client *redis.Client, token string) (bool, error) {
	return runScript(ctx, client, claimScript, token,
		redisLockTTL.Milliseconds(), redisOwnedTTL.Milliseconds())
}

func runScript(ctx context.Context, client *redis.Client, script *redis.Script, args ...any) (bool, error) {
	n, err := script.Run(ctx, client, []string{redisLock, redisOwned}, args...).Int()
	return n == 1, err
}

// hold renews the claim until the test ends, then flushes and releases the
// database, but only if the claim is still this test's.
func hold(t testing.TB, client *redis.Client, token string) {
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	lockTTL := redisLockTTL

	go func() {
		defer close(done)
		ticker := time.NewTicker(lockTTL / 3)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// A failed renewal is retried at the next tick
				_, _ = runScript(ctx, client, renewScript, token,
					lockTTL.Milliseconds(), redisOwnedTTL.Milliseconds())
			}
		}
	}()

	t.Cleanup(func() {
		stop()
		<-done
		released, err := runScript(context.Background(), client, releaseScript, token)
		require.NoError(t, err)
		if !released {
			t.Logf("lost the claim on test Redis database %d; left as it is", client.Options().DB)
		}
		require.NoError(t, client.Close())
	})
}
