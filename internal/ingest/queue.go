package ingest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/metrics"
	"github.com/argusxdr/argus/internal/storage"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ErrQueueFull is returned by Enqueue when the channel is at capacity.
var ErrQueueFull = errors.New("ingest queue full")

// maxAhead is how far the clock of a sender may be ahead of ours.
const maxAhead = 24 * time.Hour

// ErrTimestamp is returned by Enqueue for a signal that is too old or too far in the
// future. The table would soon delete an old one. It has a partition for each month and
// ClickHouse refuses an insert into too many, for all signals in it.
var ErrTimestamp = fmt.Errorf("timestamp must be at most %d days before and %d hours after the time of the server",
	storage.SignalRetentionDays, int(maxAhead.Hours()))

// ErrTooLarge is returned by Enqueue for a signal that would take too much memory, here
// or in ClickHouse.
var ErrTooLarge = fmt.Errorf("signal must be at most %d MB, with 16 bytes more counted for each element of a list or map",
	storage.MaxSignalSize>>20)

// isInvalid tells whether Enqueue will never take the signal for which it returned err.
func isInvalid(err error) bool { return err == ErrTimestamp || err == ErrTooLarge }

// Dequeuer is the interface that consumers of ingest signals must implement.
// This breaks the circular dependency between ingest and storage packages.
type Dequeuer interface {
	Dequeue(ctx context.Context) (*v1.ArgusSignal, error)
}

// Queue is a bounded, thread-safe signal buffer backed by a Go buffered channel.
// It is the single point of backpressure between receivers and the storage writer.
type Queue struct {
	ch       chan *v1.ArgusSignal
	capacity int
	accepted atomic.Int64 // total signals successfully enqueued (lifetime)
	dropped  atomic.Int64 // total signals dropped due to full queue (lifetime)
	lastTime atomic.Int64 // see now
	metrics  *metrics.Ingest
	mu       sync.RWMutex // protects depth gauge updates
}

// NewQueue creates a Queue with the given capacity.
// Recommended default: 100,000 (holds ~100K in-flight signals before backpressure kicks in).
func NewQueue(capacity int, m *metrics.Ingest) *Queue {
	return &Queue{
		ch:       make(chan *v1.ArgusSignal, capacity),
		capacity: capacity,
		metrics:  m,
	}
}

// Enqueue attempts a non-blocking send to the channel.
// Returns ErrQueueFull if the channel is full.
// NEVER blocks — callers must handle ErrQueueFull themselves (return 429/RESOURCE_EXHAUSTED).
// NaN and infinite numbers are dropped from the signal first; see dropNonFinite.
// A signal without a time gets the current one: the table would soon delete it otherwise.
// Returns ErrTimestamp or ErrTooLarge, and counts the signal as dropped, if its time or
// size is not acceptable.
// On success: increments accepted counter and argus_ingest_queue_depth gauge.
// On full: increments dropped counter and argus_signals_dropped_total counter.
func (q *Queue) Enqueue(sig *v1.ArgusSignal) error {
	if sig == nil {
		return errors.New("signal cannot be nil")
	}
	if storage.SignalSize(sig) > storage.MaxSignalSize {
		q.countDropped("too_large")
		return ErrTooLarge
	}
	if sig.Timestamp == nil {
		sig.Timestamp = timestamppb.New(q.now())
	} else if !timely(sig.Timestamp) {
		q.countDropped("timestamp")
		return ErrTimestamp
	}
	droppedNumbers := dropNonFinite(sig.ProtoReflect())

	select {
	case q.ch <- sig:
		// Successfully enqueued
		q.accepted.Add(1)
		if q.metrics != nil && q.metrics.NumbersDropped != nil {
			q.metrics.NumbersDropped.Add(float64(droppedNumbers))
		}
		if q.metrics != nil && q.metrics.QueueDepth != nil {
			q.mu.RLock()
			depth := len(q.ch)
			q.mu.RUnlock()
			q.metrics.QueueDepth.Set(float64(depth))
		}
		return nil
	default:
		// Queue full
		q.dropped.Add(1)
		q.countDropped("queue_full")
		return ErrQueueFull
	}
}

func (q *Queue) countDropped(reason string) {
	if q.metrics != nil && q.metrics.SignalsDropped != nil {
		q.metrics.SignalsDropped.WithLabelValues(reason).Inc()
	}
}

func timely(timestamp *timestamppb.Timestamp) bool {
	now, at := time.Now(), timestamp.AsTime()
	return timestamp.IsValid() && !at.Before(now.AddDate(0, 0, -storage.SignalRetentionDays)) && !at.After(now.Add(maxAhead))
}

// now returns the current time, or a little later if it has returned that already. The
// table keeps one signal for each app, layer and time, and clocks can be so coarse
// that many signals come at once.
// If the last time is far ahead, the clock was set back, and now follows it.
func (q *Queue) now() time.Time {
	for {
		last := q.lastTime.Load()
		next := time.Now().UnixNano()
		if last >= next && last < next+int64(time.Second) {
			next = last + 1
		}
		if q.lastTime.CompareAndSwap(last, next) {
			return time.Unix(0, next)
		}
	}
}

// Dequeue blocks until a signal is available or ctx is cancelled.
// Returns (signal, nil) on success, (nil, ctx.Err()) on cancellation.
// Used by drain workers.
func (q *Queue) Dequeue(ctx context.Context) (*v1.ArgusSignal, error) {
	select {
	case sig := <-q.ch:
		if q.metrics != nil && q.metrics.QueueDepth != nil {
			q.mu.RLock()
			depth := len(q.ch)
			q.mu.RUnlock()
			q.metrics.QueueDepth.Set(float64(depth))
		}
		return sig, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Depth returns the current number of signals in the queue (non-blocking snapshot).
func (q *Queue) Depth() int {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return len(q.ch)
}

// Stats returns accepted and dropped counts since server start.
func (q *Queue) Stats() (accepted, dropped int64) {
	return q.accepted.Load(), q.dropped.Load()
}

// Close gracefully closes the queue channel.
// Drain workers should have already stopped before closing.
func (q *Queue) Close() error {
	close(q.ch)
	return nil
}
