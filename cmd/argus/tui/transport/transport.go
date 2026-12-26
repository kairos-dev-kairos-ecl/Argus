// Package transport has what every connection to the Argus server has in common:
// its address, the HTTP client, and how answers and errors are read.
package transport

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/argusxdr/argus/cmd/argus/tui/safetext"
)

// Timeout limits a request.
const Timeout = 10 * time.Second

const maxAnswer = 64 << 20

// ParseBaseURL checks the setting api.url and returns it without a slash at the end.
// The error does not contain the value, which could have a password in it.
func ParseBaseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("must be a scheme and a host, such as https://argus.example.com")
	}
	return u.Scheme + "://" + u.Host, nil
}

// Unencrypted reports whether others on the network can read what is sent to
// baseURL: it is not https, and not on this machine.
func Unencrypted(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return true
	}
	if u.Scheme == "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	ip := net.ParseIP(host)
	return host != "localhost" && !strings.HasSuffix(host, ".localhost") && (ip == nil || !ip.IsLoopback())
}

// Host returns the host of baseURL, to show it.
func Host(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	return safetext.Line(u.Host)
}

// NewHTTPClient returns a client that follows no redirects: a password or a token
// must not go to an address that the user has not chosen. jar may be nil.
func NewHTTPClient(jar http.CookieJar) *http.Client {
	return &http.Client{
		Timeout:       Timeout,
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// StatusError is an answer that is not a success. Its text is safe to show.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string { return e.Message }

// NewStatusError reads the answer {"error": "..."} of the server. Other bodies are
// not from Argus, but perhaps from a proxy, and are left out.
func NewStatusError(resp *http.Response) *StatusError {
	e := &StatusError{Status: resp.StatusCode}
	var body struct {
		Error string `json:"error"`
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = json.Unmarshal(data, &body)
	switch status := fmt.Sprintf("%d %s", e.Status, http.StatusText(e.Status)); {
	case e.Status >= 300 && e.Status < 400:
		e.Message = "the server redirects to another address"
		if to, err := resp.Location(); err == nil {
			e.Message += ", " + safetext.Line(to.Scheme+"://"+to.Host)
		}
		e.Message += ". Set api.url (ARGUS_API_URL) to the address where Argus is"
	case body.Error == "":
		e.Message = "the server answered " + status
	default:
		message := []rune(safetext.Line(body.Error))
		e.Message = fmt.Sprintf("%s (%d)", string(message[:min(len(message), 500)]), e.Status)
	}
	if after := resp.Header.Get("Retry-After"); after != "" {
		if d, err := time.ParseDuration(after + "s"); err == nil && d > 0 {
			e.Message += fmt.Sprintf(", try again in %d s", int(d.Seconds()))
		}
	}
	return e
}

// Do sends a request and decodes the answer into out, if it is not nil, with safe
// text only. The error is a *StatusError if the server did not answer with success.
func Do(client *http.Client, req *http.Request, out any) error {
	resp, err := client.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return safetext.Error(fmt.Errorf("cannot reach the server: %w", err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return NewStatusError(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return safetext.Error(fmt.Errorf("cannot read the answer: %w", err))
	}
	if len(data) > maxAnswer {
		return errors.New("the answer of the server is too large")
	}
	// Not the reason: it can quote the answer, which can have a token in it
	if json.Unmarshal(data, out) != nil {
		return errors.New("the server gave an unexpected answer. Is api.url the address of Argus?")
	}
	safetext.Clean(out)
	return nil
}
