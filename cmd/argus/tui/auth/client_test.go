package auth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/argusxdr/argus/cmd/argus/tui/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAuthState_ClearOnLogout_ZeroesFields verifies that ClearOnLogout zeros every
// auth field, satisfying security constraint 3.
func TestAuthState_ClearOnLogout_ZeroesFields(t *testing.T) {
	s := auth.NewAuthState()
	s.Set("access-token-xyz", time.Now().Add(time.Hour), "user@example.com", "admin")

	assert.Equal(t, "access-token-xyz", s.Bearer())

	s.ClearOnLogout()

	assert.Equal(t, "", s.Bearer(), "Bearer should be empty after ClearOnLogout")
	assert.Equal(t, "", s.MFAToken(), "MFAToken should be empty after ClearOnLogout")
	assert.True(t, s.ExpiresAt().IsZero(), "ExpiresAt should be zero after ClearOnLogout")
	assert.Equal(t, "", s.Email(), "Email should be empty after ClearOnLogout")
	assert.Equal(t, "", s.Role(), "Role should be empty after ClearOnLogout")
}

// TestAuthClient_Logout_ClearsStateOnError verifies that Logout clears state
// even when the HTTP call fails (security: always clear).
func TestAuthClient_Logout_ClearsStateOnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	state := auth.NewAuthState()
	state.Set("access", time.Now().Add(time.Hour), "user@example.com", "admin")

	client := auth.NewClient(srv.URL)
	// Error is expected but state must still be cleared.
	_ = client.Logout(context.Background(), state)
	assert.Equal(t, "", state.Bearer(), "state must be cleared even when logout HTTP call fails")
}

// TestAuthClient_NeverWritesTokenToDisk verifies that Login against a fake server
// does not create new files under ~/.argus/ (only Phase 1's config.yaml may exist).
func TestAuthClient_NeverWritesTokenToDisk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/csrf-token" {
			w.Header().Set("X-CSRF-Token", "test-csrf-token")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "test-access",
			"refresh_token": "test-refresh",
			"user": map[string]any{
				"email": "admin@argus.io",
				"role":  "admin",
			},
		})
	}))
	defer srv.Close()

	homeDir, err := os.UserHomeDir()
	require.NoError(t, err)
	argusDir := filepath.Join(homeDir, ".argus")

	// Snapshot files before login.
	beforeFiles := listDir(t, argusDir)

	client := auth.NewClient(srv.URL)
	_, _, err = client.Login(context.Background(), "admin@argus.io", "password")
	require.NoError(t, err)

	// Snapshot files after login.
	afterFiles := listDir(t, argusDir)

	// Only the pre-existing config.yaml (from Phase 1) should be there; no token files.
	for f := range afterFiles {
		if f == "config.yaml" {
			continue
		}
		_, existed := beforeFiles[f]
		assert.True(t, existed, "unexpected new file %q created in ~/.argus/ during Login()", f)
	}
}

// listDir returns a set of filenames in dir. Returns empty set if dir doesn't exist.
func listDir(t *testing.T, dir string) map[string]struct{} {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return map[string]struct{}{}
	}
	require.NoError(t, err)
	out := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		out[e.Name()] = struct{}{}
	}
	return out
}
