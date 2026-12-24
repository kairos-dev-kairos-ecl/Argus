package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/argusxdr/argus/internal/auth"
)

// userResponse is what clients see of a user, in every answer that has one.
type userResponse struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
	Status      string `json:"status"`
}

func toUserResponse(u *auth.User) userResponse {
	return userResponse{ID: u.ID.String(), Email: u.Email, DisplayName: u.DisplayName, Role: u.Role, Status: u.Status}
}

// accountError answers a request about a user that failed. The client learns the
// reason only from errors that are meant for it.
func (h *QueryHandler) accountError(w http.ResponseWriter, what string, err error) {
	var input *auth.InputError
	switch {
	case errors.As(err, &input):
		jsonError(w, input.Reason, http.StatusBadRequest)
	case errors.Is(err, auth.ErrInvalidValue):
		h.log.Info(what, zap.Error(err))
		jsonError(w, "invalid value in the request", http.StatusBadRequest)
	case errors.Is(err, auth.ErrInvalidCredentials):
		// Not 401, which clients take for an expired token
		jsonError(w, "password not accepted", http.StatusForbidden)
	case errors.Is(err, auth.ErrNotAdmin):
		h.log.Warn(what, zap.Error(err))
		jsonError(w, "forbidden", http.StatusForbidden)
	case errors.Is(err, auth.ErrUserNotFound):
		jsonError(w, "user not found", http.StatusNotFound)
	case errors.Is(err, auth.ErrEmailTaken):
		jsonError(w, auth.ErrEmailTaken.Error(), http.StatusConflict)
	case errors.Is(err, auth.ErrLastAdmin):
		jsonError(w, auth.ErrLastAdmin.Error(), http.StatusConflict)
	default:
		h.serverError(w, what, err)
	}
}

// audit records a change that is already made, so it does not depend on the
// client still being there, and a failure can only be logged.
func (h *QueryHandler) audit(r *http.Request, record func(ctx context.Context, log *auth.AuditLogger) error) {
	if h.authService.AuditLog == nil {
		return
	}
	if err := record(context.WithoutCancel(r.Context()), h.authService.AuditLog); err != nil {
		h.log.Error("failed to write the audit log", zap.String("path", r.URL.Path), zap.Error(err))
	}
}

type changePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// handleChangePassword sets the caller's own password and ends their other sessions.
// POST /api/v1/auth/password
func (h *QueryHandler) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() {
		jsonError(w, "auth service unavailable", http.StatusServiceUnavailable)
		return
	}
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req changePasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	current, _ := auth.SessionIDFromContext(r.Context())
	err := h.authService.UserSvc.ChangePassword(r.Context(), userID, req.CurrentPassword, req.NewPassword, current)
	h.authService.Sessions.Invalidate(userID.String()) // also after an error: it can come after the commit
	if err != nil {
		h.accountError(w, "failed to change password", err)
		return
	}
	h.audit(r, func(ctx context.Context, log *auth.AuditLogger) error { return log.LogPasswordChange(ctx, userID) })
	writeJSON(w, map[string]bool{"changed": true})
}

type updateUserRequest struct {
	Role   string `json:"role"`
	Status string `json:"status"`
}

// handleUpdateUser changes a user's role, status or both, and ends their sessions.
// PATCH /api/v1/users/{id}, admin only
func (h *QueryHandler) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	var req updateUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.Role == "" && req.Status == "" {
		jsonError(w, "role or status required", http.StatusBadRequest)
		return
	}
	user, ok := h.setAccess(w, r, req.Role, req.Status)
	if !ok {
		return
	}
	h.audit(r, func(ctx context.Context, log *auth.AuditLogger) error {
		return log.LogUserUpdated(ctx, user.ID, map[string]any{"role": user.Role, "status": user.Status})
	})
	writeJSON(w, toUserResponse(user))
}

// handleDeleteUser deactivates a user and ends their sessions. The row and the
// email stay taken; handleUpdateUser can make the user active again.
// DELETE /api/v1/users/{id}, admin only
func (h *QueryHandler) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	user, ok := h.setAccess(w, r, "", auth.StatusDeactivated)
	if !ok {
		return
	}
	h.audit(r, func(ctx context.Context, log *auth.AuditLogger) error { return log.LogUserDeleted(ctx, user.ID) })
	w.WriteHeader(http.StatusNoContent)
}

// setAccess changes the user named in the path. It answers the request itself if
// it reports false.
func (h *QueryHandler) setAccess(w http.ResponseWriter, r *http.Request, role, status string) (*auth.User, bool) {
	if !h.authAvailable() {
		jsonError(w, "auth service unavailable", http.StatusServiceUnavailable)
		return nil, false
	}
	actorID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		jsonError(w, "invalid user id", http.StatusBadRequest)
		return nil, false
	}
	user, err := h.authService.UserSvc.SetAccess(r.Context(), actorID, id, role, status)
	h.authService.Sessions.Invalidate(id.String()) // also after an error: it can come after the commit
	if err != nil {
		h.accountError(w, "failed to change user", err)
		return nil, false
	}
	return user, true
}
