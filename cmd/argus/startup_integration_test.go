//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tuiauth "github.com/argusxdr/argus/cmd/argus/tui/auth"
	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/testdb"
)

// startLimit is how long a server may take to listen or to give up. It is more than
// the server waits for Postgres.
const startLimit = 2 * time.Minute

// server is a running argus api.
type server struct {
	addr    string
	metrics string // address of the metrics listener
	output  *logBuffer
	exited  chan struct{}
	cmd     *exec.Cmd

	program string
	home    string
	env     map[string]string
	args    []string
}

// logBuffer can be read while a program writes to it.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startServer runs the program with nothing from the environment that configures
// it but env. It has no ClickHouse and no Redis, which are not required. Without
// args it runs argus api.
func startServer(t *testing.T, program string, env map[string]string, args ...string) *server {
	t.Helper()
	s := newServer(t, program, env, args...)
	s.start(t)
	return s
}

func newServer(t *testing.T, program string, env map[string]string, args ...string) *server {
	t.Helper()
	if len(args) == 0 {
		args = []string{"api"}
	}
	return &server{addr: freePort(t), metrics: freePort(t), output: &logBuffer{},
		program: program, home: t.TempDir(), env: env, args: args}
}

func (s *server) start(t *testing.T) {
	t.Helper()
	cmd, exited := exec.Command(s.program, s.args...), make(chan struct{})
	cmd.Dir = s.home
	cmd.Stdout, cmd.Stderr = s.output, s.output
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "ARGUS_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "HOME="+s.home, "USERPROFILE="+s.home,
		"ARGUS_SERVER_HTTP_ADDR="+s.addr,
		"ARGUS_SERVER_METRICS_ADDR="+s.metrics,
		"ARGUS_DATABASE_CLICKHOUSE_DSN=127.0.0.1:1",
		"ARGUS_REDIS_ADDR=127.0.0.1:1",
		// Long, as a busy machine needs. Tests without Postgres shorten it
		"ARGUS_DATABASE_POSTGRES_RETRY_FOR=1m",
		// Never the real service
		"ARGUS_AUTH_BREACH_CHECK_URL=http://127.0.0.1:1/")
	for k, v := range s.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	require.NoError(t, cmd.Start())
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	s.cmd, s.exited = cmd, exited
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
}

// startAgain starts a server that has exited again, on other ports, if it exited
// because another program had taken one of its ports.
func (s *server) startAgain(t *testing.T) bool {
	t.Helper()
	output := s.output.String()
	if !strings.Contains(output, "failed to bind "+s.addr+": ") &&
		!strings.Contains(output, "server.metrics.addr: listen tcp "+s.metrics+": ") {
		return false
	}
	t.Logf("%s or %s was taken by another program", s.addr, s.metrics)
	old := s.addr
	s.addr, s.metrics = freePort(t), freePort(t)
	for i, arg := range s.args {
		if arg == old {
			s.args[i] = s.addr
		}
	}
	s.start(t)
	return true
}

func (s *server) stop() {
	_ = s.cmd.Process.Kill()
	<-s.exited
}

func (s *server) listening() bool {
	conn, err := net.DialTimeout("tcp", s.addr, 100*time.Millisecond)
	if err == nil {
		_ = conn.Close()
	}
	return err == nil
}

// waitUntilListening waits until this server, not another on its port, listens.
func (s *server) waitUntilListening(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(startLimit)
	for !strings.Contains(s.output.String(), "HTTP server listening") || !s.listening() {
		select {
		case <-s.exited:
			if s.startAgain(t) {
				continue
			}
			t.Fatalf("the server exited: %s", s.output)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			s.stop()
			t.Fatalf("the server does not listen: %s", s.output)
		}
	}
}

// setupCode returns the code from the log, which must be on a line with address.
func (s *server) setupCode(t *testing.T, address string) (code string) {
	t.Helper()
	require.Eventually(t, func() bool {
		for line := range strings.Lines(s.output.String()) {
			var entry struct {
				Address string
				Code    string `json:"setup_code"`
			}
			if json.Unmarshal([]byte(line), &entry) == nil && entry.Code != "" {
				assert.Equal(t, address, entry.Address)
				code = entry.Code
			}
		}
		return code != ""
	}, time.Minute, 10*time.Millisecond, "no code in the log")
	return code
}

// requireRefusesToStart waits for the server to fail, watching its port, and
// returns what it printed.
func (s *server) requireRefusesToStart(t *testing.T) string {
	t.Helper()
	deadline := time.After(startLimit)
	for {
		select {
		case <-s.exited:
			if s.startAgain(t) {
				continue
			}
			assert.NotZero(t, s.cmd.ProcessState.ExitCode())
			return s.output.String()
		case <-deadline:
			t.Fatal("the server still runs")
		default:
			require.False(t, s.listening(), "the port was opened")
		}
	}
}

