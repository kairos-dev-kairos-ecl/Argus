package resilience

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

const (
	// redisTimeout limits how long a request waits for Redis to count it.
	redisTimeout = 500 * time.Millisecond
	// redisRetry is for how long Redis is not asked after it has failed. Then one
	// request tries it.
	redisRetry = 5 * time.Second
)

// FallbackLimiter is a Limiter that counts in Redis, so that several servers share
// a limit, and in this process if Redis does not answer in time.
//
// It counts in the process all the time. So nobody gets a new allowance when Redis
// fails, or when it comes back without the requests it has missed. And what the
// process refuses by itself is not sent to Redis.
type FallbackLimiter struct {
	shared Limiter
	local  *MemoryLimiter
	log    *zap.Logger
	client *redis.Client

	timeout time.Duration
	retry   int64        // nanoseconds
	skip    atomic.Int64 // until when not to ask Redis, in Unix nanoseconds; 0 if it works
}

// NewFallbackLimiter returns a FallbackLimiter with its own connections to Redis.
// Redis need not be there yet. The password can be empty.
func NewFallbackLimiter(redisAddr, password string, log *zap.Logger) *FallbackLimiter {
	client := redis.NewClient(&redis.Options{
		Addr:                  redisAddr,
		Password:              password,
		DialTimeout:           redisTimeout,
		PoolTimeout:           redisTimeout,
		ContextTimeoutEnabled: true, // or a server that hangs is waited for much longer
		MaxRetries:            -1,
	})
	return &FallbackLimiter{
		shared:  NewRedisRateLimiter(client),
		local:   NewMemoryLimiter(),
		log:     log,
		client:  client,
		timeout: redisTimeout,
		retry:   int64(redisRetry),
	}
}

// Close closes the connections to Redis.
func (l *FallbackLimiter) Close() error { return l.client.Close() }

// Allow implements Limiter. There is never an error.
func (l *FallbackLimiter) Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, int, error) {
	allowed, retryAfter, exact := l.local.allow(key, limit, window)
	if (!allowed && exact) || !l.askShared() {
		return allowed, retryAfter, nil
	}
	// A client that hangs up must not look like a Redis that is down
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.timeout)
	defer cancel()
	sharedAllowed, sharedRetryAfter, err := l.shared.Allow(ctx, key, limit, window)
	if err != nil {
		if l.skip.Swap(time.Now().UnixNano()+l.retry) == 0 {
			l.log.Warn("Redis does not answer, so rate limits are counted in this process until it does", zap.Error(err))
		}
		return allowed, retryAfter, nil
	}
	if l.skip.Load() != 0 && l.skip.Swap(0) != 0 {
		l.log.Info("Redis counts rate limits again")
	}
	return sharedAllowed, sharedRetryAfter, nil
}

// askShared reports whether to ask Redis. While it is down, that is one request
// every now and then.
func (l *FallbackLimiter) askShared() bool {
	until, now := l.skip.Load(), time.Now().UnixNano()
	return until == 0 || (now >= until && l.claim(until, now))
}

// claim makes the caller the one that tries Redis after the failure that until
// belongs to. It reports false if another has been faster.
func (l *FallbackLimiter) claim(until, now int64) bool {
	return l.skip.CompareAndSwap(until, now+l.retry)
}
