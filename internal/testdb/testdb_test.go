//go:build integration

package testdb

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A dbname or database parameter overrides the path of a postgres URL. Only
// current_database() is read here, so a wrong answer harms nothing.
func TestPostgres_QueryCannotRedirectTheDatabase(t *testing.T) {
	base := Env(t, "ARGUS_TEST_POSTGRES_DSN")
	separator := "?"
	if strings.Contains(base, "?") {
		separator = "&"
	}

	for _, param := range []string{"dbname", "database"} {
		t.Run(param, func(t *testing.T) {
			t.Setenv("ARGUS_TEST_POSTGRES_DSN", base+separator+param+"=postgres")
			ctx := context.Background()

			conn, err := pgx.Connect(ctx, Postgres(t))
			require.NoError(t, err)
			defer func() { _ = conn.Close(ctx) }()

			var name string
			require.NoError(t, conn.QueryRow(ctx, `SELECT current_database()`).Scan(&name))
			assert.True(t, strings.HasPrefix(name, "argus_test_"), "connected to %q", name)
		})
	}
}

func TestRewriteDSN(t *testing.T) {
	t.Setenv("PGSERVICE", "")

	got, err := rewriteDSN("postgres://u:p@h:1/old?sslmode=disable&dbname=prod&database=prod&db%6Eame=prod", "new")
	require.NoError(t, err)
	assert.Equal(t, "postgres://u:p@h:1/new?sslmode=disable", got)

	for _, refused := range []string{
		"host=h dbname=prod",
		"postgres:prod",
		"mysql://h/prod",
		"postgres://h/old?service=prod",
		"postgres://h/old?sslmode=disable;dbname=prod",
		"postgres://h/old#fragment",
	} {
		_, err := rewriteDSN(refused, "new")
		assert.Error(t, err, refused)
	}

	t.Setenv("PGSERVICE", "prod")
	_, err = rewriteDSN("postgres://h/old", "new")
	assert.Error(t, err, "PGSERVICE")
}

// sameDB returns another client for the logical database that client uses.
func sameDB(t *testing.T, client *redis.Client) *redis.Client {
	other := redis.NewClient(&redis.Options{Addr: client.Options().Addr, DB: client.Options().DB})
	t.Cleanup(func() { _ = other.Close() })
	return other
}

func TestRedis_OwnedMarkerExpires(t *testing.T) {
	ttl, err := Redis(t).TTL(context.Background(), redisOwned).Result()
	require.NoError(t, err)
	assert.Positive(t, ttl)
}

func TestRedis_ReleaseSparesAnotherHolder(t *testing.T) {
	ctx := context.Background()
	var other *redis.Client

	t.Run("lose the lock", func(sub *testing.T) {
		client := Redis(sub)
		other = sameDB(t, client)
		require.NoError(sub, client.Set(ctx, "canary", "1", 0).Err())
		require.NoError(sub, client.Set(ctx, redisLock, "somebody-else", time.Minute).Err())
	})
	defer func() { require.NoError(t, other.FlushDB(ctx).Err()) }()

	kept, err := other.Exists(ctx, "canary").Result()
	require.NoError(t, err)
	assert.Equal(t, int64(1), kept, "released a database that somebody else holds")
}

func TestRedis_ClaimIsRenewed(t *testing.T) {
	old := redisLockTTL
	redisLockTTL = 300 * time.Millisecond
	defer func() { redisLockTTL = old }()

	client := Redis(t)
	time.Sleep(time.Second)

	held, err := client.Exists(context.Background(), redisLock).Result()
	require.NoError(t, err)
	assert.Equal(t, int64(1), held, "the claim expired while the test was running")
}

func TestRedis_LeavesForeignDataAlone(t *testing.T) {
	ctx := context.Background()
	held := Redis(t)
	// Data with neither marker nor lock: somebody else's
	require.NoError(t, held.Set(ctx, "foreign", "1", 0).Err())
	require.NoError(t, held.Del(ctx, redisLock, redisOwned).Err())
	defer func() { require.NoError(t, held.FlushDB(ctx).Err()) }()

	claimed, err := claimRedis(ctx, sameDB(t, held), "intruder")
	require.NoError(t, err)
	assert.False(t, claimed)
	kept, err := held.Exists(ctx, "foreign").Result()
	require.NoError(t, err)
	assert.Equal(t, int64(1), kept)
}

// A database left over from a killed run must go to one claimant only.
func TestRedis_LeftoverGoesToOneClaimant(t *testing.T) {
	ctx := context.Background()
	// A private server: between rounds the database is up for grabs, and on the
	// shared one another package could claim it
	held := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr(), DB: 1})
	defer func() { _ = held.Close() }()

	for round := range 50 {
		require.NoError(t, held.Del(ctx, redisLock).Err())
		require.NoError(t, held.Set(ctx, redisOwned, "1", 0).Err())

		var won atomic.Int32
		var wg sync.WaitGroup
		for range 32 {
			client := sameDB(t, held)
			wg.Add(1)
			go func() {
				defer wg.Done()
				claimed, err := claimRedis(ctx, client, "racer")
				assert.NoError(t, err)
				if claimed {
					won.Add(1)
				}
			}()
		}
		wg.Wait()
		require.LessOrEqual(t, won.Load(), int32(1), "round %d", round)
	}
}
