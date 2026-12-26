package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/argusxdr/argus/cmd/argus/tui/auth"
	"github.com/argusxdr/argus/cmd/argus/tui/safetext"
	"github.com/argusxdr/argus/cmd/argus/tui/transport"
)

const (
	streamPath = "/v1/signals/stream"
	// maxPending is how many signals wait for the screen, which shows no more
	maxPending = 1000
	maxMessage = 16 << 20
)

// streamTiming says how long a stream waits for what.
type streamTiming struct {
	firstDelay, maxDelay time.Duration // before connecting again
	stable               time.Duration // a stream that lasted this long worked
	silence              time.Duration // the server pings every 30 seconds
	collect              time.Duration // between two batches
}

var defaultStreamTiming = streamTiming{
	firstDelay: time.Second, maxDelay: time.Minute, stable: 30 * time.Second,
	silence: 90 * time.Second, collect: 100 * time.Millisecond,
}

// StreamStatus is the state of the connection.
type StreamStatus int

// A stream begins in StreamConnecting, and after StreamEnded nothing follows.
const (
	StreamConnecting StreamStatus = iota
	StreamLive
	StreamRetrying
	StreamEnded
)

// StreamBatch is what has happened since the last one.
type StreamBatch struct {
	Status  StreamStatus
	Reason  string   // why it is not live
	Signals []Signal // oldest first
	Skipped int      // signals that came faster than they could be shown
	Resumed bool     // it is live again, and signals were missed in between
}

// Stream receives signals as the server gets them. It connects again until Close,
// unless the server refuses the user.
type Stream struct {
	client *Client
	cancel context.CancelFunc

	mu   sync.Mutex
	next StreamBatch
	wake chan struct{} // holds a value if there is something in next
}

// OpenStream starts a stream.
func (c *Client) OpenStream() *Stream {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Stream{client: c, cancel: cancel, wake: make(chan struct{}, 1)}
	go s.run(ctx)
	return s
}

// Close ends the stream. A waiting Next returns.
func (s *Stream) Close() { s.cancel() }

// Next waits for news. After a batch with StreamEnded there are none.
func (s *Stream) Next() StreamBatch {
	<-s.wake
	time.Sleep(s.client.timing.collect) // many signals are one update of the screen
	s.mu.Lock()
	defer s.mu.Unlock()
	batch := s.next
	s.next = StreamBatch{Status: batch.Status, Reason: batch.Reason}
	if batch.Status == StreamEnded {
		s.notify() // for whoever asks again
	}
	return batch
}

func (s *Stream) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Stream) update(change func(b *StreamBatch)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.next)
	s.notify()
}

func (s *Stream) status(status StreamStatus, reason string) {
	s.update(func(b *StreamBatch) { b.Status, b.Reason = status, reason })
}

// errRefused means that the server did not accept the token, or ended the session.
var errRefused = errors.New("the server refused the live stream")

func (s *Stream) run(ctx context.Context) {
	defer s.cancel()
	t := s.client.timing
	delay := t.firstDelay
	renewed := false // since the stream last worked
	wasLive := false
	for {
		used := s.client.state.Bearer()
		liveFor, err := s.receive(ctx, used, &wasLive)
		if ctx.Err() != nil {
			s.status(StreamEnded, "")
			return
		}
		if liveFor >= t.stable {
			delay, renewed = t.firstDelay, false
		}
		if errors.Is(err, errRefused) {
			if renewed { // with a new token too: another would not help
				s.status(StreamEnded, errRefused.Error())
				return
			}
			err = s.client.authClient.Renew(ctx, s.client.state, used)
			if err == nil {
				renewed = true
				continue
			}
			if errors.Is(err, auth.ErrSessionEnded) {
				s.status(StreamEnded, err.Error())
				return
			}
		}
		s.status(StreamRetrying, safetext.Line(err.Error()))
		// Random, so that not all clients come back at the same moment
		wait := time.NewTimer(delay/2 + rand.N(delay/2+1)) // #nosec G404 -- not a secret
		select {
		case <-ctx.Done():
			wait.Stop()
			s.status(StreamEnded, "")
			return
		case <-wait.C:
		}
		delay = min(2*delay, t.maxDelay)
	}
}

// receive connects once and takes signals until the connection ends. It returns how
// long it was live.
//
// SECURITY CONSTRAINT 2: the token goes in the Authorization header, which the server
// wants from programs that send no Origin. It must never be in the URL, which is logged.
func (s *Stream) receive(ctx context.Context, token string, wasLive *bool) (live time.Duration, err error) {
	if token == "" {
		return 0, errRefused
	}
	dialer := websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: transport.Timeout}
	url := "ws" + strings.TrimPrefix(s.client.baseURL, "http") + streamPath
	conn, resp, err := dialer.DialContext(ctx, url, http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		if resp != nil && errors.Is(err, websocket.ErrBadHandshake) {
			if resp.StatusCode == http.StatusUnauthorized {
				return 0, errRefused
			}
			return 0, transport.NewStatusError(resp)
		}
		return 0, fmt.Errorf("cannot reach the server: %w", err)
	}
	defer func() { _ = conn.Close() }()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()

	conn.SetReadLimit(maxMessage)
	alive := func(wait time.Duration) { _ = conn.SetReadDeadline(time.Now().Add(wait)) }
	alive(transport.Timeout)
	conn.SetPingHandler(func(data string) error {
		alive(s.client.timing.silence)
		_ = conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(transport.Timeout))
		return nil
	})

	var began time.Time
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			if !began.IsZero() {
				live = time.Since(began)
			}
			return live, streamError(err)
		}
		alive(s.client.timing.silence)
		if began.IsZero() {
			var first struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(data, &first) != nil || first.Type != "ready" {
				return 0, errors.New("the server gave an unexpected answer")
			}
			began = time.Now()
			resumed := *wasLive
			*wasLive = true
			s.update(func(b *StreamBatch) {
				b.Status, b.Reason = StreamLive, ""
				b.Resumed = b.Resumed || resumed
			})
			continue
		}
		var signal Signal
		if json.Unmarshal(data, &signal) != nil {
			continue
		}
		safetext.Clean(&signal)
		s.update(func(b *StreamBatch) {
			if len(b.Signals) == maxPending {
				b.Signals = b.Signals[1:]
				b.Skipped++
			}
			b.Signals = append(b.Signals, signal)
		})
	}
}

// streamError explains why a connection ended.
func streamError(err error) error {
	var end *websocket.CloseError
	switch {
	case !errors.As(err, &end):
		return fmt.Errorf("connection lost: %w", err)
	case end.Code == websocket.ClosePolicyViolation:
		return errRefused
	case end.Text != "":
		return errors.New(end.Text)
	default:
		return errors.New("connection lost")
	}
}