// proxy passes connections on to Postgres until it is cut or frozen.
type proxy struct {
	target string
	addr   string
	mu     sync.Mutex
	thawed *sync.Cond
	ln     net.Listener
	conns  []*proxied
	frozen bool // for new connections
}

type proxied struct {
	in, out net.Conn
	frozen  bool
}

func (p *proxy) open(t *testing.T) {
	t.Helper()
	listen := p.addr
	if listen == "" {
		listen = freePort(t) // nobody takes it while the proxy is cut
	}
	ln, err := net.Listen("tcp", listen)
	require.NoError(t, err)
	p.mu.Lock()
	p.thawed = sync.NewCond(&p.mu)
	p.ln, p.addr = ln, ln.Addr().String()
	p.mu.Unlock()
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", p.target)
			if err != nil {
				_ = in.Close()
				continue
			}
			p.mu.Lock()
			c := &proxied{in: in, out: out, frozen: p.frozen}
			if p.ln == ln {
				p.conns = append(p.conns, c)
			} else { // cut in the meantime
				_, _ = in.Close(), out.Close()
			}
			p.mu.Unlock()
			go p.pass(c, in, out)
			go p.pass(c, out, in)
		}
	}()
}

func (p *proxy) pass(c *proxied, from, to net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := from.Read(buf)
		p.mu.Lock()
		for c.frozen {
			p.thawed.Wait()
		}
		p.mu.Unlock()
		if n > 0 {
			if _, err := to.Write(buf[:n]); err != nil {
				_ = from.Close()
				return
			}
		}
		if err != nil {
			_ = to.Close()
			return
		}
	}
}

// freeze stops all traffic, but accepts and keeps connections, as a server that
// hangs does.
func (p *proxy) freeze() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frozen = true
	for _, c := range p.conns {
		c.frozen = true
	}
}

// thaw lets new connections work again, and the old ones too if old is set.
func (p *proxy) thaw(old bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frozen = false
	if old {
		for _, c := range p.conns {
			c.frozen = false
		}
		p.thawed.Broadcast()
	}
}

func (p *proxy) cut() {
	p.thaw(true)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ln != nil {
		_ = p.ln.Close()
	}
	p.ln = nil
	for _, c := range p.conns {
		_, _ = c.in.Close(), c.out.Close()
	}
	p.conns = nil
}

