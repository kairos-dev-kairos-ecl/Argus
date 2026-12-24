package ingest

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/argusxdr/argus/internal/auth"
)

type createUserRequest struct {
	Email       string `json:"email"`
	Password    string `json:"password"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
}

func (h *QueryHandler) handleListUsers(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() {
		jsonError(w, "auth service unavailable", http.StatusServiceUnavailable)
		return
	}

	users, err := h.authService.UserStore.ListUsers(r.Context(), nil)
	if err != nil {
		h.serverError(w, "failed to list users", err)
		return
	}

	result := make([]userResponse, 0, len(users))
	for _, u := range users {
		result = append(result, toUserResponse(u))
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"users": result, "total": len(result)})
}

func (h *QueryHandler) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() {
		jsonError(w, "auth service unavailable", http.StatusServiceUnavailable)
		return
	}

	var req createUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if req.Role == "" {
		req.Role = auth.RoleViewer
	}

	// The route is for admins only. Whoever changes that must not get this far.
	caller := auth.GetUserFromContext(r)
	if caller == nil {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if caller.Role != auth.RoleAdmin {
		jsonError(w, "forbidden", http.StatusForbidden)
		return
	}

	user, err := h.authService.UserSvc.CreateUser(r.Context(), req.Email, req.DisplayName, req.Password, req.Role, &caller.UserID)
	if err != nil {
		h.accountError(w, "failed to create user", err)
		return
	}
	h.audit(r, func(ctx context.Context, log *auth.AuditLogger) error {
		return log.LogUserCreated(ctx, user.ID, caller.UserID, user.Email)
	})

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(toUserResponse(user))
}
