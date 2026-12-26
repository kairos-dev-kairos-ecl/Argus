package api_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/cmd/argus/tui/api"
	"github.com/argusxdr/argus/cmd/argus/tui/auth"
	"github.com/argusxdr/argus/cmd/argus/tui/internal/fakeserver"
)

func signIn(t *testing.T, s *fakeserver.Server) (*api.Client, *auth.AuthState) {
	t.Helper()
	c := auth.NewClient(s.URL)
	state, _, err := c.Login(context.Background(), fakeserver.Email, fakeserver.Password)
	require.NoError(t, err)
	return api.NewClient(s.URL, state, c), state
}

// apiClientFor returns a client with a token that the server at url never gave.
func apiClientFor(url string) *api.Client {
	state := auth.NewAuthState()
	state.Set("token", time.Now().Add(time.Hour), fakeserver.Email, "admin")
	return api.NewClient(url, state, auth.NewClient(url))
}

func TestRefreshThatFails(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{"GET /x": `{}`}})
	for status, signedOut := range map[int]bool{
		http.StatusTooManyRequests: false, http.StatusServiceUnavailable: false, http.StatusInternalServerError: false,
		http.StatusUnauthorized: true, http.StatusForbidden: true,
	} {
		s.Set(func(o *fakeserver.Options) { o.Refresh = 0 })
		c, state := signIn(t, s)
		s.ExpireAccess()
		s.Set(func(o *fakeserver.Options) { o.Refresh = status })
		err := c.Get(context.Background(), "/x", nil)
		require.Error(t, err)
		assert.Equal(t, signedOut, !state.IsAuthenticated(), status)
		assert.Equal(t, signedOut, assert.ObjectsAreEqual(api.ErrUnauthenticated, err), "%d: %v", status, err)
	}

	// Without a network either
	s.Set(func(o *fakeserver.Options) { o.Refresh = 0 })
	c, state := signIn(t, s)
	s.Close()
	require.Error(t, c.Get(context.Background(), "/x", nil))
	assert.True(t, state.IsAuthenticated())
}

// The server ends a session whose refresh token is used twice, so many requests that
// fail together refresh once.
func TestManyRequestsRefreshOnce(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{Answers: map[string]string{"GET /x": `{}`}})
	c, state := signIn(t, s)
	s.ExpireAccess()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { assert.NoError(t, c.Get(context.Background(), "/x", nil)) })
	}
	wg.Wait()
	assert.Len(t, s.Requests("POST /api/v1/auth/refresh"), 1)
	assert.True(t, state.IsAuthenticated())
}

func TestErrorsSayWhatTheServerSaid(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{
		Statuses: map[string]int{"GET /x": http.StatusConflict},
		Answers:  map[string]string{"GET /x": "this is the last admin"},
	})
	c, _ := signIn(t, s)
	err := c.Get(context.Background(), "/x", nil)
	assert.ErrorContains(t, err, "this is the last admin")
	assert.NotContains(t, err.Error(), "{")
}