func TestServer(t *testing.T) {
	program := buildProgram(t)

	t.Run("without Postgres", func(t *testing.T) {
		t.Parallel()
		began := time.Now()
		s := startServer(t, program, map[string]string{
			"ARGUS_DATABASE_POSTGRES_DSN":       "postgres://argus:hunter2@127.0.0.1:1/argus",
			"ARGUS_DATABASE_POSTGRES_RETRY_FOR": "3s"})
		output := s.requireRefusesToStart(t)
		assert.Contains(t, output, "failed to ping postgres")
		assert.NotContains(t, output, "hunter2")
		assert.GreaterOrEqual(t, time.Since(began), 3*time.Second, "it did not try again")
	})
	t.Run("waits for Postgres", func(t *testing.T) {
		t.Parallel()
		dsn, p := throughProxy(t)
		p.cut()
		s := startServer(t, program, map[string]string{
			"ARGUS_DATABASE_POSTGRES_DSN": dsn, "ARGUS_DATABASE_POSTGRES_RETRY_FOR": "1m"})
		time.Sleep(2 * time.Second)
		assert.False(t, s.listening())
		p.open(t)
		s.waitUntilListening(t)
	})
	t.Run("without a usable data directory", func(t *testing.T) {
		t.Parallel()
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		output := startServer(t, program, map[string]string{
			"ARGUS_DATABASE_POSTGRES_DSN": testdb.Postgres(t), "ARGUS_SERVER_DATA_DIR": file}).requireRefusesToStart(t)
		assert.Contains(t, output, "token signing key")
	})
	t.Run("without its secrets file", func(t *testing.T) {
		t.Parallel()
		output := startServer(t, program, map[string]string{
			"ARGUS_DATABASE_POSTGRES_DSN": testdb.Postgres(t), "ARGUS_SECRETS_FILE": "missing.key"}).requireRefusesToStart(t)
		assert.Contains(t, output, "missing.key")
	})
	t.Run("with durations that make no sense", func(t *testing.T) {
		t.Parallel()
		for name, value := range map[string]string{
			"ARGUS_AUTH_SESSION_IDLE_TIMEOUT": "often", "ARGUS_AUTH_SESSION_MAX_LIFETIME": "1h",
			"ARGUS_DATABASE_POSTGRES_RETRY_FOR": "60"} {
			output := startServer(t, program, map[string]string{
				"ARGUS_DATABASE_POSTGRES_DSN": "postgres://127.0.0.1:1/argus", name: value}).requireRefusesToStart(t)
			setting := strings.ToLower(strings.NewReplacer("ARGUS_", "", "_", ".").Replace(name))
			assert.Contains(t, strings.ReplaceAll(output, "_", "."), setting+" must be")
		}
	})
	t.Run("restarts", func(t *testing.T) {
		t.Parallel()
		dsn := testdb.Postgres(t)
		env := map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": dsn, "ARGUS_SERVER_DATA_DIR": t.TempDir()}
		s := startServer(t, program, env)
		s.waitUntilListening(t)
		user := signIn(t, s, dsn)
		s.stop()
		for _, file := range []string{"jwt_private_key.pem", "mfa_encryption.key"} {
			content, err := os.ReadFile(filepath.Join(env["ARGUS_SERVER_DATA_DIR"], file))
			require.NoError(t, err)
			assert.Regexp(t, `"level":"warn".*created a new key.*`+file, s.output.String())
			assert.NotContains(t, s.output.String(), string(content[:40]))
		}

		s = startServer(t, program, env)
		s.waitUntilListening(t)
		user.server = s
		assert.Equal(t, http.StatusOK, user.sessions(), "the login from before the restart")
		s.stop()
		assert.NotContains(t, s.output.String(), "created a new key")

		// As a migration that failed halfway leaves it
		conn, err := pgx.Connect(context.Background(), dsn)
		require.NoError(t, err)
		_, err = conn.Exec(context.Background(), "UPDATE schema_migrations SET dirty = true")
		require.NoError(t, err)
		require.NoError(t, conn.Close(context.Background()))
		output := startServer(t, program, env).requireRefusesToStart(t)
		assert.Contains(t, output, "failed to run migrations")
	})
	t.Run("Postgres goes away and comes back", func(t *testing.T) {
		t.Parallel()
		dsn, p := throughProxy(t)
		s := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": dsn})
		s.waitUntilListening(t)
		user := signIn(t, s, dsn)

		p.cut()
		assert.Equal(t, http.StatusServiceUnavailable, user.sessions())
		p.open(t)
		assert.Eventually(t, func() bool { return user.sessions() == http.StatusOK }, 30*time.Second, 200*time.Millisecond)
	})
	for name, old := range map[string]bool{
		"Postgres hangs": true, "Postgres hangs and only new connections work again": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dsn, p := throughProxy(t)
			s := startServer(t, program, map[string]string{
				"ARGUS_DATABASE_POSTGRES_DSN": dsn, "ARGUS_SERVER_TRUSTED_PROXIES": "127.0.0.1"})
			s.waitUntilListening(t)
			user := signIn(t, s, dsn)
			user.from = someAddress // or the rate limits would answer
			// The server now knows the session, so requests get as far as the handlers
			require.Equal(t, http.StatusOK, user.sessions())

			p.freeze()
			// More than the pool has connections
			var wg sync.WaitGroup
			for range 25 {
				for name, send := range map[string]func() int{
					"refresh": user.refresh, "sessions": user.sessions, "login": func() int { return user.login(nil) },
					"rules": user.get("/api/v1/rules"), "alerts": user.get("/api/v1/alerts"),
					"incident": user.get("/api/v1/incidents/7f1c1b52-7f43-4a6e-9d43-0c1f6f0b7a10"),
					"apps":     user.get("/api/v1/apps"),
					"acknowledge": func() int {
						return user.call("POST", "/api/v1/alerts/7f1c1b52-7f43-4a6e-9d43-0c1f6f0b7a10/acknowledge", "", nil)
					}} {
					wg.Go(func() {
						began := time.Now()
						assert.Equal(t, http.StatusServiceUnavailable, send(), name)
						assert.Less(t, time.Since(began), 8*time.Second, name)
					})
				}
			}
			wg.Wait()

			p.thaw(old)
			began := time.Now()
			assert.Eventually(t, func() bool { return user.refresh() == http.StatusOK }, 30*time.Second, 200*time.Millisecond)
			assert.Equal(t, http.StatusOK, user.login(nil))
			t.Logf("works again after %v", time.Since(began))
		})
	}
	t.Run("terminal UI", func(t *testing.T) {
		t.Parallel()
		dsn := testdb.Postgres(t)
		s := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": dsn})
		s.waitUntilListening(t)
		signIn(t, s, dsn)
		client := tuiauth.NewClient("http://" + s.addr)
		state, _, err := client.Login(context.Background(), testEmail, testPassword)
		require.NoError(t, err)
		before := state.Bearer()
		require.NotEmpty(t, before)
		require.NoError(t, client.RefreshTokens(context.Background(), state))
		assert.NotEqual(t, before, state.Bearer())
	})
	t.Run("sign out without an access token", func(t *testing.T) {
		t.Parallel()
		dsn := testdb.Postgres(t)
		s := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": dsn})
		s.waitUntilListening(t)
		user := signIn(t, s, dsn)
		access := user.token
		user.token = ""

		csrf := user.csrf
		user.csrf = ""
		assert.Equal(t, http.StatusForbidden, user.logout(), "without the CSRF token")
		user.csrf = csrf
		require.Equal(t, http.StatusOK, user.refresh())

		assert.Equal(t, http.StatusOK, user.logout())
		assert.Equal(t, http.StatusUnauthorized, user.refresh())
		user.token = access
		assert.Equal(t, http.StatusUnauthorized, user.sessions(), "the session goes on")
	})
	t.Run("rate limits without Redis", func(t *testing.T) {
		t.Parallel()
		s := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": testdb.Postgres(t)})
		s.waitUntilListening(t)
		jar, err := cookiejar.New(nil)
		require.NoError(t, err)
		b := &browser{server: s, client: http.Client{Jar: jar, Timeout: 15 * time.Second}, from: someAddress}
		b.fetchCSRF(t)
		for i := range 5 {
			assert.Equal(t, http.StatusUnauthorized, b.login(nil), "login %d", i+1)
		}
		assert.Equal(t, http.StatusTooManyRequests, b.login(nil), "forged addresses dodge the limit")
		for i := range 31 {
			jar.SetCookies(&url.URL{Scheme: "http", Host: s.addr},
				[]*http.Cookie{{Name: "refresh_token", Value: fmt.Sprint(i)}})
			want := http.StatusUnauthorized
			if i == 30 {
				want = http.StatusTooManyRequests
			}
			assert.Equal(t, want, b.refresh(), "refresh %d", i+1)
		}
		s.stop()
		assert.Regexp(t, `"level":"warn".*forwarding header.*server.trusted_proxies`, s.output.String())
		assert.Equal(t, 1, strings.Count(s.output.String(), "forwarding header"))
	})
	t.Run("Redis hangs", func(t *testing.T) {
		t.Parallel()
		p := &proxy{target: miniredis.RunT(t).Addr()}
		p.open(t)
		t.Cleanup(p.cut)
		s := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": testdb.Postgres(t),
			"ARGUS_REDIS_ADDR": p.addr})
		s.waitUntilListening(t)
		jar, err := cookiejar.New(nil)
		require.NoError(t, err)
		b := &browser{server: s, client: http.Client{Jar: jar, Timeout: 15 * time.Second}}
		b.fetchCSRF(t)
		for range 3 {
			require.Equal(t, http.StatusUnauthorized, b.login(nil))
		}
		p.freeze()
		for range 2 {
			began := time.Now()
			status, _, body := s.send(t, "GET", "/health", "")
			assert.Equal(t, http.StatusOK, status)
			assert.JSONEq(t, `{"status":"degraded"}`, body)
			assert.Less(t, time.Since(began), 3*time.Second)
		}
		for i, want := range []int{401, 401, 429} {
			began := time.Now()
			assert.Equal(t, want, b.login(nil), "login %d", i+4)
			assert.Less(t, time.Since(began), 3*time.Second)
		}
	})
	for name, publicURL := range map[string]bool{"behind a TLS proxy": true, "behind a TLS proxy, public_url unset": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var s *server
			front := httptest.NewTLSServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(&url.URL{Scheme: "http", Host: s.addr})
				r.Out.Header["X-Forwarded-For"] = r.In.Header["X-Forwarded-For"]
				r.SetXForwarded()
			}})
			t.Cleanup(front.Close)
			dsn := testdb.Postgres(t)
			env := map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": dsn, "ARGUS_SERVER_TRUSTED_PROXIES": "10.1.0.0/16, 127.0.0.1"}
			if publicURL {
				env["ARGUS_SERVER_PUBLIC_URL"] = front.URL
			}
			s = startServer(t, program, env)
			s.waitUntilListening(t)

			jar, err := cookiejar.New(nil)
			require.NoError(t, err)
			client := front.Client()
			client.Jar = jar
			resp, err := client.Get(front.URL + "/api/v1/auth/csrf-token")
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			csrf := resp.Cookies()
			require.Len(t, csrf, 1)
			assert.Equal(t, publicURL, csrf[0].Secure, "CSRF cookie")
			assert.Equal(t, csrf[0].Value, resp.Header.Get("X-CSRF-Token"))

			createUser(t, dsn)
			req, err := http.NewRequest("POST", front.URL+"/api/v1/auth/login",
				strings.NewReader(`{"email":"`+testEmail+`","password":"`+testPassword+`"}`))
			require.NoError(t, err)
			req.Header.Set("X-CSRF-Token", csrf[0].Value)
			req.Header.Set("X-Forwarded-For", "192.0.2.66, 203.0.113.7, 10.1.2.3")
			resp, err = client.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Len(t, resp.Cookies(), 1)
			got := resp.Cookies()[0]
			assert.True(t, got.HttpOnly)
			assert.Equal(t, http.SameSiteLaxMode, got.SameSite)
			assert.Equal(t, "/", got.Path)
			assert.Empty(t, got.Domain)
			assert.Equal(t, publicURL, got.Secure)
			assert.Equal(t, map[bool]string{true: "__Host-refresh_token", false: "refresh_token"}[publicURL], got.Name)

			resp, err = client.Post(front.URL+"/api/v1/auth/refresh", "", nil)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			assert.Equal(t, http.StatusOK, resp.StatusCode)

			conn, err := pgx.Connect(context.Background(), dsn)
			require.NoError(t, err)
			defer func() { _ = conn.Close(context.Background()) }()
			for _, query := range []string{"SELECT host(ip_address) FROM sessions",
				"SELECT COALESCE(host(ip_address), '') FROM audit_log WHERE action = 'login'"} {
				var ip string
				require.NoError(t, conn.QueryRow(context.Background(), query).Scan(&ip))
				assert.Equal(t, "203.0.113.7", ip, query)
			}

			s.stop()
			assert.Equal(t, !publicURL, strings.Contains(s.output.String(), "server.public_url"), s.output)
			assert.NotContains(t, s.output.String(), "forwarding header")
			assert.Regexp(t, `"level":"warn".*server.trusted_proxies.*"ranges":\["10.1.0.0/16"\]`, s.output.String())
		})
	}
	t.Run("with addresses that make no sense", func(t *testing.T) {
		t.Parallel()
		for value, name := range map[string]string{
			"10.0.0.0/33": "ARGUS_SERVER_TRUSTED_PROXIES", "proxy.example": "ARGUS_SERVER_TRUSTED_PROXIES",
			"0.0.0.0/0": "ARGUS_SERVER_TRUSTED_PROXIES", "argus.example.com": "ARGUS_SERVER_PUBLIC_URL",
			"https://u:hunter2@argus.example.com": "ARGUS_SERVER_PUBLIC_URL"} {
			output := startServer(t, program, map[string]string{
				"ARGUS_DATABASE_POSTGRES_DSN": "postgres://127.0.0.1:1/argus", name: value}).requireRefusesToStart(t)
			setting := map[bool]string{true: "server.public_url", false: "server.trusted_proxies"}[name == "ARGUS_SERVER_PUBLIC_URL"]
			assert.Contains(t, output, "Error: "+setting, value)
			assert.NotContains(t, output, "hunter2")
		}
	})
	t.Run("without a login", func(t *testing.T) {
		t.Parallel()
		dsn := testdb.Postgres(t)
		s := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": dsn})
		s.waitUntilListening(t)
		for route, want := range map[string]int{
			"GET /v1/signals?app_id=a": 401, "GET /v1/schema/signals": 401, "POST /v1/signals": 401,
			"GET /api/v1/health/details": 401, "GET /api/v1/rules": 401,
			"GET /metrics": 404, "GET /metrics/ingest": 404, "GET /api/v1/unknown": 404, "GET /v1/unknown": 404,
			"GET /debug/pprof/": 404, "POST /": 404,
		} {
			method, path, _ := strings.Cut(route, " ")
			status, header, body := s.send(t, method, path, "")
			assert.Equal(t, want, status, "%s: %s", route, body)
			assert.Equal(t, "no-store", header.Get("Cache-Control"), route)
			assert.Equal(t, "nosniff", header.Get("X-Content-Type-Options"), route)
			assert.Contains(t, header.Get("Content-Security-Policy"), "frame-ancestors 'none'", route)
			assert.Empty(t, header.Get("Strict-Transport-Security"), route)
		}
		status, _, body := s.send(t, "GET", "/health", "")
		assert.Equal(t, http.StatusOK, status)
		assert.JSONEq(t, `{"status":"degraded"}`, body)

		user := signIn(t, s, dsn)
		var details struct {
			Status     string
			Components map[string]struct{ Status string }
		}
		require.Equal(t, http.StatusOK, user.call("GET", "/api/v1/health/details", "", &details))
		assert.Equal(t, "degraded", details.Status)
		assert.Equal(t, "healthy", details.Components["postgres"].Status)
		assert.Equal(t, "unhealthy", details.Components["clickhouse"].Status)

		for _, path := range []string{"/metrics", "/metrics/ingest"} {
			resp, err := http.Get("http://" + s.metrics + path)
			require.NoError(t, err)
			text, err := io.ReadAll(resp.Body)
			require.NoError(t, errors.Join(err, resp.Body.Close()))
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Contains(t, string(text), "argus_", path)
			assert.Equal(t, path == "/metrics", strings.Contains(string(text), "argus_stream_log_lines_dropped_total 0"), path)
		}
	})
	t.Run("first-run setup", func(t *testing.T) {
		t.Parallel()
		env := map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": testdb.Postgres(t),
			"ARGUS_DATABASE_CLICKHOUSE_DSN": testdb.ClickHouse(t)}
		s := startServer(t, program, env)
		s.waitUntilListening(t)
		old := s.setupCode(t, "http://"+s.addr+"/setup")
		s.stop()
		s = startServer(t, program, env)
		s.waitUntilListening(t)
		code := s.setupCode(t, "http://"+s.addr+"/setup")
		assert.NotEqual(t, old, code, "after a restart")

		jar, err := cookiejar.New(nil)
		require.NoError(t, err)
		b := &browser{server: s, client: http.Client{Jar: jar, Timeout: 15 * time.Second}}
		b.fetchCSRF(t)
		setup := func(code string, answer any) int {
			return b.call("POST", "/api/v1/auth/setup", `{"setup_code":"`+code+`","email":"`+testEmail+`","password":"`+testPassword+
				`","display_name":"Admin","instance_name":"Test","app_name":"My app","app_id":"my-app"}`, answer)
		}
		assert.Equal(t, http.StatusBadRequest, b.call("POST", "/api/v1/auth/setup", "{", nil))
		assert.Equal(t, http.StatusForbidden, setup(old, nil), "the code from before the restart")
		var answer struct {
			APIKey      string `json:"api_key"`
			AccessToken string `json:"access_token"`
		}
		require.Equal(t, http.StatusOK, setup(code, &answer))
		assert.Equal(t, http.StatusConflict, setup(code, nil))

		signal := `{"signal_id":"s1","trace_id":"t1","timestamp":"` + time.Now().UTC().Format(time.RFC3339) +
			`","source":{"app_id":"my-app","sdk_version":"1"},"layer":"L10_APPLICATION","category":"test.signal","severity":"INFO"}`
		status, _, body := s.send(t, "POST", "/v1/signals", signal, "X-Argus-API-Key", answer.APIKey)
		assert.Equal(t, http.StatusCreated, status, body)
		b.token = answer.AccessToken
		assert.Equal(t, http.StatusOK, b.sessions())
		assert.Equal(t, http.StatusOK, b.refresh())
		assert.Eventually(t, func() bool {
			_, _, body := s.send(t, "GET", "/v1/signals?app_id=my-app", "", "Authorization", "Bearer "+b.token)
			return strings.Contains(body, "s1")
		}, 20*time.Second, 200*time.Millisecond, "the signal is not there")
		assert.Equal(t, http.StatusOK, b.login(nil))
		assert.NotContains(t, s.output.String(), answer.APIKey)
		assert.Equal(t, 1, strings.Count(s.output.String(), code))
		s.stop()

		s = startServer(t, program, env)
		s.waitUntilListening(t)
		time.Sleep(200 * time.Millisecond)
		assert.NotContains(t, s.output.String(), "setup_code", "there are users")
	})
	t.Run("setup with a public URL", func(t *testing.T) {
		t.Parallel()
		s := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": testdb.Postgres(t),
			"ARGUS_SERVER_PUBLIC_URL": "https://argus.example.com"})
		s.waitUntilListening(t)
		s.setupCode(t, "https://argus.example.com/setup")
	})
	t.Run("requests from other sites", func(t *testing.T) {
		t.Parallel()
		dsn := testdb.Postgres(t)
		s := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": dsn,
			"ARGUS_SERVER_PUBLIC_URL": "HTTPS://Argus.Example.com:443"})
		s.waitUntilListening(t)
		const vite = "http://localhost:5173"
		for range 35 { // more than the limit
			status, _, _ := s.send(t, "POST", "/api/v1/auth/refresh", "", "Sec-Fetch-Site", "cross-site", "Origin", "https://evil.example")
			require.Equal(t, http.StatusForbidden, status)
		}
		for _, headers := range [][]string{{"Sec-Fetch-Site", "cross-site"}, {"Sec-Fetch-Site", "same-site"},
			{"Origin", "https://evil.example"}, {"Origin", "null"}, {"Origin", vite}} {
			status, header, _ := s.send(t, "POST", "/api/v1/invite/x/accept", "{}", headers...)
			assert.Equal(t, http.StatusForbidden, status, headers)
			assert.Empty(t, header.Get("Access-Control-Allow-Origin"), headers)
		}
		// None of that has used up the allowance of this address
		for _, headers := range [][]string{nil, {"Sec-Fetch-Site", "same-origin"}, {"Origin", "http://" + s.addr},
			{"Origin", "https://argus.example.com"}} {
			status, header, _ := s.send(t, "POST", "/api/v1/auth/refresh", "", headers...)
			assert.Equal(t, http.StatusUnauthorized, status, headers)
			assert.NotEmpty(t, header.Get("Strict-Transport-Security"))
		}
		status, header, _ := s.send(t, "OPTIONS", "/api/v1/auth/login", "", "Origin", vite, "Access-Control-Request-Method", "POST")
		assert.Equal(t, http.StatusMethodNotAllowed, status)
		assert.Empty(t, header.Get("Access-Control-Allow-Origin"))
		status, _, _ = s.send(t, "GET", "/v1/signals/stream", "", "Origin", vite)
		assert.Equal(t, http.StatusForbidden, status)
	})
	t.Run("the Vite server with --dev", func(t *testing.T) {
		t.Parallel()
		s := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": testdb.Postgres(t)}, "api", "--dev")
		s.waitUntilListening(t)
		const vite = "http://localhost:5173"
		status, header, _ := s.send(t, "OPTIONS", "/api/v1/auth/login", "", "Origin", vite, "Access-Control-Request-Method", "POST")
		assert.Equal(t, http.StatusNoContent, status)
		assert.Equal(t, vite, header.Get("Access-Control-Allow-Origin"))
		status, header, _ = s.send(t, "POST", "/api/v1/auth/refresh", "", "Origin", vite, "Sec-Fetch-Site", "same-site")
		assert.Equal(t, http.StatusUnauthorized, status)
		assert.Equal(t, "true", header.Get("Access-Control-Allow-Credentials"))
		status, header, _ = s.send(t, "POST", "/api/v1/auth/refresh", "", "Origin", "http://localhost:5174", "Sec-Fetch-Site", "same-site")
		assert.Equal(t, http.StatusForbidden, status)
		assert.Empty(t, header.Get("Access-Control-Allow-Origin"))
		// Not a WebSocket request, so an origin that is accepted gets 400
		status, _, _ = s.send(t, "GET", "/v1/signals/stream", "", "Origin", vite)
		assert.Equal(t, http.StatusBadRequest, status)
		status, _, _ = s.send(t, "GET", "/v1/signals/stream", "", "Origin", "http://localhost:5174")
		assert.Equal(t, http.StatusForbidden, status)
	})
	t.Run("without a usable metrics address", func(t *testing.T) {
		t.Parallel()
		for _, addr := range []string{"9091", "127.0.0.1"} {
			output := startServer(t, program, map[string]string{
				"ARGUS_DATABASE_POSTGRES_DSN": testdb.Postgres(t), "ARGUS_SERVER_METRICS_ADDR": addr}).requireRefusesToStart(t)
			assert.Contains(t, output, "server.metrics.addr", addr)
		}
	})
	t.Run("flags win", func(t *testing.T) {
		t.Parallel()
		for _, command := range []string{"api", "web"} {
			env := map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": testdb.Postgres(t)}
			if command == "web" { // has no flags of its own
				startServer(t, program, env, command).waitUntilListening(t)
				continue
			}
			dsn := env["ARGUS_DATABASE_POSTGRES_DSN"]
			env["ARGUS_DATABASE_POSTGRES_DSN"] = "postgres://127.0.0.1:1/wrong"
			env["ARGUS_SERVER_HTTP_ADDR"] = "127.0.0.1:1"
			addr := freePort(t)
			s := startServer(t, program, env, command, "--postgres-dsn", dsn, "--http-addr", addr)
			s.addr = addr
			s.waitUntilListening(t)
		}
		output := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": testdb.Postgres(t),
			"ARGUS_DATABASE_POSTGRES_RETRY_FOR": "3s"},
			"ingest", "--postgres-dsn", "postgres://127.0.0.1:1/from_flag").requireRefusesToStart(t)
		assert.Contains(t, output, "from_flag")
	})
	t.Run("with a breach check URL that is not safe", func(t *testing.T) {
		t.Parallel()
		output := startServer(t, program, map[string]string{
			"ARGUS_DATABASE_POSTGRES_DSN": "postgres://127.0.0.1:1/argus",
			"ARGUS_AUTH_BREACH_CHECK_URL": "http://breaches.example/range/"}).requireRefusesToStart(t)
		assert.Contains(t, output, "auth.breach_check.url")
	})
	t.Run("with a DSN that is not a URL", func(t *testing.T) {
		t.Parallel()
		for _, dsn := range []string{"host=127.0.0.1 port=1 password=hunter2", "postgres://argus:hunter/2@127.0.0.1:1/argus"} {
			output := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": dsn}).requireRefusesToStart(t)
			assert.Contains(t, output, "postgres:// URL")
			assert.NotContains(t, output, "hunter")
			assert.NotContains(t, output, "trying again")
		}
	})
}

