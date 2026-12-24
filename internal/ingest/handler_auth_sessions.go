package ingest

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/argusxdr/argus/internal/auth"
)

// SessionResponse represents a single session in the list response
type SessionResponse struct {
	ID         string    `json:"id"`
	UserAgent  string    `json:"user_agent"`
	IPAddress  string    `json:"ip_address"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
	IsCurrent  bool      `json:"is_current"`
}

// handleListSessions returns all active (not revoked, not expired) sessions for the current user
func (h *QueryHandler) handleListSessions(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() {
		jsonError(w, "auth service unavailable", http.StatusServiceUnavailable)
		return
	}

	// Extract current userID and sessionID from context
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	currentSessionID, ok := auth.SessionIDFromContext(r.Context())
	if !ok {
		jsonError(w, "session not found in context", http.StatusInternalServerError)
		return
	}

	sessions, err := h.authService.SessionMgr.List(r.Context(), userID)
	if err != nil {
		h.serverError(w, "failed to list sessions", err)
		return
	}

	var activeSessions []SessionResponse
	for _, sess := range sessions {
		activeSessions = append(activeSessions, SessionResponse{
			ID:         sess.ID,
			UserAgent:  sess.UserAgent,
			IPAddress:  sess.IPAddress,
			CreatedAt:  time.Unix(sess.CreatedAt, 0),
			LastUsedAt: time.Unix(sess.LastUsedAt, 0),
			IsCurrent:  sess.ID == currentSessionID,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(activeSessions)
}

// handleRevokeSession revokes a single session by ID
// Returns 404 if the current user has no such session, 204 on success
func (h *QueryHandler) handleRevokeSession(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() {
		jsonError(w, "auth service unavailable", http.StatusServiceUnavailable)
		return
	}

	// Extract current userID from context
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// Parse session ID from URL path
	// Path format: /api/v1/auth/sessions/{id}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/auth/sessions/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		jsonError(w, "session id required", http.StatusBadRequest)
		return
	}
	sessionID := parts[0]

	err := h.authService.SessionMgr.Revoke(r.Context(), userID, sessionID)
	if errors.Is(err, auth.ErrSessionInvalid) { // also if it is another user's
		jsonError(w, "session not found", http.StatusNotFound)
		return
	}
	if err != nil {
		h.serverError(w, "failed to revoke session", err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleRevokeOtherSessions revokes all sessions for the current user EXCEPT the current one
func (h *QueryHandler) handleRevokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() {
		jsonError(w, "auth service unavailable", http.StatusServiceUnavailable)
		return
	}

	// Extract current userID and sessionID from context
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	currentSessionID, ok := auth.SessionIDFromContext(r.Context())
	if !ok {
		jsonError(w, "session not found in context", http.StatusInternalServerError)
		return
	}

	revokedCount, err := h.authService.SessionMgr.RevokeAll(r.Context(), userID, currentSessionID)
	if err != nil {
		h.serverError(w, "failed to revoke sessions", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]int{"revoked": revokedCount})
}
