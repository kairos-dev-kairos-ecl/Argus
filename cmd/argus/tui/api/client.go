package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/argusxdr/argus/cmd/argus/tui/auth"
	"github.com/argusxdr/argus/cmd/argus/tui/transport"
)

// ErrUnauthenticated is returned if the session has ended. The auth state is then
// cleared, and the caller should route back to login.
var ErrUnauthenticated = errors.New("your session has ended, sign in again")

// Client is an HTTP client for the Argus backend that sends the access token and
// renews it when it has expired. All text in what it returns is safe to show, also
// in errors.
type Client struct {
	baseURL    string
	httpClient *http.Client
	state      *auth.AuthState
	authClient *auth.Client
	timing     streamTiming
}

// NewClient creates an API client.
func NewClient(baseURL string, state *auth.AuthState, authClient *auth.Client) *Client {
	return &Client{
		baseURL:    baseURL,
		httpClient: transport.NewHTTPClient(nil),
		state:      state,
		authClient: authClient,
		timing:     defaultStreamTiming,
	}
}

// Get performs a GET request. The response body is JSON-decoded into out if
// out is non-nil.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, nil, out)
}

// Post performs a POST request with body serialized as JSON.
func (c *Client) Post(ctx context.Context, path string, body any, out any) error {
	return c.do(ctx, http.MethodPost, path, body, out)
}

// Put performs a PUT request with body serialized as JSON.
func (c *Client) Put(ctx context.Context, path string, body any, out any) error {
	return c.do(ctx, http.MethodPut, path, body, out)
}

// Delete performs a DELETE request.
func (c *Client) Delete(ctx context.Context, path string) error {
	return c.do(ctx, http.MethodDelete, path, nil, nil)
}

// do sends the request, and once more with a new access token if the server refuses
// the first. The user is signed out only if the server says that the session has
// ended, not if the refresh fails for another reason.
func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	used := c.state.Bearer()
	err := c.send(ctx, method, path, used, body, out)
	if !refused(err) {
		return err
	}
	switch err := c.authClient.Renew(ctx, c.state, used); {
	case errors.Is(err, auth.ErrSessionEnded):
		return ErrUnauthenticated
	case err != nil:
		return err
	}
	if err = c.send(ctx, method, path, c.state.Bearer(), body, out); refused(err) {
		c.state.ClearOnLogout()
		return ErrUnauthenticated
	}
	return err
}

func refused(err error) bool {
	var status *transport.StatusError
	return errors.As(err, &status) && status.Status == http.StatusUnauthorized
}

func (c *Client) send(ctx context.Context, method, path, bearer string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("cannot write the request: %w", err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// SECURITY CONSTRAINT 1: token goes in Authorization header, NEVER in URL query params.
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return transport.Do(c.httpClient, req, out)
}