// someAddress returns another client address each time.
func someAddress() string {
	return fmt.Sprintf("2001:db8:%x:%x::1", rand.N(1<<16), rand.N(1<<16))
}

// throughProxy returns the DSN of a new database that is reached through a proxy.
func throughProxy(t *testing.T) (string, *proxy) {
	t.Helper()
	dsn, err := url.Parse(testdb.Postgres(t))
	require.NoError(t, err)
	p := &proxy{target: dsn.Host}
	p.open(t)
	t.Cleanup(p.cut)
	dsn.Host = p.addr
	return dsn.String(), p
}

const testEmail, testPassword = "admin@example.com", "Correct-Horse-9-Battery"

// browser is a signed-in user.
type browser struct {
	server *server
	client http.Client
	csrf   string
	token  string
	from   func() string // for X-Forwarded-For, or nil
}

// notBreached is an auth.BreachChecker that knows no password.
type notBreached struct{}

func (notBreached) Breached(context.Context, string) bool { return false }

func createUser(t *testing.T, dsn string) {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()
	_, err = auth.NewUserService(auth.NewPgUserStore(pool), notBreached{}).CreateUser(ctx, testEmail, "Admin", testPassword, auth.RoleAdmin, nil)
	require.NoError(t, err)
}

// signIn creates a user in the database and signs them in.
func signIn(t *testing.T, s *server, dsn string) *browser {
	t.Helper()
	createUser(t, dsn)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	b := &browser{server: s, client: http.Client{Jar: jar, Timeout: 15 * time.Second}}
	b.fetchCSRF(t)
	var answer struct {
		AccessToken string `json:"access_token"`
	}
	require.Equal(t, http.StatusOK, b.login(&answer))
	require.NotEmpty(t, answer.AccessToken)
	b.token = answer.AccessToken
	return b
}

