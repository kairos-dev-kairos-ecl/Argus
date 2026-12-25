package ingest

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// ---- Request/Response types ----

type createAPIKeyRequest struct {
	Name      string     `json:"name"`
	AppID     string     `json:"app_id"`
	Scopes    []string   `json:"scopes"`
	ExpiresAt *time.Time `json:"expires_at"`
}

type createAPIKeyResponse struct {
	ID     uuid.UUID `json:"id"`
	Key    string    `json:"key"`    // full key value (shown only here)
	Prefix string    `json:"prefix"` // first 12 chars for display
	Name   string    `json:"name"`
	AppID  string    `json:"app_id"`
	Scopes []string  `json:"scopes"`

	ExpiresAt *time.Time `json:"expires_at"`
	CreatedAt time.Time  `json:"created_at"`
}

type listAPIKeysResponse struct {
	ID         uuid.UUID  `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"` // first 12 chars
	AppID      string     `json:"app_id"`
	Scopes     []string   `json:"scopes"`
	LastUsedAt *time.Time `json:"last_used_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

// ---- Handlers ----

// handleCreateAPIKey creates a new API key for the authenticated user. It needs an
// app that exists and at least one of auth.ValidScopes.
// POST /api/v1/api-keys
func (h *QueryHandler) handleCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() || h.authService.APIKeyStore == nil {
		jsonError(w, "api key service unavailable", http.StatusServiceUnavailable)
		return
	}

	// Get user from context
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	var req createAPIKeyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		badBody(w, err)
		return
	}

	if req.Name == "" {
		jsonError(w, "name required", http.StatusBadRequest)
		return
	}

	if req.AppID == "" {
		jsonError(w, "app_id required: the app that the key is for", http.StatusBadRequest)
		return
	}
	scopes, err := auth.CheckScopes(req.Scopes)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.ExpiresAt != nil && !req.ExpiresAt.After(time.Now()) {
		jsonError(w, "expires_at must be in the future", http.StatusBadRequest)
		return
	}

	apiKey, fullKey, err := auth.NewAPIKey(userID, req.AppID, req.Name, scopes)
	if err != nil {
		h.serverError(w, "failed to generate api key", err)
		return
	}
	apiKey.ExpiresAt = req.ExpiresAt

	err = h.authService.APIKeyStore.Create(r.Context(), apiKey)
	if errors.Is(err, auth.ErrAppNotFound) {
		jsonError(w, "there is no app with this app_id", http.StatusBadRequest)
		return
	}
	if err != nil {
		h.dbError(w, "failed to create api key", err)
		return
	}
	h.log.Info("api key created", zap.Stringer("key_id", apiKey.ID), zap.String("app_id", apiKey.AppID), zap.Stringer("by", userID))

	// Return key value EXACTLY HERE, never elsewhere
	resp := createAPIKeyResponse{
		ID:        apiKey.ID,
		Key:       fullKey, // full key shown only once
		Prefix:    apiKey.KeyPrefix,
		Name:      apiKey.Name,
		AppID:     apiKey.AppID,
		Scopes:    apiKey.Scopes,
		ExpiresAt: apiKey.ExpiresAt,
		CreatedAt: apiKey.CreatedAt,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(resp)
}

// handleListAPIKeys lists caller's API keys (or admin can list another user's).
// GET /api/v1/api-keys
func (h *QueryHandler) handleListAPIKeys(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() || h.authService.APIKeyStore == nil {
		jsonError(w, "api key service unavailable", http.StatusServiceUnavailable)
		return
	}

	// Get user from context
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// Admin can optionally query another user's keys
	claims := auth.GetUserFromContext(r)
	targetUserID := userID
	if userIDParam := r.URL.Query().Get("user_id"); userIDParam != "" && claims != nil && claims.Role == auth.RoleAdmin {
		parsed, err := uuid.Parse(userIDParam)
		if err != nil {
			jsonError(w, "invalid user_id", http.StatusBadRequest)
			return
		}
		targetUserID = parsed
	}

	keys, err := h.authService.APIKeyStore.ListByUser(r.Context(), targetUserID)
	if err != nil {
		h.serverError(w, "failed to list api keys", err)
		return
	}

	// Build response (never include key_hash or full key)
	resp := make([]listAPIKeysResponse, 0)
	if keys != nil {
		for _, k := range keys {
			resp = append(resp, listAPIKeysResponse{
				ID:         k.ID,
				Name:       k.Name,
				Prefix:     k.KeyPrefix,
				AppID:      k.AppID,
				Scopes:     k.Scopes,
				LastUsedAt: k.LastUsedAt,
				ExpiresAt:  k.ExpiresAt,
				RevokedAt:  k.RevokedAt,
				CreatedAt:  k.CreatedAt,
			})
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(resp)
}

// handleRevokeAPIKey revokes an API key.
// DELETE /api/v1/api-keys/{id}
func (h *QueryHandler) handleRevokeAPIKey(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() || h.authService.APIKeyStore == nil {
		jsonError(w, "api key service unavailable", http.StatusServiceUnavailable)
		return
	}

	// Get user from context
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// Parse key ID from URL
	idStr := chi.URLParam(r, "id")
	keyID, err := uuid.Parse(idStr)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}

	// The store looks at whose key it is, and at what the user may do now
	err = h.authService.APIKeyStore.Revoke(r.Context(), userID, keyID)
	if errors.Is(err, auth.ErrAPIKeyNotFound) {
		jsonError(w, "api key not found", http.StatusNotFound)
		return
	}
	if err != nil {
		h.dbError(w, "failed to revoke api key", err)
		return
	}
	h.log.Info("api key revoked", zap.Stringer("key_id", keyID), zap.Stringer("by", userID))

	w.WriteHeader(http.StatusNoContent)
}
