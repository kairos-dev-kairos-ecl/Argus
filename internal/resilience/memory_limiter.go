package resilience

import (
	"context"
	"hash/maphash"
	"math"
	"sync"
	"time"
)

const (
	// maxLimiterEntries is how many keys a MemoryLimiter counts exactly.
	maxLimiterEntries = 100_000
	// sweepEvery is how often it may look for expired entries.
	sweepEvery = time.Second
)

// Limiter counts requests by key.
type Limiter interface {
	// Allow reports whether another request with this key is within the limit for
	// any period as long as window, and if not, after how many seconds to try
	// again. With an error, the answer means nothing.
	Allow(ctx context.Context, key string, limit int, window time.Duration) (allowed bool, retryAfter int, err error)
}

// MemoryLimiter is a Limiter for one process.
//
// Its memory is bounded, although an attacker can have any number of addresses.
// When it is full of entries that have not expired, it neither drops one, which
// could be the attacker's own, nor refuses new keys, which would lock out honest
// users. It counts the new ones in a table of fixed size instead, where several
// keys can share a counter. There a count can be too high but never too low, and
// hardly ever is too high before some 400,000 more keys come within a window.
type MemoryLimiter struct {
	mu      sync.Mutex
	now     func() time.Time
	start   time.Time // times below are since then
	swept   time.Duration
	entries map[string]*limiterEntry
	shared  map[time.Duration]*sharedCounters // by window
}

type limiterEntry struct {
	allowed []time.Duration // when, oldest first; no more than the limit
	expires time.Duration
}

// NewMemoryLimiter returns an empty MemoryLimiter.
func NewMemoryLimiter() *MemoryLimiter {
	return &MemoryLimiter{
		now:     time.Now,
		start:   time.Now(),
		entries: make(map[string]*limiterEntry),
		shared:  make(map[time.Duration]*sharedCounters),
	}
}

// Allow implements Limiter. There is never an error.
func (l *MemoryLimiter) Allow(_ context.Context, key string, limit int, window time.Duration) (bool, int, error) {
	allowed, retryAfter, _ := l.allow(key, limit, window)
	return allowed, retryAfter, nil
}

// allow also tells whether the answer is exact. If not, it can be a refusal
// because of other keys.
func (l *MemoryLimiter) allow(key string, limit int, window time.Duration) (allowed bool, retryAfter int, exact bool) {
	if limit <= 0 {
		return false, seconds(window), true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now().Sub(l.start)

	e := l.entries[key]
	if e == nil {
		if now-l.swept >= sweepEvery {
			l.sweep(now)
		}
		// A key that began in the table stays there until its count has expired,
		// or it would get a second one
		c := l.shared[window]
		if full := len(l.entries) >= maxLimiterEntries; full || (c != nil && c.count(key, now) > 0) {
			if c == nil {
				c = newSharedCounters(window, now)
				l.shared[window] = c
			}
			if c.count(key, now) >= limit {
				return false, seconds(c.began + window - now), false
			}
			c.add(key)
			return true, 0, false
		}
		e = &limiterEntry{}
		l.entries[key] = e
	}

	expired := 0
	for expired < len(e.allowed) && e.allowed[expired] <= now-window {
		expired++
	}
	e.allowed = append(e.allowed[:0], e.allowed[expired:]...)
	if n := len(e.allowed); n >= limit {
		return false, seconds(e.allowed[n-limit] + window - now), true
	}
	e.allowed = append(e.allowed, now)
	e.expires = now + window
	return true, 0, true
}

func (l *MemoryLimiter) sweep(now time.Duration) {
	l.swept = now
	for key, e := range l.entries {
		if e.expires <= now {
			delete(l.entries, key)
		}
	}
}

// seconds rounds up, to 1 at least.
func seconds(d time.Duration) int {
	return max(1, int(math.Ceil(d.Seconds())))
}

const (
	counterRows  = 4
	counterWidth = 1 << 20
)

// sharedCounters is a count-min sketch: a key has one counter in each row, and its
// count is the lowest of them. Nobody outside can tell which keys share one, as
// the seeds are random. The counters of the current and the previous window are
// added up, so a count can stay for up to two windows.
type sharedCounters struct {
	window            time.Duration
	began             time.Duration // the current window
	seeds             [counterRows]maphash.Seed
	current, previous []uint16
}

func newSharedCounters(window, now time.Duration) *sharedCounters {
	c := &sharedCounters{window: window, began: now,
		current: make([]uint16, counterRows*counterWidth), previous: make([]uint16, counterRows*counterWidth)}
	for i := range c.seeds {
		c.seeds[i] = maphash.MakeSeed()
	}
	return c
}

func (c *sharedCounters) index(row int, key string) int {
	return row*counterWidth + int(maphash.String(c.seeds[row], key)%counterWidth)
}

func (c *sharedCounters) count(key string, now time.Duration) int {
	if now-c.began >= 2*c.window {
		clear(c.current)
		clear(c.previous)
		c.began = now
	} else if now-c.began >= c.window {
		c.current, c.previous = c.previous, c.current
		clear(c.current)
		c.began += c.window
	}
	lowest := math.MaxInt
	for row := range counterRows {
		i := c.index(row, key)
		lowest = min(lowest, int(c.current[i])+int(c.previous[i]))
	}
	return lowest
}

func (c *sharedCounters) add(key string) {
	for row := range counterRows {
		if i := c.index(row, key); c.current[i] < math.MaxUint16 {
			c.current[i]++
		}
	}
}