// fetchCSRF follows the protocol in CLAUDE.md, which reads the header.
func (b *browser) fetchCSRF(t *testing.T) {
	t.Helper()
	resp, err := b.client.Get("http://" + b.server.addr + "/api/v1/auth/csrf-token")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	b.csrf = resp.Header.Get("X-CSRF-Token")
	require.NotEmpty(t, b.csrf)
}

// call sends a request and returns the status, or 0 if there was no answer.
func (b *browser) call(method, path, body string, answer any) int {
	req, err := http.NewRequest(method, "http://"+b.server.addr+path, strings.NewReader(body))
	if err != nil {
		return 0
	}
	req.Header.Set("X-CSRF-Token", b.csrf)
	if b.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
	if b.from != nil {
		req.Header.Set("X-Forwarded-For", b.from())
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	if answer != nil && json.NewDecoder(resp.Body).Decode(answer) != nil {
		return 0
	}
	return resp.StatusCode
}

// send sends a request with nothing in it but what it is given.
func (s *server) send(t *testing.T, method, path, body string, headers ...string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+s.addr+path, strings.NewReader(body))
	require.NoError(t, err)
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	client := http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	answer, err := io.ReadAll(resp.Body)
	require.NoError(t, errors.Join(err, resp.Body.Close()))
	return resp.StatusCode, resp.Header, string(answer)
}

func (b *browser) get(path string) func() int {
	return func() int { return b.call("GET", path, "", nil) }
}

func (b *browser) login(answer any) int {
	return b.call("POST", "/api/v1/auth/login", `{"email":"`+testEmail+`","password":"`+testPassword+`"}`, answer)
}
func (b *browser) refresh() int  { return b.call("POST", "/api/v1/auth/refresh", "", nil) }
func (b *browser) sessions() int { return b.call("GET", "/api/v1/auth/sessions", "", nil) }
func (b *browser) logout() int   { return b.call("POST", "/api/v1/auth/logout", "", nil) }
