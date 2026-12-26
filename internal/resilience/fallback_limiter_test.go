package resilience

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// clocked returns a MemoryLimiter and a function that moves its clock.
func clocked() (*MemoryLimiter, func(time.Duration)) {
	l := NewMemoryLimiter()
	now := l.start
	l.now = func() time.Time { return now }
	return l, func(d time.Duration) { now = now.Add(d) }
}

func ask(t *testing.T, l Limiter, key string) bool {
	t.Helper()
	ok, retry, err := l.Allow(context.Background(), key, 5, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, ok, retry == 0)
	return ok
}

func TestMemoryLimiter_Window(t *testing.T) {
	l, wait := clocked()
	for i := range 5 {
		assert.True(t, ask(t, l, "a"), i)
		wait(10 * time.Second)
	}
	ok, retry, _ := l.Allow(context.Background(), "a", 5, time.Minute)
	assert.False(t, ok)
	assert.Equal(t, 10, retry)
	assert.True(t, ask(t, l, "b"))

	// The first leaves the window, so there is room for one
	wait(10 * time.Second)
	assert.True(t, ask(t, l, "a"))
	assert.False(t, ask(t, l, "a"))

	wait(time.Minute)
	assert.True(t, ask(t, l, "c"))
	assert.Len(t, l.entries, 1, "expired entries stay")
}

// flood uses every place of l and then many more keys. ask is as many as may use
// one key.
func flood(l *MemoryLimiter, prefix string, keys, each int) {
	for i := range keys {
		for range each {
			l.allow(fmt.Sprint(prefix, i), 5, time.Minute)
		}
	}
}

func TestMemoryLimiter_Flood(t *testing.T) {
	l, wait := clocked()
	for range 5 {
		require.True(t, ask(t, l, "attacker"))
	}
	flood(l, "flood", maxLimiterEntries-1, 1)
	require.Len(t, l.entries, maxLimiterEntries)
	require.Empty(t, l.shared)
	for range 5 {
		require.True(t, ask(t, l, "attacker who comes later"))
	}
	flood(l, "more", 200_000, 5)

	assert.Len(t, l.entries, maxLimiterEntries)
	assert.False(t, ask(t, l, "attacker"), "the flood removed the count")
	assert.False(t, ask(t, l, "attacker who comes later"), "no limit when full")
	refused := 0
	for i := range 1000 {
		if !ask(t, l, fmt.Sprint("honest", i)) {
			refused++
		}
	}
	t.Logf("%d of 1000 honest users refused", refused)
	assert.Less(t, refused, 20)

	// There is room again, but the count in the table still applies
	wait(59 * time.Second)
	for range 5 {
		ask(t, l, "shortly before")
	}
	wait(2 * time.Second)
	assert.True(t, ask(t, l, "new"))
	assert.Less(t, len(l.entries), 10)
	assert.False(t, ask(t, l, "shortly before"), "a second allowance")

	wait(2 * time.Minute)
	for _, key := range []string{"attacker", "attacker who comes later", "shortly before"} {
		assert.True(t, ask(t, l, key), key)
	}
}

