package storage

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// lateContext is a context whose deadline has passed, but whose timer has not run yet.
type lateContext struct{ context.Context }

func (lateContext) Deadline() (time.Time, bool) { return time.Now().Add(-time.Millisecond), true }

// The driver gives the connection the deadline of the context, and the timer of the
// connection can be first.
func TestClassifyQueryError_ConnectionTimerFirst(t *testing.T) {
	timeout := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}

	err := classifyQueryError(lateContext{context.Background()}, "id", timeout)
	assert.ErrorIs(t, err, ErrQueryTimeout)
	assert.ErrorAs(t, err, new(*AbandonedError), "the query can still be running")

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	err = classifyQueryError(lateContext{cancelled}, "id", timeout)
	assert.ErrorIs(t, err, ErrQueryUnavailable, "cancelled before the deadline")

	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	err = classifyQueryError(ctx, "id", timeout)
	assert.ErrorIs(t, err, ErrQueryUnavailable, "a server that does not answer in time")
}
