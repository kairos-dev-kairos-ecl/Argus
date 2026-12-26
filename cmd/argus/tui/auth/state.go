// Package auth provides JWT-in-memory auth state and client for the Argus TUI.
//
// Security invariants (locked from Phase 2 plan):
//   - All token fields are private. No MarshalJSON, no MarshalYAML, no YAML tags.
//   - Tokens are NEVER written to disk.
//   - Tokens are NEVER logged (no zap reference with token values).
//   - ClearOnLogout zeroes ALL fields; always called on logout and when the session has ended.
package auth

import (
	"sync"
	"time"
)

// AuthState holds JWT credentials in memory. It is mutex-protected for
// concurrent access from the HTTP client (reads) and refresh path (writes). The
// refresh token is not here but in the cookie jar of Client, also in memory only.
//
// SECURITY: This struct has no serialization methods. It must never be written
// to disk, logged, or transmitted. ClearOnLogout() must be called on app exit.
type AuthState struct {
	mu          sync.RWMutex
	accessToken string
	mfaToken    string // between password and code, instead of an access token
	expiresAt   time.Time
	email       string
	role        string
}

// NewAuthState returns a zero-valued AuthState ready for use.
func NewAuthState() *AuthState {
	return &AuthState{}
}

// Set populates all fields atomically under the write lock.
func (s *AuthState) Set(accessToken string, expiresAt time.Time, email, role string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.set(accessToken, expiresAt, email, role)
}

func (s *AuthState) set(accessToken string, expiresAt time.Time, email, role string) {
	s.accessToken = accessToken
	s.mfaToken = ""
	s.expiresAt = expiresAt
	s.email = email
	s.role = role
}

// replace is Set if the access token is still old, and reports whether it was.
func (s *AuthState) replace(old, accessToken string, expiresAt time.Time, email, role string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accessToken != old {
		return false
	}
	s.set(accessToken, expiresAt, email, role)
	return true
}

func (s *AuthState) setMFAToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mfaToken = token
}

// Bearer returns the current access token under the read lock.
func (s *AuthState) Bearer() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.accessToken
}

// MFAToken returns the token for Client.VerifyMFA, if Client.Login asked for a code.
func (s *AuthState) MFAToken() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mfaToken
}

// ExpiresAt returns the token expiry time under the read lock.
func (s *AuthState) ExpiresAt() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.expiresAt
}

// Email returns the authenticated user's email under the read lock.
func (s *AuthState) Email() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.email
}

// Role returns the authenticated user's role under the read lock.
func (s *AuthState) Role() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.role
}

// IsAuthenticated returns true when a non-empty access token is present.
func (s *AuthState) IsAuthenticated() bool {
	return s.Bearer() != ""
}

// ClearOnLogout zeros every field under the write lock. This MUST be called on
// logout, app exit, and when the server ends the session, to ensure credentials do not
// linger in memory after a session ends.
func (s *AuthState) ClearOnLogout() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accessToken = ""
	s.mfaToken = ""
	s.expiresAt = time.Time{}
	s.email = ""
	s.role = ""
}
