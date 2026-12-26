package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"time"

	"github.com/argusxdr/argus/cmd/argus/tui/safetext"
	"github.com/argusxdr/argus/cmd/argus/tui/transport"
)

// ErrSessionEnded means that the server no longer accepts the session, so the user
// has to sign in again. Any other error of a refresh is one that can pass.
var ErrSessionEnded = errors.New("your session has ended, sign in again")

// Client signs in and out, and renews access tokens. It holds the refresh token, as
// a cookie in memory. It is safe for concurrent use.
type Client struct {
	baseURL    string
	httpClient *http.Client
	// turn is held while the session changes. The server ends a session whose refresh
	// token is used twice, and a refresh must not undo a logout
	turn chan struct{}
	// open is whether the server may have a session of this client, and closed whether
	// it must start no other. Both are for whoever holds turn
	open, closed bool
}

var errClosed = errors.New("the program is ending")

// NewClient creates an auth client for the server at baseURL.
func NewClient(baseURL string) *Client {
	jar, _ := cookiejar.New(nil) // never fails without options
	return &Client{baseURL: baseURL, httpClient: transport.NewHTTPClient(jar), turn: make(chan struct{}, 1)}
}

// Unencrypted returns the host of the server if passwords would travel to it over
// the network unencrypted, or else "".
func (c *Client) Unencrypted() string {
	if !transport.Unencrypted(c.baseURL) {
		return ""
	}
	return transport.Host(c.baseURL)
}

func (c *Client) lock(ctx context.Context) error {
	select {
	case c.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) unlock() { <-c.turn }

// tokenResponse is the answer to login, MFA challenge and refresh. The refresh token
// is not in it but in a cookie.
type tokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"` // seconds
	MFARequired bool   `json:"mfa_required"`
	MFAToken    string `json:"mfa_token"`
}

// claims returns who the access token is for. That is for display only: it is the
// server that checks the token.
func (r *tokenResponse) claims() (email, role string) {
	var claims struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if parts := strings.Split(r.AccessToken, "."); len(parts) == 3 {
		if data, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			_ = json.Unmarshal(data, &claims)
		}
	}
	return safetext.Line(claims.Email), safetext.Line(claims.Role)
}

func (r *tokenResponse) expiresAt() time.Time {
	return time.Now().Add(time.Duration(r.ExpiresIn) * time.Second)
}

func (r *tokenResponse) state() (*AuthState, error) {
	if r.AccessToken == "" {
		return nil, errors.New("the server gave no access token")
	}
	email, role := r.claims()
	state := NewAuthState()
	state.Set(r.AccessToken, r.expiresAt(), email, role)
	return state, nil
}

func (c *Client) post(ctx context.Context, path, bearer, csrf string, in, out any) error {
	body := []byte{}
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return errors.New("cannot write the request") // the reason could quote it
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return transport.Do(c.httpClient, req, out)
}

// fetchCSRF returns the token that every changing request under /api/v1/auth but
// refresh must have in a header. The same token comes in a cookie, which the jar
// sends back.
func (c *Client) fetchCSRF(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/auth/csrf-token", nil)
	if err != nil {
		return "", err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", safetext.Error(fmt.Errorf("cannot reach the server: %w", errors.Unwrap(err)))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", transport.NewStatusError(resp)
	}
	for _, cookie := range resp.Cookies() {
		if cookie.Secure && !strings.HasPrefix(c.baseURL, "https://") {
			// They never come back over http, so all that follows would fail
			return "", errors.New("this server accepts logins over https only. Set api.url (ARGUS_API_URL) " +
				"to the address that users open, its server.public_url")
		}
	}
	token := resp.Header.Get("X-CSRF-Token")
	if token == "" {
		return "", errors.New("the server gave no CSRF token. Is api.url the address of Argus?")
	}
	return token, nil
}

// postWithCSRF fetches a CSRF token and then sends the request.
func (c *Client) postWithCSRF(ctx context.Context, path, bearer string, in, out any) error {
	csrf, err := c.fetchCSRF(ctx)
	if err != nil {
		return err
	}
	return c.post(ctx, path, bearer, csrf, in, out)
}

