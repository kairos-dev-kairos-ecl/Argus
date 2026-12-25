package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/httpx"
	"github.com/argusxdr/argus/internal/metrics"
)

const (
	wsAuthTimeout  = 5 * time.Second // from the handshake to a verified token
	wsPingInterval = 30 * time.Second
	wsWriteTimeout = 5 * time.Second // a client that takes longer is disconnected
	wsCloseTimeout = time.Second     // to tell a client why its stream ends
	wsReadLimit    = 8 << 10         // bytes in a message

	// wsVerifyWithin is how long a stream may go on without a successful check of its
	// session, whether the session ended or cannot be checked. Checks are more
	// frequent, so that one can fail and be tried again.
	wsVerifyWithin    = 30 * time.Second
	wsRecheckInterval = 20 * time.Second
	wsRetryInterval   = 2 * time.Second // after a check that failed

	// wsMaxPending limits the connections that have not authenticated yet, and
	// wsMaxPendingPerClient those of one client, so that it cannot take them all.
	wsMaxPending          = 1000
	wsMaxPendingPerClient = 20
	wsMaxStreams          = 10 // of one session
)

// streamEnd is why a stream ends, as the client is told.
type streamEnd struct {
	code   int
	reason string
}

func (e *streamEnd) Error() string { return e.reason }

var (
	endUnauthenticated = &streamEnd{websocket.ClosePolicyViolation, "authentication failed"}
	endSession         = &streamEnd{websocket.ClosePolicyViolation, "session ended"}
	endUnverifiable    = &streamEnd{websocket.CloseTryAgainLater, "service unavailable"}
	endTooMany         = &streamEnd{websocket.CloseTryAgainLater, "too many streams"}
	endShutdown        = &streamEnd{websocket.CloseGoingAway, "server stopping"}
	endClient          = &streamEnd{websocket.CloseNormalClosure, "connection lost"}
)

// AccessTokenVerifier verifies access tokens and no other kind, as
// auth.TokenManager does.
type AccessTokenVerifier interface {
	VerifyAccessToken(token string) (*auth.Claims, error)
}

// StreamConfig says who may open a stream.
type StreamConfig struct {
	Tokens AccessTokenVerifier // required
	// Sessions is asked when a stream opens and every 20 seconds after. It must not
	// cache: that would add to the 30 seconds that a revoked session can stream.
	//
	// auth.SessionChecker records each check as a use of the session. That is
	// intended: an open stream keeps its session from ending as idle. The limit of 7
	// days still ends both.
	Sessions auth.SessionValidator // required
	// PublicURL is server.public_url. If it is set, browsers must come from there.
	// If not, their origin must be the address they sent the request to.
	PublicURL string
	// ExtraOrigins are accepted too: the Vite address with --dev.
	ExtraOrigins []string
	// Metrics counts the log lines that are left out. It may be nil.
	Metrics *metrics.Stream
}

// WebSocketHandler streams signals to WebSocket clients. It authenticates them by
// itself, since a browser can send its token only after the handshake.
type WebSocketHandler struct {
	ctx         context.Context // ends the streams
	stop        context.CancelFunc
	active      atomic.Int64 // connections
	broadcaster *SignalBroadcaster
	log         *zap.Logger
	limitedLog  *zap.Logger // for what clients can cause
	upgrader    websocket.Upgrader
	tokens      AccessTokenVerifier
	sessions    auth.SessionValidator
	permissions *auth.PermissionChecker
	origins     []string
	ownHost     bool          // accept the address of the request as origin
	pending     chan struct{} // a slot for each connection without authentication
	clients     counter       // the same, by client
	streams     counter       // by session

	authTimeout, pingInterval, writeTimeout      time.Duration
	verifyWithin, recheckInterval, retryInterval time.Duration
}

// counter limits how many of something each key has at a time.
type counter struct {
	limit int
	mu    sync.Mutex
	n     map[string]int
}

// add counts one more until done is called, or returns false at the limit.
func (c *counter) add(key string) (done func(), ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n[key] >= c.limit {
		return nil, false
	}
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[key]++
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.n[key]--; c.n[key] == 0 {
			delete(c.n, key)
		}
	}, true
}

