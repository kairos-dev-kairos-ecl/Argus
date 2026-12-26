package transport_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/cmd/argus/tui/transport"
)

func TestParseBaseURL(t *testing.T) {
	for raw, want := range map[string]string{
		"http://localhost:8080/":    "http://localhost:8080",
		" https://argus.example ":   "https://argus.example",
		"https://[2001:db8::1]:444": "https://[2001:db8::1]:444",
	} {
		got, err := transport.ParseBaseURL(raw)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, raw := range []string{"", "localhost:8080", "ftp://x", "http://", "https://user:secret@x", "https://x/argus", "https://x?a=b"} {
		_, err := transport.ParseBaseURL(raw)
		require.Error(t, err, raw)
		assert.NotContains(t, err.Error(), "secret")
	}
}

func TestUnencrypted(t *testing.T) {
	for url, want := range map[string]bool{
		"http://localhost:1": false, "http://LOCALHOST": false, "http://a.localhost": false, "http://127.0.0.5": false,
		"http://[::1]:1": false, "https://argus.example": false,
		"http://argus.example": true, "http://10.0.0.1": true, "http://localhost.example": true, "http://127.0.0.1.example": true,
	} {
		assert.Equal(t, want, transport.Unencrypted(url), url)
	}
}

func TestNewStatusError(t *testing.T) {
	answer := func(status int, body string, header ...string) string {
		resp := &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
		for i := 0; i < len(header); i += 2 {
			resp.Header.Set(header[i], header[i+1])
		}
		return transport.NewStatusError(resp).Error()
	}
	assert.Equal(t, "forbidden (403)", answer(403, `{"error":"forbidden"}`))
	assert.Equal(t, `\x1b[2J (400)`, answer(400, `{"error":"\u001b[2J"}`))
	assert.Equal(t, "the server answered 502 Bad Gateway", answer(502, "<html>\x1b"))
	assert.Equal(t, "rate limit exceeded (429), try again in 7 s", answer(429, `{"error":"rate limit exceeded"}`, "Retry-After", "7"))
	assert.Contains(t, answer(301, "", "Location", "https://argus.example/x?token=secret"), "https://argus.example.")
	assert.NotContains(t, answer(301, "", "Location", "https://argus.example/x?token=secret"), "secret")
}