func TestMemoryLimiter_Concurrent(t *testing.T) {
	l := NewMemoryLimiter()
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if ok, _, _ := l.Allow(context.Background(), "a", 5, time.Minute); ok {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	assert.EqualValues(t, 5, allowed.Load())
}

func TestFallbackLimiter_ThereAndBack(t *testing.T) {
	mr := miniredis.RunT(t)
	core, logs := observer.New(zap.InfoLevel)
	l := NewFallbackLimiter(mr.Addr(), "", zap.New(core))
	t.Cleanup(func() { _ = l.Close() })
	l.retry = int64(200 * time.Millisecond)
	other := NewFallbackLimiter(mr.Addr(), "", zap.NewNop())
	t.Cleanup(func() { _ = other.Close() })

	for range 3 {
		require.True(t, ask(t, l, "a"))
	}
	require.True(t, ask(t, other, "a"))
	require.True(t, ask(t, other, "a"))
	assert.False(t, ask(t, l, "a"), "servers must share the count")

	for range 3 {
		require.True(t, ask(t, l, "b"))
	}
	mr.Close()
	assert.True(t, ask(t, l, "b"))
	assert.True(t, ask(t, l, "b"))
	assert.False(t, ask(t, l, "b"), "a new allowance when Redis fails")
	assert.Equal(t, 1, logs.Len())

	mr.FlushAll()
	require.NoError(t, mr.Restart())
	assert.Eventually(t, func() bool { ask(t, l, "x"); return mr.Exists("x") }, 5*time.Second, 50*time.Millisecond)
	assert.False(t, ask(t, l, "b"), "a new allowance when Redis is back")
	assert.Equal(t, 2, logs.Len())
}

// A server that accepts connections and never answers.
func TestFallbackLimiter_FrozenRedis(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			if _, err := ln.Accept(); err != nil {
				return
			}
		}
	}()
	l := NewFallbackLimiter(ln.Addr().String(), "", zap.NewNop())
	t.Cleanup(func() { _ = l.Close() })

	began := time.Now()
	var wg sync.WaitGroup
	var allowed atomic.Int32
	for range 500 { // more than there are connections
		wg.Go(func() {
			if ask(t, l, "a") {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	assert.Less(t, time.Since(began), 2*time.Second)
	assert.EqualValues(t, 5, allowed.Load())

	began = time.Now()
	for i := range 100 {
		require.True(t, ask(t, l, fmt.Sprint(i)))
	}
	assert.Less(t, time.Since(began), 200*time.Millisecond, "each request waits for Redis")
}

type limiterFunc func(ctx context.Context) (bool, int, error)

func (f limiterFunc) Allow(ctx context.Context, _ string, _ int, _ time.Duration) (bool, int, error) {
	return f(ctx)
}

func TestFallbackLimiter_ClientHangsUp(t *testing.T) {
	l := &FallbackLimiter{local: NewMemoryLimiter(), log: zap.NewNop(), timeout: time.Second, retry: int64(time.Hour)}
	l.shared = limiterFunc(func(ctx context.Context) (bool, int, error) { return true, 0, ctx.Err() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _ = l.Allow(ctx, "a", 5, time.Minute)
	assert.Zero(t, l.skip.Load(), "a client turned Redis off")
}

func TestFallbackLimiter_OneRequestTriesRedis(t *testing.T) {
	l := &FallbackLimiter{local: NewMemoryLimiter(), log: zap.NewNop(), timeout: time.Second, retry: int64(time.Hour)}
	const callers = 50
	var asked, finished atomic.Int32
	// Whoever asks waits for the answer until all others have theirs
	l.shared = limiterFunc(func(context.Context) (bool, int, error) {
		asked.Add(1)
		for began := time.Now(); finished.Load() < callers-1 && time.Since(began) < time.Second; {
			time.Sleep(time.Millisecond)
		}
		return true, 0, errors.New("down")
	})
	l.skip.Store(1) // it failed long ago
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() { ask(t, l, fmt.Sprint(i)); finished.Add(1) })
	}
	wg.Wait()
	assert.EqualValues(t, 1, asked.Load())
}

// Two requests can read the time of the same failure before either goes on.
func TestFallbackLimiter_OneClaimPerFailure(t *testing.T) {
	l := &FallbackLimiter{retry: int64(time.Hour)}
	l.skip.Store(1)
	assert.True(t, l.claim(1, 2))
	assert.False(t, l.claim(1, 2))
}

// Redis knows better than the shared counters who is over the limit.
func TestFallbackLimiter_RedisDecidesWhenMemoryIsNotExact(t *testing.T) {
	local, _ := clocked()
	flood(local, "flood", maxLimiterEntries, 1)
	for range 5 {
		require.True(t, ask(t, local, "a"))
	}
	require.False(t, ask(t, local, "a"))
	l := &FallbackLimiter{local: local, log: zap.NewNop(), timeout: time.Second,
		shared: limiterFunc(func(context.Context) (bool, int, error) { return true, 0, nil })}
	assert.True(t, ask(t, l, "a"))
}

func TestFallbackLimiter_Password(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.RequireAuth("secret")
	l := NewFallbackLimiter(mr.Addr(), "secret", zap.NewNop())
	defer l.Close()
	allowed, _, err := l.Allow(context.Background(), "k", 1, time.Minute)
	require.NoError(t, err)
	require.True(t, allowed)
	require.NotEmpty(t, mr.Keys(), "Redis has not counted it")
}

// Two servers count at the same moment, each its nth request.
func TestRedisRateLimiter_ServersDoNotOverwriteEachOther(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	one, two := NewRedisRateLimiter(client), NewRedisRateLimiter(client)

	const each = 300
	for range each {
		for _, l := range []*RedisRateLimiter{one, two} {
			_, _, err := l.Allow(context.Background(), "a", 5, time.Minute)
			require.NoError(t, err)
		}
	}
	members, err := mr.ZMembers("a")
	require.NoError(t, err)
	assert.Len(t, members, 2*each, "requests that were not counted")
}
