//go:build acceptance

// Package acceptance checks a new installation from the outside, the way the design of
// the security foundation says when it is done. It needs one without users:
//
//	eval "$(sh test/stack.sh up /tmp/argus-acceptance)"
//	export ARGUS_ACCEPTANCE_URL ARGUS_ACCEPTANCE_DIR ARGUS_ACCEPTANCE_QUERY_PASSWORD
//	go test -tags acceptance -count=1 -v ./tests/acceptance
//	sh test/stack.sh down /tmp/argus-acceptance
package acceptance

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	email    = "admin@example.com"
	password = "acceptance test password"
)

type object = map[string]any

// client is a browser, or with a key a program that sends signals.
type client struct {
	t      *testing.T
	http   http.Client
	csrf   string
	header http.Header
}

func newClient(t *testing.T) *client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	c := &client{t: t, http: http.Client{Jar: jar, Timeout: 30 * time.Second}, header: http.Header{}}
	resp, err := c.http.Get(address() + "/api/v1/auth/csrf-token")
	require.NoError(t, err)
	_ = resp.Body.Close()
	c.csrf = resp.Header.Get("X-CSRF-Token")
	require.NotEmpty(t, c.csrf)
	return c
}

func (c *client) with(t *testing.T, name, value string) *client {
	h := c.header.Clone()
	h.Set(name, value)
	return &client{t: t, http: c.http, csrf: c.csrf, header: h}
}

func (c *client) as(t *testing.T, token string) *client {
	return c.with(t, "Authorization", "Bearer "+token)
}

// call returns the status and the answer, if that is an object.
func (c *client) call(method, path string, body any) (int, object) {
	c.t.Helper()
	data, err := json.Marshal(body)
	require.NoError(c.t, err)
	req, err := http.NewRequest(method, address()+path, bytes.NewReader(data))
	require.NoError(c.t, err)
	req.Header = c.header.Clone()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", c.csrf)
	resp, err := c.http.Do(req)
	require.NoError(c.t, err)
	defer func() { _ = resp.Body.Close() }()
	data, err = io.ReadAll(resp.Body)
	require.NoError(c.t, err)
	var answer object
	_ = json.Unmarshal(data, &answer)
	return resp.StatusCode, answer
}

func (c *client) must(status int, method, path string, body any) object {
	c.t.Helper()
	got, answer := c.call(method, path, body)
	require.Equal(c.t, status, got, "%s %s: %v", method, path, answer["error"])
	return answer
}

func address() string { return os.Getenv("ARGUS_ACCEPTANCE_URL") }

// compose runs docker compose in the installation.
func compose(args ...string) (string, error) {
	cmd := exec.Command("docker", append([]string{"compose"}, args...)...)
	cmd.Dir = os.Getenv("ARGUS_ACCEPTANCE_DIR")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// code is what an authenticator app shows for the secret.
func code(t *testing.T, secret string) string {
	t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.TrimRight(secret, "="))
	require.NoError(t, err)
	mac := hmac.New(sha1.New, key)
	_ = binary.Write(mac, binary.BigEndian, time.Now().Unix()/30)
	sum := mac.Sum(nil)
	at := sum[len(sum)-1] & 15
	return fmt.Sprintf("%06d", binary.BigEndian.Uint32(sum[at:])&0x7fffffff%1_000_000)
}

// nextCode waits until the code is not the used one: each works once.
func nextCode(t *testing.T, secret, used string) string {
	t.Helper()
	for {
		if c := code(t, secret); c != used {
			return c
		}
		time.Sleep(time.Second)
	}
}

func signal(app string) object {
	return object{"signal_id": uuid.NewString(), "trace_id": "acceptance", "timestamp": time.Now().UTC().Format(time.RFC3339),
		"source": object{"app_id": app}, "layer": "L10_APPLICATION", "category": "acceptance.test", "severity": "INFO"}
}

