package auth_test

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/crypto/bcrypt"

	"github.com/argusxdr/argus/internal/auth"
)

// notBreached is a BreachChecker that knows no password.
type notBreached struct{}

func (notBreached) Breached(context.Context, string) bool { return false }

// allBreached knows every password.
type allBreached struct{}

func (allBreached) Breached(context.Context, string) bool { return true }

func TestValidatePassword(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		password string
		refused  string // part of the reason, "" if accepted
	}{
		"empty":                     {"", "at least 15 characters"},
		"14 characters":             {strings.Repeat("a", 14), "at least 15 characters"},
		"15 characters":             {strings.Repeat("a", 15), ""},
		"14 emoji, 56 bytes":        {strings.Repeat("😀", 14), "at least 15 characters"},
		"15 emoji, 60 bytes":        {strings.Repeat("😀", 15), ""},
		"18 emoji, 72 bytes":        {strings.Repeat("😀", 18), ""},
		"19 emoji, 76 bytes":        {strings.Repeat("😀", 19), "72 bytes"},
		"72 bytes":                  {strings.Repeat("a", 72), ""},
		"73 bytes":                  {strings.Repeat("a", 73), "72 bytes"},
		"no digits or upper case":   {"correct horse battery staple", ""},
		"spaces count, none is cut": {" 1234567890123 ", ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := auth.ValidatePassword(ctx, tc.password, notBreached{})
			if tc.refused == "" {
				assert.NoError(t, err)
				return
			}
			var refused *auth.InputError
			require.ErrorAs(t, err, &refused)
			assert.Contains(t, refused.Reason, tc.refused)
		})
	}

	var refused *auth.InputError
	require.ErrorAs(t, auth.ValidatePassword(ctx, "correct horse battery staple", allBreached{}), &refused)
	assert.Contains(t, refused.Reason, "breach")

	err := auth.ValidatePassword(ctx, "correct horse battery staple", nil)
	require.Error(t, err, "without a checker nothing is accepted")
	assert.False(t, assert.ObjectsAreEqual(err, refused), "not the fault of the client")
}

func sha1Hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// breachService starts a fake of the service and returns a checker that asks it,
// and what the checker logs.
func breachService(t *testing.T, answer http.HandlerFunc) (*auth.PwnedPasswords, *observer.ObservedLogs, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	core, logs := observer.New(zapcore.DebugLevel)
	checker, err := auth.NewPwnedPasswords(server.URL+"/range/", zap.New(core))
	require.NoError(t, err)
	return checker, logs, server
}

const breachTestPassword = "correct horse battery staple"

func TestPwnedPasswords_SendsFiveCharactersOnly(t *testing.T) {
	hash := sha1Hex(breachTestPassword)
	var got *http.Request
	checker, logs, _ := breachService(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = fmt.Fprintf(w, "%s:0\r\n%s:42\r\n", strings.Repeat("0", 35), hash[5:])
	})
	assert.True(t, checker.Breached(context.Background(), breachTestPassword))
	assert.Zero(t, logs.Len())

	require.NotNil(t, got)
	assert.Equal(t, http.MethodGet, got.Method)
	assert.Equal(t, "/range/"+hash[:5], got.RequestURI)
	assert.Equal(t, http.Header{
		"User-Agent":      {"password-breach-check"},
		"Add-Padding":     {"true"},
		"Accept-Encoding": {"gzip"}, // from net/http
	}, got.Header)
}

