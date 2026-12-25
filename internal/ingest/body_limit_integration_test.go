//go:build integration

package ingest

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/argusxdr/argus/internal/server"
)

// countingReader hides its size, so that the request has no Content-Length.
type countingReader struct {
	r    io.Reader
	read int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += n
	return n, err
}

// Every route for accounts, rules, apps or keys refuses a large body, those added later too.
func TestRoutes_RefuseALargeBody(t *testing.T) {
	e := newMFAEnv(t)
	access, _ := e.signIn()
	routes := server.New(server.Config{})
	NewQueryHandler(nil, nil, nil).RegisterRoutes(routes)

	// These read no body
	ignored := map[string]bool{"/api/v1/auth/refresh": true, "/api/v1/auth/logout": true, "/api/v1/rules/test": true}
	const limit = 64 << 10
	huge := `{"email":"` + strings.Repeat("a", 10<<20)
	checked := 0
	for _, r := range routes.Routes() {
		if (r.Method != "POST" && r.Method != "PUT" && r.Method != "PATCH") || !(strings.HasPrefix(r.Pattern, "/api/v1/auth/") ||
			strings.HasPrefix(r.Pattern, "/api/v1/invite/") || strings.HasPrefix(r.Pattern, "/api/v1/users") ||
			strings.HasPrefix(r.Pattern, "/api/v1/rules") || strings.HasPrefix(r.Pattern, "/api/v1/apps") ||
			strings.HasPrefix(r.Pattern, "/api/v1/api-keys")) {
			continue
		}
		checked++
		path := strings.NewReplacer("{token}", "x", "{id}", uuid.NewString()).Replace(r.Pattern)
		t.Run(r.Method+" "+r.Pattern, func(t *testing.T) {
			w := e.send(r.Method, path, access, huge)
			assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, "with a Content-Length")
			assert.JSONEq(t, `{"error":"request body too large"}`, w.Body.String())

			body := &countingReader{r: strings.NewReader(huge)}
			w = e.sendBody(r.Method, path, access, body)
			assert.LessOrEqual(t, body.read, limit+1, "it goes on reading")
			if ignored[r.Pattern] {
				assert.Zero(t, body.read)
			} else {
				assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, "without a Content-Length")
			}
			if r.Pattern == "/api/v1/auth/logout" {
				access, _ = e.signIn() // that has ended the session
			}

			full := `{"email":"` + strings.Repeat("a", limit-len(`{"email":""}`)) + `"}`
			assert.NotEqual(t, http.StatusRequestEntityTooLarge, e.send(r.Method, path, access, full).Code, "a body of 64 KB")
			if r.Pattern == "/api/v1/auth/logout" {
				access, _ = e.signIn()
			}

			// The rule editor shows what is wrong
			if strings.HasPrefix(r.Pattern, "/api/v1/rules") && !ignored[r.Pattern] {
				w = e.send(r.Method, path, access, `{"name":`)
				assert.Equal(t, http.StatusBadRequest, w.Code)
				assert.JSONEq(t, `{"error":"invalid JSON: unexpected EOF"}`, w.Body.String())
			}
		})
	}
	assert.Equal(t, 20, checked)
}
