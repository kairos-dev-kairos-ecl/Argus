package server

import (
	"context"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	// healthTimeout limits all checks together, whether or not they respect their
	// context.
	healthTimeout = 2 * time.Second
	// healthMaxAge is for how long a result is used again. Everybody can ask, so
	// asking often must not cost more.
	healthMaxAge = time.Second
)

// Health tells whether the services that the server needs answer.
type Health struct {
	checks map[string]func(context.Context) error
	log    *zap.Logger

	mu     sync.Mutex
	latest *healthResult
	busy   map[string]bool // checks that have not returned, perhaps since an earlier round
}

type healthResult struct {
	began time.Time
	done  chan struct{} // closed when the rest is set

	Status     string                     `json:"status"` // healthy or degraded
	Components map[string]componentHealth `json:"components"`
}

type componentHealth struct {
	Status    string `json:"status"` // healthy or unhealthy
	LatencyMs int64  `json:"latency_ms,omitempty"`
	Error     string `json:"error,omitempty"`
	cause     error  // for the log only
}

// NewHealth returns a Health with a check for each service. A service that is not
// there, or was not when the server started, has a nil check.
func NewHealth(checks map[string]func(context.Context) error, log *zap.Logger) *Health {
	return &Health{checks: checks, log: log, busy: map[string]bool{}}
}

// ServeStatus answers with the overall status only, always with 200.
func (h *Health) ServeStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": h.result().Status})
}

// ServeDetails answers with the status of each service.
func (h *Health) ServeDetails(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.result())
}

// result returns a recent result. Requests at the same time share one round.
func (h *Health) result() *healthResult {
	h.mu.Lock()
	r := h.latest
	if r == nil || (r.finished() && time.Since(r.began) > healthMaxAge) {
		previous := r
		r = &healthResult{began: time.Now(), done: make(chan struct{})}
		h.latest = r
		go h.run(r, previous)
	}
	h.mu.Unlock()
	<-r.done // at most healthTimeout
	return r
}

func (r *healthResult) finished() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func (h *Health) run(r, previous *healthResult) {
	defer close(r.done)
	ctx, cancel := context.WithTimeout(context.Background(), healthTimeout)
	defer cancel()

	type answer struct {
		name   string
		health componentHealth
	}
	answers := make(chan answer, len(h.checks)) // nobody may be reading any more
	r.Components = make(map[string]componentHealth, len(h.checks))
	waiting := 0
	for name, check := range h.checks {
		if check == nil {
			r.Components[name] = componentHealth{Status: "unhealthy", Error: "not connected"}
			continue
		}
		r.Components[name] = componentHealth{Status: "unhealthy", Error: "no answer in time"}
		if !h.start(name) {
			continue
		}
		waiting++
		go func() {
			err := check(ctx)
			h.finish(name)
			health := componentHealth{Status: "healthy", LatencyMs: time.Since(r.began).Milliseconds()}
			if err != nil {
				health = componentHealth{Status: "unhealthy", Error: "unavailable", cause: err}
			}
			answers <- answer{name, health}
		}()
	}
	for ; waiting > 0; waiting-- {
		select {
		case a := <-answers:
			r.Components[a.name] = a.health
		case <-ctx.Done():
			waiting = 1
		}
	}

	r.Status = "healthy"
	for name, c := range r.Components {
		if c.Status != "healthy" {
			r.Status = "degraded"
		}
		// previous is finished, or this round would not have begun
		if previous != nil && previous.Components[name].Status != c.Status {
			h.log.Warn("health of a component has changed", zap.String("component", name),
				zap.String("status", c.Status), zap.String("problem", c.Error), zap.NamedError("cause", c.cause))
		}
	}
}

// start reports whether a check may run: not if the one before still hangs.
func (h *Health) start(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.busy[name] {
		return false
	}
	h.busy[name] = true
	return true
}

func (h *Health) finish(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.busy[name] = false
}