// NewWebSocketHandler creates a handler whose streams end with ctx or Stop. The
// route must come after httpx.ClientIP, which tells clients apart. It panics if it
// is given nothing to authenticate clients with.
func NewWebSocketHandler(ctx context.Context, b *SignalBroadcaster, cfg StreamConfig, log *zap.Logger) *WebSocketHandler {
	if cfg.Tokens == nil || cfg.Sessions == nil {
		panic("ingest: NewWebSocketHandler needs Tokens and Sessions")
	}
	if log == nil {
		log = zap.NewNop()
	}
	ctx, stop := context.WithCancel(ctx)
	h := &WebSocketHandler{
		ctx:         ctx,
		stop:        stop,
		broadcaster: b,
		log:         log,
		limitedLog: log.WithOptions(zap.WrapCore(func(core zapcore.Core) zapcore.Core {
			return zapcore.NewSamplerWithOptions(core, time.Minute, 10, 0, // of each message
				zapcore.SamplerHook(func(_ zapcore.Entry, decision zapcore.SamplingDecision) {
					if cfg.Metrics != nil && decision&zapcore.LogDropped != 0 {
						cfg.Metrics.LogLinesDropped.Inc()
					}
				}))
		})),
		tokens:      cfg.Tokens,
		sessions:    cfg.Sessions,
		permissions: auth.NewPermissionChecker(),
		ownHost:     cfg.PublicURL == "",
		pending:     make(chan struct{}, wsMaxPending),
		clients:     counter{limit: wsMaxPendingPerClient},
		streams:     counter{limit: wsMaxStreams},

		authTimeout:     wsAuthTimeout,
		pingInterval:    wsPingInterval,
		writeTimeout:    wsWriteTimeout,
		verifyWithin:    wsVerifyWithin,
		recheckInterval: wsRecheckInterval,
		retryInterval:   wsRetryInterval,
	}
	for _, raw := range append([]string{cfg.PublicURL}, cfg.ExtraOrigins...) {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			h.origins = append(h.origins, origin(u.Scheme, u.Host))
		}
	}
	h.upgrader = websocket.Upgrader{HandshakeTimeout: wsWriteTimeout, CheckOrigin: h.originAllowed}
	return h
}

// RegisterRoutes registers WebSocket routes.
func (h *WebSocketHandler) RegisterRoutes(mux *chi.Mux) {
	mux.Get("/v1/signals/stream", h.handleStream)
}

// Stop ends all streams and refuses new ones. http.Server.Shutdown does not know
// them, so give Stop to its RegisterOnShutdown.
func (h *WebSocketHandler) Stop() { h.stop() }

// Wait returns when all clients have been told that their streams ended, or after
// the timeout.
func (h *WebSocketHandler) Wait(timeout time.Duration) {
	for deadline := time.Now().Add(timeout); h.active.Load() > 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
}

// origin writes an origin as browsers do: in lower case, without a default port.
func origin(scheme, host string) string {
	host = strings.ToLower(host)
	switch scheme {
	case "http":
		host = strings.TrimSuffix(host, ":80")
	case "https":
		host = strings.TrimSuffix(host, ":443")
	}
	return scheme + "://" + host
}

// originAllowed decides which pages may connect. Only programs that are not
// browsers send no origin, and they must send an Authorization header.
//
// Without a public URL, a page on a name that an attacker points at this server
// (DNS rebinding) passes. It gains nothing: it has no access token, and the stream
// never accepts a cookie. Behind a proxy that handles TLS the origin is https but
// this connection is not, so there public_url must be set: a header that names the
// scheme could be forged.
func (h *WebSocketHandler) originAllowed(r *http.Request) bool {
	switch got := r.Header.Values("Origin"); len(got) {
	case 0:
		return r.Header.Get("Authorization") != ""
	case 1:
		if h.ownHost {
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			if got[0] == origin(scheme, r.Host) {
				return true
			}
		}
		return slices.Contains(h.origins, got[0])
	default:
		return false
	}
}