// Each part builds on those before it.
func TestSecurity(t *testing.T) {
	if address() == "" || os.Getenv("ARGUS_ACCEPTANCE_DIR") == "" {
		t.Fatal("set ARGUS_ACCEPTANCE_URL and ARGUS_ACCEPTANCE_DIR, see the top of this file")
	}
	step := func(name string, test func(*testing.T)) {
		if !t.Run(name, test) {
			t.FailNow()
		}
	}
	browser := newClient(t)
	var token, mfaToken, secret, usedCode, keyA string
	credentials := object{"email": email, "password": password}

	step("setup, login, MFA and a signal, from an empty database", func(t *testing.T) {
		logs, err := compose("logs", "--no-log-prefix", "argus-server")
		require.NoError(t, err, logs)
		codes := regexp.MustCompile(`"setup_code":"([^"]+)"`).FindAllStringSubmatch(logs, -1)
		require.NotEmpty(t, codes, "no setup code: is this a new installation?")

		c := browser.with(t, "Accept", "application/json")
		answer := c.must(200, "POST", "/api/v1/auth/setup", object{"setup_code": codes[len(codes)-1][1],
			"email": email, "password": password, "display_name": "Admin", "instance_name": "Acceptance",
			"app_name": "App A", "app_id": "app-a"})
		keyA, _ = answer["api_key"].(string)
		require.NotEmpty(t, keyA)
		token = c.must(200, "POST", "/api/v1/auth/login", credentials)["access_token"].(string)

		secret = c.as(t, token).must(200, "POST", "/api/v1/auth/mfa/enroll", object{"password": password})["secret"].(string)
		usedCode = code(t, secret)
		c.as(t, token).must(200, "POST", "/api/v1/auth/mfa/verify", object{"code": usedCode})

		mfaToken, _ = c.must(202, "POST", "/api/v1/auth/login", credentials)["mfa_token"].(string)
		require.NotEmpty(t, mfaToken)
		usedCode = nextCode(t, secret, usedCode)
		token = c.must(200, "POST", "/api/v1/auth/mfa/challenge", object{"mfa_token": mfaToken, "code": usedCode})["access_token"].(string)

		sender := newClient(t).with(t, "X-Argus-API-Key", keyA)
		sender.must(201, "POST", "/v1/signals", signal("app-a"))
		require.Eventually(t, func() bool {
			signals, _ := c.as(t, token).must(200, "GET", "/v1/signals?app_id=app-a", nil)["signals"].([]any)
			return len(signals) == 1
		}, 20*time.Second, 500*time.Millisecond)
	})

	step("verify cannot replace an existing secret", func(t *testing.T) {
		c := browser.as(t, token)
		status, _ := c.call("POST", "/api/v1/auth/mfa/enroll", object{"password": password})
		assert.Equal(t, 409, status)
		status, _ = c.call("POST", "/api/v1/auth/mfa/verify", object{"code": code(t, secret), "secret": "JBSWY3DPEHPK3PXP"})
		assert.Equal(t, 409, status)
	})

	protected := []string{"GET /v1/signals?app_id=app-a", "GET /v1/schema/signals", "POST /v1/signals", "POST /api/v1/query",
		"GET /api/v1/overview", "GET /api/v1/rules", "POST /api/v1/rules", "GET /api/v1/alerts", "GET /api/v1/incidents",
		"GET /api/v1/users", "POST /api/v1/users", "GET /api/v1/apps", "POST /api/v1/apps", "GET /api/v1/audit",
		"GET /api/v1/api-keys", "POST /api/v1/api-keys", "GET /api/v1/auth/sessions", "POST /api/v1/auth/password",
		"POST /api/v1/auth/mfa/enroll", "POST /api/v1/auth/mfa/verify", "POST /api/v1/auth/mfa/disable",
		"GET /api/v1/traces/acceptance", "GET /api/v1/health/details"}
	refused := func(t *testing.T, c *client) {
		for _, route := range protected {
			method, path, _ := strings.Cut(route, " ")
			status, _ := c.call(method, path, object{})
			assert.Equal(t, 401, status, route)
		}
	}
	// TestRoutes_NothingIsOpenBeyondTheList walks all routes of the router
	step("nothing is open without a login", func(t *testing.T) { refused(t, newClient(t)) })
	step("the token after the password alone opens nothing", func(t *testing.T) {
		fresh, _ := browser.must(202, "POST", "/api/v1/auth/login", credentials)["mfa_token"].(string)
		require.NotEmpty(t, fresh)
		refused(t, newClient(t).as(t, fresh))
		// It is good only for the challenge
		usedCode = nextCode(t, secret, usedCode)
		browser.must(200, "POST", "/api/v1/auth/mfa/challenge", object{"mfa_token": fresh, "code": usedCode})
	})

	step("a key is for one app", func(t *testing.T) {
		admin := browser.as(t, token)
		admin.must(201, "POST", "/api/v1/apps", object{"name": "App B", "app_id": "app-b"})
		reader, _ := admin.must(201, "POST", "/api/v1/api-keys",
			object{"name": "reader", "app_id": "app-b", "scopes": []string{"signals:read"}})["key"].(string)
		require.NotEmpty(t, reader)

		status, _ := newClient(t).with(t, "X-Argus-API-Key", keyA).call("POST", "/v1/signals", signal("app-b"))
		assert.Equal(t, 403, status)
		status, _ = newClient(t).with(t, "X-Argus-API-Key", reader).call("POST", "/v1/signals", signal("app-b"))
		assert.Equal(t, 403, status, "the key may only read")
		answer := newClient(t).with(t, "X-Argus-API-Key", reader).must(200, "GET", "/v1/signals?app_id=app-a", nil)
		assert.Empty(t, answer["signals"], "it reads signals of another app")
	})

	step("the user of the SQL page can only read signals", func(t *testing.T) {
		run := func(sql string) (string, error) {
			return compose("exec", "-T", "-e", "SQL="+sql, "clickhouse", "sh", "-c",
				`clickhouse-client -u argus_query --password "`+os.Getenv("ARGUS_ACCEPTANCE_QUERY_PASSWORD")+`" -q "$SQL"`)
		}
		out, err := run("SELECT count() FROM signals")
		require.NoError(t, err, out)
		assert.Equal(t, "1", strings.TrimSpace(out))
		for _, sql := range []string{
			"SELECT * FROM system.users",
			"SELECT * FROM url('http://postgres:5432', CSV, 'a String')",
			"SELECT * FROM file('x.csv', CSV, 'a String')",
			"SELECT * FROM remote('127.0.0.1', system.one)",
			"INSERT INTO signals (signal_id) VALUES ('x')",
			"ALTER TABLE signals DELETE WHERE 1",
			"DROP TABLE signals",
			"CREATE TABLE x (a Int8) ENGINE = Memory",
			"SELECT 1 FROM signals SETTINGS max_memory_usage = 100000000000",
			"SELECT 1 FROM signals SETTINGS max_execution_time = 100000",
			"SET readonly = 0",
		} {
			out, err := run(sql)
			assert.Error(t, err, "%s: %s", sql, out)
			assert.Regexp(t, `ACCESS_DENIED|READONLY|SETTING_CONSTRAINT_VIOLATION`, out, sql)
		}
	})

	step("a revoked session loses the API and the stream within 30 seconds", func(t *testing.T) {
		other := newClient(t)
		half, _ := other.must(202, "POST", "/api/v1/auth/login", credentials)["mfa_token"].(string)
		usedCode = nextCode(t, secret, usedCode)
		otherToken, _ := other.must(200, "POST", "/api/v1/auth/mfa/challenge", object{"mfa_token": half, "code": usedCode})["access_token"].(string)
		require.NotEmpty(t, otherToken)

		stream, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(address(), "http")+"/v1/signals/stream",
			http.Header{"Authorization": {"Bearer " + otherToken}})
		require.NoError(t, err)
		defer func() { _ = stream.Close() }()
		_, message, err := stream.ReadMessage()
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"ready"}`, string(message))

		var id string
		_, data := sessions(t, otherToken)
		for _, s := range data {
			if s["is_current"] == true {
				id, _ = s["id"].(string)
			}
		}
		require.NotEmpty(t, id)
		status, _ := browser.as(t, token).call("DELETE", "/api/v1/auth/sessions/"+id, nil)
		require.Contains(t, []int{200, 204}, status)
		revoked := time.Now()

		require.NoError(t, stream.SetReadDeadline(revoked.Add(30*time.Second)))
		for err == nil {
			_, _, err = stream.ReadMessage()
		}
		var closed *websocket.CloseError
		assert.True(t, errors.As(err, &closed), "the stream is still open: %v", err)
		assert.Eventually(t, func() bool { status, _ := sessions(t, otherToken); return status == 401 },
			time.Until(revoked.Add(30*time.Second)), 500*time.Millisecond)
		status, _ = sessions(t, token)
		assert.Equal(t, 200, status, "the other session has ended too")
	})

	step("a forged X-Forwarded-For does not avoid the login limit", func(t *testing.T) {
		var got []int
		for i := range 6 {
			status, _ := browser.with(t, "X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i)).
				call("POST", "/api/v1/auth/login", object{"email": "nobody@example.com", "password": password})
			got = append(got, status)
		}
		assert.Equal(t, 429, got[5], "%v", got)
	})

	step("without PostgreSQL the server exits", func(t *testing.T) {
		out, err := compose("stop", "postgres")
		require.NoError(t, err, out)
		defer func() {
			out, err := compose("up", "-d", "--wait")
			assert.NoError(t, err, out)
		}()
		began := time.Now()
		out, err = compose("run", "--rm", "--no-deps", "-T", "-e", "ARGUS_DATABASE_POSTGRES_RETRY_FOR=2s", "argus-server")
		var exit *exec.ExitError
		require.True(t, errors.As(err, &exit), "it did not fail: %v", err)
		assert.Equal(t, 1, exit.ExitCode(), out)
		assert.Less(t, time.Since(began), time.Minute)
		assert.NotContains(t, out, "HTTP server listening")
	})
}

func sessions(t *testing.T, token string) (int, []object) {
	t.Helper()
	req, err := http.NewRequest("GET", address()+"/api/v1/auth/sessions", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var list []object
	if json.Unmarshal(data, &list) != nil {
		var wrapped struct{ Sessions []object }
		_ = json.Unmarshal(data, &wrapped)
		list = wrapped.Sessions
	}
	return resp.StatusCode, list
}
