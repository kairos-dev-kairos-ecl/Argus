package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/cmd/argus/tui/api"
	"github.com/argusxdr/argus/cmd/argus/tui/internal/fakeserver"
)

const streamRoute = "GET /v1/signals/stream"

func write(conn *websocket.Conn, text string) {
	_ = conn.WriteMessage(websocket.TextMessage, []byte(text))
}

func ready(conn *websocket.Conn) { write(conn, `{"type":"ready"}`) }

// hold keeps a stream open until the client leaves.
func hold(conn *websocket.Conn) { _, _, _ = conn.ReadMessage() }

func openStream(t *testing.T, c *api.Client) *api.Stream {
	t.Helper()
	s := c.OpenStream()
	t.Cleanup(s.Close)
	return s
}

// until returns the first batch with the status, and the signals up to it.
func until(t *testing.T, s *api.Stream, status api.StreamStatus) (api.StreamBatch, []api.Signal) {
	t.Helper()
	found := make(chan api.StreamBatch, 1)
	var signals []api.Signal
	go func() {
		for {
			b := s.Next()
			signals = append(signals, b.Signals...)
			if b.Status == status || b.Status == api.StreamEnded {
				found <- b
				return
			}
		}
	}()
	select {
	case b := <-found:
		require.Equal(t, status, b.Status, b.Reason)
		return b, signals
	case <-time.After(10 * time.Second):
		require.Fail(t, "the status does not come")
		return api.StreamBatch{}, nil
	}
}

func TestStream(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{Stream: func(conn *websocket.Conn, _ int) {
		ready(conn)
		write(conn, `not JSON`)
		write(conn, `{"signal_id":"s1","category":"\u001b]0;x\u0007","source":{"app_id":"\u009b2J"}}`)
		hold(conn)
	}})
	c, state := signIn(t, s)
	stream := openStream(t, c)
	var got []api.Signal
	require.Eventually(t, func() bool {
		b := stream.Next()
		got = append(got, b.Signals...)
		return len(got) > 0
	}, 5*time.Second, time.Millisecond)
	assert.Equal(t, "s1", got[0].ID)
	assert.Equal(t, `\x1b]0;x\x07`, got[0].Category)
	assert.Equal(t, `\x9b2J`, got[0].Source.AppID)

	sent := s.Requests(streamRoute)
	require.Len(t, sent, 1)
	assert.Equal(t, state.Bearer(), sent[0].Bearer)
	assert.Empty(t, sent[0].Query)
}

func TestStream_RefusedRefreshesOnce(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{Stream: func(conn *websocket.Conn, _ int) {
		fakeserver.CloseStream(conn, websocket.ClosePolicyViolation, "authentication failed")
	}})
	c, state := signIn(t, s)
	c.SetTiming(time.Millisecond, time.Millisecond, time.Hour)
	until(t, openStream(t, c), api.StreamEnded)
	time.Sleep(50 * time.Millisecond)
	assert.Len(t, s.Requests("POST /api/v1/auth/refresh"), 1)
	assert.Len(t, s.Requests(streamRoute), 2)
	assert.True(t, state.IsAuthenticated(), "the session still works for everything else")
}

func TestStream_ExpiredToken(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{Stream: func(conn *websocket.Conn, token int) {
		if token == 0 {
			fakeserver.CloseStream(conn, websocket.ClosePolicyViolation, "authentication failed")
			return
		}
		ready(conn)
		hold(conn)
	}})
	c, _ := signIn(t, s)
	s.ExpireAccess()
	until(t, openStream(t, c), api.StreamLive)

	// If the session is over too, the user has to sign in
	c, state := signIn(t, s)
	s.EndSession()
	until(t, openStream(t, c), api.StreamEnded)
	assert.False(t, state.IsAuthenticated())
}

func TestStream_RefreshThatFailsForNowIsTriedAgain(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{Refresh: http.StatusServiceUnavailable, Stream: func(conn *websocket.Conn, token int) {
		if token == 0 {
			fakeserver.CloseStream(conn, websocket.ClosePolicyViolation, "authentication failed")
			return
		}
		ready(conn)
		hold(conn)
	}})
	c, state := signIn(t, s)
	c.SetTiming(time.Millisecond, 5*time.Millisecond, time.Hour)
	s.ExpireAccess()
	stream := openStream(t, c)
	until(t, stream, api.StreamRetrying)
	assert.True(t, state.IsAuthenticated())
	s.Set(func(o *fakeserver.Options) { o.Refresh = 0 })
	until(t, stream, api.StreamLive)
}

func TestStream_UnavailableBacksOff(t *testing.T) {
	var mu sync.Mutex
	var times []time.Time
	s := fakeserver.New(t, fakeserver.Options{Stream: func(conn *websocket.Conn, _ int) {
		mu.Lock()
		times = append(times, time.Now())
		n := len(times)
		mu.Unlock()
		if n == 1 || n == 6 {
			ready(conn)
		}
		if n == 6 {
			hold(conn)
		}
		fakeserver.CloseStream(conn, websocket.CloseTryAgainLater, "too many \x1bstreams")
	}})
	c, _ := signIn(t, s)
	c.SetTiming(20*time.Millisecond, 80*time.Millisecond, time.Hour)
	stream := openStream(t, c)
	b, _ := until(t, stream, api.StreamRetrying)
	assert.Equal(t, `too many \x1bstreams`, b.Reason)
	b, _ = until(t, stream, api.StreamLive)
	assert.True(t, b.Resumed, "signals were missed")
	assert.Empty(t, s.Requests("POST /api/v1/auth/refresh"))
	mu.Lock()
	defer mu.Unlock()
	for i, least := range []time.Duration{10, 20, 40, 40, 40} {
		assert.GreaterOrEqual(t, times[i+1].Sub(times[i]), least*time.Millisecond, "wait %d", i+1)
	}
}

func TestStream_FasterThanTheScreen(t *testing.T) {
	sent := make(chan struct{})
	s := fakeserver.New(t, fakeserver.Options{Stream: func(conn *websocket.Conn, _ int) {
		ready(conn)
		for i := range 1500 {
			write(conn, fmt.Sprintf(`{"signal_id":"s%d"}`, i))
		}
		fakeserver.CloseStream(conn, websocket.CloseGoingAway, strings.Repeat("x", 10))
		hold(conn)
		close(sent)
	}})
	c, _ := signIn(t, s)
	c.SetTiming(time.Hour, time.Hour, time.Hour)
	stream := openStream(t, c)
	<-sent
	time.Sleep(50 * time.Millisecond)
	b := stream.Next()
	assert.Len(t, b.Signals, 1000)
	assert.Equal(t, 500, b.Skipped)
	assert.Equal(t, "s1499", b.Signals[999].ID)
}

func TestStream_Close(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{})
	s.Close()
	c := apiClientFor(s.URL)
	c.SetTiming(time.Hour, time.Hour, time.Hour)
	stream := c.OpenStream()
	until(t, stream, api.StreamRetrying)
	stream.Close()
	until(t, stream, api.StreamEnded)
}