// handleStream upgrades the connection, authenticates it, and sends it each new
// signal as a JSON text message.
func (h *WebSocketHandler) handleStream(w http.ResponseWriter, r *http.Request) {
	h.active.Add(1)
	defer h.active.Add(-1)
	address := httpx.RequestIP(r)
	if address == "" { // the proxy did not say
		address = r.RemoteAddr
	}
	log := h.limitedLog.With(zap.String("address", address))

	if !h.originAllowed(r) {
		if got := r.Header.Get("Origin"); got != "" {
			log.Warn("refused a live stream because of its origin. If that is the address where users open "+
				"Argus, for example through a proxy, set server.public_url (ARGUS_SERVER_PUBLIC_URL) to it",
				zap.String("origin", truncate(got)), zap.String("host", truncate(r.Host)))
		} else {
			log.Warn("refused a live stream that has neither an origin nor an Authorization header")
		}
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	clientDone, ok := h.clients.add(httpx.ClientKey(r))
	if !ok {
		log.Warn("refused a live stream, because its client has too many connections that did not authenticate. " +
			"All clients behind a proxy that is not in server.trusted_proxies (ARGUS_SERVER_TRUSTED_PROXIES) " +
			"count as one")
		http.Error(w, "too many connections", http.StatusTooManyRequests)
		return
	}
	select {
	case h.pending <- struct{}{}:
	default:
		clientDone()
		log.Warn("refused a live stream, because too many connections did not authenticate")
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	release := sync.OnceFunc(func() {
		<-h.pending
		clientDone()
	})
	defer release()

	deadline := time.Now().Add(h.authTimeout)
	conn, err := h.upgrader.Upgrade(w, r, nil) // answers the request if it fails
	if err != nil {
		log.Warn("websocket handshake failed", zap.Error(err))
		return
	}
	defer conn.Close()
	conn.SetReadLimit(wsReadLimit)

	claims, checked, err := h.authenticate(conn, r.Header.Get("Authorization"), deadline)
	if err == nil {
		if done, ok := h.streams.add(claims.SessionID); ok {
			defer done()
			release()
			err = h.stream(conn, claims, checked)
		} else {
			err = endTooMany
		}
	}
	end := endClient
	errors.As(err, &end)
	switch end {
	case endUnauthenticated:
		log.Warn("live stream: authentication failed")
	case endTooMany:
		log.Warn("refused a live stream, because its session has too many", zap.Stringer("user_id", claims.UserID))
	default:
		h.log.Debug("live stream closed", zap.String("reason", end.reason), zap.String("address", address))
	}
	// Fails if the client is gone
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(end.code, end.reason),
		time.Now().Add(wsCloseTimeout))
}

func truncate(s string) string { return s[:min(len(s), 200)] }

// authenticate verifies the token in the Authorization header or, without one, in
// the first message. All of it must be done by the deadline. The error is a
// *streamEnd; the log does not say more, since details could contain the token. The
// time is when the check of the session began.
func (h *WebSocketHandler) authenticate(conn *websocket.Conn, header string, deadline time.Time) (*auth.Claims, time.Time, error) {
	var never time.Time
	ctx, cancel := context.WithDeadline(h.ctx, deadline)
	defer cancel()

	var token string
	if header != "" {
		var ok bool
		if token, ok = strings.CutPrefix(header, auth.BearerScheme+" "); !ok {
			return nil, never, endUnauthenticated
		}
	} else {
		// One deadline, which nothing that the client sends can move
		_ = conn.SetReadDeadline(deadline)
		stop := context.AfterFunc(h.ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
		defer stop()
		kind, data, err := conn.ReadMessage()
		if h.ctx.Err() != nil {
			return nil, never, endShutdown
		}
		var msg struct {
			Type  string `json:"type"`
			Token string `json:"token"`
		}
		if err != nil || kind != websocket.TextMessage || json.Unmarshal(data, &msg) != nil || msg.Type != "auth" {
			return nil, never, endUnauthenticated
		}
		token = msg.Token
	}

	claims, err := h.tokens.VerifyAccessToken(token)
	if err != nil || !h.permissions.HasPermission(claims.Role, auth.PermSignalsRead) {
		return nil, never, endUnauthenticated
	}
	checked := time.Now()
	switch err := h.sessions.Check(ctx, claims.SessionID, claims.UserID.String(), claims.Role); {
	case err == nil:
		return claims, checked, nil
	case errors.Is(err, auth.ErrSessionInvalid):
		return nil, never, endUnauthenticated
	case h.ctx.Err() != nil:
		return nil, never, endShutdown
	default:
		h.limitedLog.Error("failed to check session", zap.Error(err))
		return nil, never, endUnverifiable
	}
}

// stream sends signals until the client leaves or is too slow, its session ends, or
// the server stops. Only this goroutine writes messages. The token may expire
// meanwhile: the session is what counts. It was found valid by a check that began at
// checked.
func (h *WebSocketHandler) stream(conn *websocket.Conn, claims *auth.Claims, checked time.Time) error {
	ctx, cancel := context.WithCancelCause(h.ctx)
	// The one rule for how long a stream lasts without a successful check. It also
	// limits a check and a write that are under way.
	var validUntil atomic.Pointer[time.Time]
	until := checked.Add(h.verifyWithin)
	validUntil.Store(&until)
	expire := time.AfterFunc(time.Until(until), func() { cancel(endUnverifiable) })
	defer expire.Stop()
	verified := func(checked time.Time) {
		until := checked.Add(h.verifyWithin)
		validUntil.Store(&until)
		expire.Reset(time.Until(until))
	}
	write := func(kind int, data []byte) error {
		deadline := time.Now().Add(h.writeTimeout)
		if until := *validUntil.Load(); until.Before(deadline) {
			deadline = until
		}
		_ = conn.SetWriteDeadline(deadline)
		return conn.WriteMessage(kind, data) // fails if the client does not take it in time
	}

	var wg sync.WaitGroup
	defer func() {
		cancel(nil)
		// Ends the read below. The caller can still send why the stream ended.
		_ = conn.SetReadDeadline(time.Now())
		wg.Wait()
	}()

	// Before "ready", so that the client misses nothing after it
	signals := h.broadcaster.Subscribe()
	defer h.broadcaster.Unsubscribe(signals)
	if err := write(websocket.TextMessage, []byte(`{"type":"ready"}`)); err != nil {
		return endClient
	}

	// A client that answers no ping for two intervals is gone
	alive := func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(2*h.pingInterval + h.writeTimeout))
		return ctx.Err() // else this could undo the deadline that ends the reading
	}
	_ = alive("")
	conn.SetPongHandler(alive)
	wg.Go(func() {
		// Reading handles pongs, and notices when the client leaves or sends too
		// much. The messages themselves mean nothing.
		for {
			_, msg, err := conn.NextReader()
			if err == nil {
				// To the end: the size limit starts again with each NextReader
				_, err = io.Copy(io.Discard, msg)
			}
			if err != nil {
				cancel(endClient)
				return
			}
		}
	})
	wg.Go(func() { cancel(h.watchSession(ctx, claims, verified)) })

	ping := time.NewTicker(h.pingInterval)
	defer ping.Stop()
	for {
		kind, data := websocket.PingMessage, []byte(nil)
		select {
		case <-ctx.Done():
		case <-ping.C:
		case sig := <-signals:
			var err error
			if data, err = json.Marshal(sig); err != nil {
				h.log.Warn("failed to marshal signal", zap.Error(err))
				continue
			}
			kind = websocket.TextMessage
		}
		// Whatever woke this up: nothing is sent once the session has ended
		if h.ctx.Err() != nil {
			return endShutdown
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err := write(kind, data); err != nil {
			return endClient
		}
	}
}

// watchSession checks the session until it ends or ctx is done, and returns why. It
// calls verified after each success with the time at which that check began: the
// session can have ended right after.
func (h *WebSocketHandler) watchSession(ctx context.Context, claims *auth.Claims, verified func(time.Time)) error {
	next := time.NewTimer(h.recheckInterval)
	defer next.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-next.C:
		}
		began := time.Now()
		err := h.sessions.Check(ctx, claims.SessionID, claims.UserID.String(), claims.Role)
		switch {
		case err == nil:
			verified(began)
			next.Reset(h.recheckInterval)
		case errors.Is(err, auth.ErrSessionInvalid):
			return endSession
		case ctx.Err() != nil:
			return ctx.Err()
		default:
			h.limitedLog.Error("failed to check the session of a live stream", zap.Error(err))
			next.Reset(h.retryInterval)
		}
	}
}