func TestPwnedPasswords_Answers(t *testing.T) {
	hash := sha1Hex(breachTestPassword)
	other := strings.Repeat("A", 35)
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		want   bool
		warns  bool
	}{
		"known":            {body(other + ":1\r\n" + hash[5:] + ":3\r\n"), true, false},
		"last, no newline": {body(other + ":1\n" + strings.ToLower(hash[5:]) + ":3"), true, false},
		"not known":        {body(other + ":1\r\n"), false, false},
		"padding":          {body(hash[5:] + ":0\r\n"), false, false},
		"server error":     {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }, false, true},
		"too many":         {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(429) }, false, true},
		"nothing":          {body(""), false, true},
		"some web page":    {body("<html>Welcome to the hotel: log in</html>"), false, true},
		"redirect":         {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", 302) }, false, true},
		"hangs":            {func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checker, logs, _ := breachService(t, tc.answer)
			began := time.Now()
			assert.Equal(t, tc.want, checker.Breached(context.Background(), breachTestPassword))
			assert.Less(t, time.Since(began), 5*time.Second)
			assertWarned(t, logs, tc.warns)
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		checker, logs, server := breachService(t, nil)
		server.Close()
		assert.NoError(t, auth.ValidatePassword(context.Background(), breachTestPassword, checker), "the change is allowed")
		assertWarned(t, logs, true)
	})
}

func body(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(s)) }
}

func assertWarned(t *testing.T, logs *observer.ObservedLogs, want bool) {
	t.Helper()
	if !want {
		assert.Zero(t, logs.Len())
		return
	}
	require.Equal(t, 1, logs.FilterLevelExact(zapcore.WarnLevel).Len())
	line := fmt.Sprint(logs.All()[0].Message, logs.All()[0].ContextMap())
	assert.NotContains(t, line, breachTestPassword)
	assert.NotContains(t, line, sha1Hex(breachTestPassword)[:5])
}

func TestNewPwnedPasswords_URL(t *testing.T) {
	for url, ok := range map[string]bool{
		auth.DefaultBreachCheckURL:     true,
		"https://mirror.example/range": true,
		"http://127.0.0.1:1/range/":    true,
		"http://localhost:1/range/":    true,
		"http://mirror.example/range":  false,
		"":                             false,
		"mirror.example":               false,
		"https://a.example/?q=":        false,
	} {
		_, err := auth.NewPwnedPasswords(url, zap.NewNop())
		assert.Equal(t, ok, err == nil, url)
	}
}

// Whoever encodes a User by mistake must not give away its secrets.
func TestUser_JSONHasNoSecrets(t *testing.T) {
	out, err := json.Marshal(&auth.User{ID: uuid.New(), PasswordHash: "secret-hash", MFAEnabled: true})
	require.NoError(t, err)
	assert.NotContains(t, string(out), "secret-hash")
	assert.NotContains(t, strings.ToLower(string(out)), "mfa")
}

// oneUser is a store with one user or none. Other calls panic.
type oneUser struct {
	auth.UserStore
	user *auth.User
}

func (s oneUser) GetUserByEmail(context.Context, string) (*auth.User, error) { return s.user, nil }
func (s oneUser) RecordLoginFailure(context.Context, uuid.UUID, int, time.Duration) error {
	return nil
}

// Every refusal takes one comparison at the same cost, or the time it takes tells
// which addresses have an account.
func TestLogin_RefusalsCostTheSame(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("right"), 12)
	require.NoError(t, err)
	later := time.Now().Add(time.Hour)
	for name, tc := range map[string]struct {
		user     *auth.User
		password string
	}{
		"unknown":                   {nil, "right"},
		"wrong password":            {&auth.User{Status: "active"}, "wrong"},
		"locked, right password":    {&auth.User{Status: "active", LockedUntil: &later}, "right"},
		"locked, wrong password":    {&auth.User{Status: "active", LockedUntil: &later}, "wrong"},
		"suspended, right password": {&auth.User{Status: "suspended"}, "right"},
		"suspended, wrong password": {&auth.User{Status: "suspended"}, "wrong"},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.user != nil {
				tc.user.PasswordHash = string(hash)
			}
			var costs []int
			svc := auth.NewUserService(oneUser{user: tc.user}, notBreached{})
			svc.OnCompare(func(hash []byte) {
				cost, err := bcrypt.Cost(hash)
				require.NoError(t, err)
				costs = append(costs, cost)
			})
			user, err := svc.AuthenticateUser(context.Background(), "a@example.com", tc.password, "")
			assert.ErrorIs(t, err, auth.ErrInvalidCredentials)
			assert.Nil(t, user)
			assert.Equal(t, []int{12}, costs)
		})
	}
}
