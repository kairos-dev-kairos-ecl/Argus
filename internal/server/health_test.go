package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
)

func get(h http.HandlerFunc) string {
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest("GET", "/", nil))
	return w.Body.String()
}

func works(context.Context) error { return nil }

func TestHealth(t *testing.T) {
	h := NewHealth(map[string]func(context.Context) error{"a": works, "b": works}, zap.NewNop())
	assert.JSONEq(t, `{"status":"healthy"}`, get(h.ServeStatus))

	h = NewHealth(map[string]func(context.Context) error{"a": works, "b": nil,
		"c": func(context.Context) error { return errors.New("dial 10.0.0.7: refused") }}, zap.NewNop())
	assert.JSONEq(t, `{"status":"degraded"}`, get(h.ServeStatus))
	assert.JSONEq(t, `{"status":"degraded","components":{"a":{"status":"healthy"},
		"b":{"status":"unhealthy","error":"not connected"},"c":{"status":"unhealthy","error":"unavailable"}}}`, get(h.ServeDetails))
}

// A check that ignores its context, as the Redis client can, must not hold up
// requests, nor may one more of it hang with each of them.
func TestHealth_CheckHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var hanging atomic.Int32
		h := NewHealth(map[string]func(context.Context) error{"good": works, "bad": func(context.Context) error {
			hanging.Add(1)
			<-release
			return nil
		}}, zap.NewNop())

		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				began := time.Now()
				assert.JSONEq(t, `{"status":"degraded"}`, get(h.ServeStatus))
				assert.LessOrEqual(t, time.Since(began), healthTimeout)
			})
		}
		wg.Wait()
		for range 5 {
			time.Sleep(2 * healthMaxAge)
			assert.Contains(t, get(h.ServeDetails), `"bad":{"status":"unhealthy","error":"no answer in time"}`)
		}
		assert.EqualValues(t, 1, hanging.Load())

		close(release)
		time.Sleep(2 * healthMaxAge)
		assert.JSONEq(t, `{"status":"healthy"}`, get(h.ServeStatus))
	})
}

func TestHealth_ResultIsReused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checks atomic.Int32
		h := NewHealth(map[string]func(context.Context) error{"a": func(context.Context) error {
			checks.Add(1)
			return nil
		}}, zap.NewNop())
		for range 10 {
			get(h.ServeStatus)
		}
		assert.EqualValues(t, 1, checks.Load())
		time.Sleep(2 * healthMaxAge)
		get(h.ServeStatus)
		assert.EqualValues(t, 2, checks.Load())
	})
}
