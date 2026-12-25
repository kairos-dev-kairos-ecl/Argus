//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	"runtime"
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

// server is a running argus api.
type server struct {
	addr   string
	output *bytes.Buffer // read it only after exited is closed
	exited chan struct{}
	cmd    *exec.Cmd
}

// startServer runs the program with nothing from the environment that configures
// it but env. It has no ClickHouse and no Redis, which are not required. Without
// args it runs argus api.
func startServer(t *testing.T, program string, env map[string]string, args ...string) *server {
	t.Helper()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &server{addr: free.Addr().String(), output: &bytes.Buffer{}, exited: make(chan struct{})}
	require.NoError(t, free.Close())

	home := t.TempDir()
	if len(args) == 0 {
		args = []string{"api"}
	}
	s.cmd = exec.Command(program, args...)
	s.cmd.Dir = home
	s.cmd.Stdout, s.cmd.Stderr = s.output, s.output
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "ARGUS_") {
			s.cmd.Env = append(s.cmd.Env, kv)
		}
	}
	s.cmd.Env = append(s.cmd.Env, "HOME="+home, "USERPROFILE="+home,
		"ARGUS_SERVER_HTTP_ADDR="+s.addr,
		"ARGUS_DATABASE_CLICKHOUSE_DSN=127.0.0.1:1",
		"ARGUS_REDIS_ADDR=127.0.0.1:1",
		"ARGUS_DATABASE_POSTGRES_RETRY_FOR=3s",
		// Never the real service
		"ARGUS_AUTH_BREACH_CHECK_URL=http://127.0.0.1:1/")
	for k, v := range env {
		s.cmd.Env = append(s.cmd.Env, k+"="+v)
	}
	require.NoError(t, s.cmd.Start())
	go func() {
		_ = s.cmd.Wait()
		close(s.exited)
	}()
	t.Cleanup(s.stop)
	return s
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

func (s *server) waitUntilListening(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !s.listening() {
		select {
		case <-s.exited:
			t.Fatalf("the server exited: %s", s.output)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			s.stop()
			t.Fatalf("the server does not listen: %s", s.output)
		}
	}
}

// requireRefusesToStart waits for the server to fail, watching its port, and
// returns what it printed.
func (s *server) requireRefusesToStart(t *testing.T) string {
	t.Helper()
	deadline := time.After(time.Minute)
	for {
		select {
		case <-s.exited:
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
		listen = "127.0.0.1:0"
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
	program := filepath.Join(t.TempDir(), "argus")
	if runtime.GOOS == "windows" {
		program += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", program, ".").CombinedOutput()
	require.NoError(t, err, "%s", out)

	t.Run("without Postgres", func(t *testing.T) {
		t.Parallel()
		began := time.Now()
		s := startServer(t, program, map[string]string{
			"ARGUS_DATABASE_POSTGRES_DSN": "postgres://argus:hunter2@127.0.0.1:1/argus"})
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

			p.freeze()
			// More than the pool has connections
			var wg sync.WaitGroup
			for range 25 {
				for name, send := range map[string]func() int{
					"refresh": user.refresh, "sessions": user.sessions, "login": func() int { return user.login(nil) }} {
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
			free, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			addr := free.Addr().String()
			require.NoError(t, free.Close())
			s := startServer(t, program, env, command, "--postgres-dsn", dsn, "--http-addr", addr)
			s.addr = addr
			s.waitUntilListening(t)
		}
		output := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": testdb.Postgres(t)},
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

func (b *browser) login(answer any) int {
	return b.call("POST", "/api/v1/auth/login", `{"email":"`+testEmail+`","password":"`+testPassword+`"}`, answer)
}
func (b *browser) refresh() int  { return b.call("POST", "/api/v1/auth/refresh", "", nil) }
func (b *browser) sessions() int { return b.call("GET", "/api/v1/auth/sessions", "", nil) }
func (b *browser) logout() int   { return b.call("POST", "/api/v1/auth/logout", "", nil) }
