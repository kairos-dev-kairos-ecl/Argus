package auth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/cmd/argus/tui/auth"
	"github.com/argusxdr/argus/cmd/argus/tui/internal/fakeserver"
)

func TestLogin(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{Role: "viewer"})
	c := auth.NewClient(s.URL)
	state, mfa, err := c.Login(context.Background(), fakeserver.Email, fakeserver.Password)
	require.NoError(t, err)
	assert.False(t, mfa)
	assert.NotEmpty(t, state.Bearer())
	assert.Equal(t, fakeserver.Email, state.Email())
	assert.Equal(t, "viewer", state.Role())

	before := state.Bearer()
	require.NoError(t, c.RefreshTokens(context.Background(), state))
	assert.NotEqual(t, before, state.Bearer())
	assert.Equal(t, "viewer", state.Role())
}

func TestLogin_Refused(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{})
	c := auth.NewClient(s.URL)
	_, _, err := c.Login(context.Background(), fakeserver.Email, "wrong-password")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid credentials")
	assert.NotContains(t, err.Error(), "{", "the body as it is")
	assert.NotContains(t, err.Error(), "wrong-password")

	s.Set(func(o *fakeserver.Options) { o.LoginStatus = http.StatusTooManyRequests })
	_, _, err = c.Login(context.Background(), fakeserver.Email, fakeserver.Password)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "42 s", "when to try again")
}

func TestVerifyMFA(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{MFA: true})
	c := auth.NewClient(s.URL)
	for sent, want := range map[string]string{
		fakeserver.Code:             `{"mfa_token":"mfa-token","code":"123456"}`,
		"123 456":                   `{"mfa_token":"mfa-token","code":"123456"}`,
		" " + fakeserver.BackupCode: `{"mfa_token":"mfa-token","backup_code":"AB12CD34"}`,
	} {
		_, mfa, err := c.Login(context.Background(), fakeserver.Email, fakeserver.Password)
		require.NoError(t, err)
		require.True(t, mfa)
		state, err := c.VerifyMFA(context.Background(), fakeserver.MFAToken, sent)
		require.NoError(t, err, sent)
		assert.NotEmpty(t, state.Bearer())
		all := s.Requests("POST /api/v1/auth/mfa/challenge")
		assert.JSONEq(t, want, all[len(all)-1].Body)
	}
	_, err := c.VerifyMFA(context.Background(), fakeserver.MFAToken, "000000")
	assert.ErrorContains(t, err, "invalid TOTP code")
}

func TestLogout(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{})
	c := auth.NewClient(s.URL)
	state, _, err := c.Login(context.Background(), fakeserver.Email, fakeserver.Password)
	require.NoError(t, err)

	s.Set(func(o *fakeserver.Options) { o.Logout = http.StatusServiceUnavailable })
	require.Error(t, c.Logout(context.Background(), state))
	assert.False(t, state.IsAuthenticated())
	require.True(t, s.HasSession())

	// The cookie is still there, and enough
	s.Set(func(o *fakeserver.Options) { o.Logout = 0 })
	require.NoError(t, c.Logout(context.Background(), state))
	assert.False(t, s.HasSession())
}

// A password must not follow a redirect to another host.
func TestRedirectsAreNotFollowed(t *testing.T) {
	var got int
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { got++ }))
	defer other.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("X-CSRF-Token", "x")
			return
		}
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer s.Close()
	_, _, err := auth.NewClient(s.URL).Login(context.Background(), fakeserver.Email, fakeserver.Password)
	require.Error(t, err)
	assert.Zero(t, got)
}

// Over plain http the cookies of such a server never come back, so login cannot work.
// The password is not sent for nothing.
func TestCookiesForHTTPSOnly(t *testing.T) {
	s := fakeserver.New(t, fakeserver.Options{SecureOnly: true})
	_, _, err := auth.NewClient(s.URL).Login(context.Background(), fakeserver.Email, fakeserver.Password)
	assert.ErrorContains(t, err, "https")
	assert.Empty(t, s.Requests("POST /api/v1/auth/login"))
}