// Login signs in with email and password. If it reports true, the user also needs a
// code: the state holds only the token for VerifyMFA.
func (c *Client) Login(ctx context.Context, email, password string) (*AuthState, bool, error) {
	if err := c.lock(ctx); err != nil {
		return nil, false, err
	}
	defer c.unlock()
	if c.closed {
		return nil, false, errClosed
	}
	var out tokenResponse
	in := map[string]string{"email": email, "password": password}
	if err := c.postWithCSRF(ctx, "/api/v1/auth/login", "", in, &out); err != nil {
		return nil, false, err
	}
	if out.MFARequired {
		state := NewAuthState()
		state.setMFAToken(out.MFAToken)
		return state, true, nil
	}
	c.open = true
	state, err := out.state()
	return state, false, err
}

// VerifyMFA completes a login with a code from the authenticator app, which has six
// digits, or a backup code.
func (c *Client) VerifyMFA(ctx context.Context, mfaToken, code string) (*AuthState, error) {
	if err := c.lock(ctx); err != nil {
		return nil, err
	}
	defer c.unlock()
	if c.closed {
		return nil, errClosed
	}
	code = strings.Join(strings.Fields(code), "")
	in := map[string]string{"mfa_token": mfaToken}
	if len(code) == 6 && strings.Trim(code, "0123456789") == "" {
		in["code"] = code
	} else {
		in["backup_code"] = code
	}
	var out tokenResponse
	if err := c.postWithCSRF(ctx, "/api/v1/auth/mfa/challenge", "", in, &out); err != nil {
		return nil, err
	}
	c.open = true
	return out.state()
}

// RefreshTokens replaces the access token in state. If the error is ErrSessionEnded,
// state is cleared. After any other the session goes on.
func (c *Client) RefreshTokens(ctx context.Context, state *AuthState) error {
	return c.Renew(ctx, state, state.Bearer())
}

// Renew is RefreshTokens after the server has refused the access token refused. It
// does nothing if state has another by now, as when several requests fail together.
func (c *Client) Renew(ctx context.Context, state *AuthState, refused string) error {
	if err := c.lock(ctx); err != nil {
		return err
	}
	defer c.unlock()
	switch state.Bearer() {
	case "": // signed out meanwhile
		return ErrSessionEnded
	case refused:
	default:
		return nil
	}

	var out tokenResponse
	err := c.post(ctx, "/api/v1/auth/refresh", "", "", nil, &out)
	var status *transport.StatusError
	if errors.As(err, &status) && (status.Status == http.StatusUnauthorized || status.Status == http.StatusForbidden) {
		c.open = false
		state.ClearOnLogout()
		return ErrSessionEnded
	}
	if err == nil && out.AccessToken == "" {
		err = errors.New("the server gave no access token")
	}
	if err != nil {
		return fmt.Errorf("cannot renew the session: %w", err)
	}
	email, role := out.claims()
	if !state.replace(refused, out.AccessToken, out.expiresAt(), email, role) {
		return ErrSessionEnded
	}
	return nil
}

// Logout ends the session on the server and clears state, whatever the server says.
// After an error the session may go on. Calling Logout again then tries again, for
// which the refresh cookie is enough.
func (c *Client) Logout(ctx context.Context, state *AuthState) error {
	if err := c.lock(ctx); err != nil {
		state.ClearOnLogout()
		return err
	}
	defer c.unlock()
	return c.logout(ctx, state)
}

// logout is Logout for whoever holds turn. The state is cleared before the next one
// has its turn, which could renew the session otherwise.
func (c *Client) logout(ctx context.Context, state *AuthState) error {
	defer state.ClearOnLogout()
	err := c.postWithCSRF(ctx, "/api/v1/auth/logout", state.Bearer(), nil, nil)
	if err == nil {
		c.open = false
	}
	return err
}

// Close ends the session, if there is one, for good. It waits for a login that is
// under way, whose session nobody would end otherwise.
func (c *Client) Close(ctx context.Context, state *AuthState) error {
	if err := c.lock(ctx); err != nil {
		state.ClearOnLogout()
		return errors.New("the server did not answer in time")
	}
	defer c.unlock()
	c.closed = true
	if !c.open {
		return nil
	}
	return c.logout(ctx, state)
}
