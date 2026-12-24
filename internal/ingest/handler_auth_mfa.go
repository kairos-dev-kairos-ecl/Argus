package ingest

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/google/uuid"
)

// ---- request/response types ----

type mfaEnrollRequest struct {
	Password string `json:"password"`
}

type mfaEnrollResponse struct {
	Secret        string `json:"secret"`
	QRCodeDataURL string `json:"qr_code_data_url"`
}

type mfaVerifyRequest struct {
	Code string `json:"code"`
}

type mfaVerifyResponse struct {
	BackupCodes []string `json:"backup_codes"`
	Message     string   `json:"message"`
}

type mfaDisableRequest struct {
	Code string `json:"code"`
}

type mfaDisableResponse struct {
	Message string `json:"message"`
}

type mfaChallengeRequest struct {
	MFAToken   string `json:"mfa_token"`
	Code       string `json:"code,omitempty"`
	BackupCode string `json:"backup_code,omitempty"`
}

// ---- handlers ----

func (h *QueryHandler) mfaAvailable(w http.ResponseWriter) bool {
	if !h.authAvailable() || h.authService.MFA == nil {
		jsonError(w, "mfa service unavailable", http.StatusServiceUnavailable)
		return false
	}
	return true
}

// mfaRequest reads the body and the user of a request with an access token. It
// answers the request itself if it reports false.
func (h *QueryHandler) mfaRequest(w http.ResponseWriter, r *http.Request, req any) (uuid.UUID, bool) {
	if !h.mfaAvailable(w) {
		return uuid.Nil, false
	}
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "user not in context", http.StatusUnauthorized)
		return uuid.Nil, false
	}
	if err := json.NewDecoder(r.Body).Decode(req); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return uuid.Nil, false
	}
	return userID, true
}

// mfaError answers with the status for err. A wrong code or password gets
// refused. That is 403 on routes that need an access token, because clients take
// 401 for an expired token and send the request again.
func (h *QueryHandler) mfaError(w http.ResponseWriter, err error, refused int) {
	switch {
	case errors.Is(err, auth.ErrMFACodeInvalid):
		jsonError(w, "invalid TOTP code or backup code", refused)
	case errors.Is(err, auth.ErrInvalidCredentials):
		jsonError(w, "password not accepted", refused)
	case errors.Is(err, auth.ErrUserNotFound), errors.Is(err, auth.ErrUserNotActive):
		jsonError(w, "account not available", http.StatusUnauthorized)
	case errors.Is(err, auth.ErrMFALocked):
		jsonError(w, "too many wrong codes, try again later", http.StatusTooManyRequests)
	case errors.Is(err, auth.ErrMFAAlreadyEnabled):
		jsonError(w, "mfa already enabled", http.StatusConflict)
	case errors.Is(err, auth.ErrMFANotEnabled):
		jsonError(w, "MFA not enabled for this user", http.StatusBadRequest)
	case errors.Is(err, auth.ErrMFAEnrollmentExpired):
		jsonError(w, "mfa enrolment expired, start again", http.StatusGone)
	default:
		h.serverError(w, "mfa request failed", err)
	}
}

// handleMFAEnroll starts enrolment: it returns a new secret, which waits 10
// minutes for handleMFAVerify. Requires an access token and the password.
func (h *QueryHandler) handleMFAEnroll(w http.ResponseWriter, r *http.Request) {
	var req mfaEnrollRequest
	userID, ok := h.mfaRequest(w, r, &req)
	if !ok {
		return
	}
	secret, qrCode, err := h.authService.MFA.Enroll(r.Context(), userID, req.Password)
	if err != nil {
		h.mfaError(w, err, http.StatusForbidden)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, mfaEnrollResponse{Secret: secret, QRCodeDataURL: qrCode})
}

// handleMFAVerify turns MFA on, given a code for the secret from
// handleMFAEnroll, and returns the backup codes this one time.
func (h *QueryHandler) handleMFAVerify(w http.ResponseWriter, r *http.Request) {
	var req mfaVerifyRequest
	userID, ok := h.mfaRequest(w, r, &req)
	if !ok {
		return
	}
	if req.Code == "" {
		jsonError(w, "code required", http.StatusBadRequest)
		return
	}
	backupCodes, err := h.authService.MFA.Confirm(r.Context(), userID, req.Code)
	h.authService.Sessions.Invalidate(userID.String()) // it ended the others
	if err != nil {
		h.mfaError(w, err, http.StatusForbidden)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, mfaVerifyResponse{
		BackupCodes: backupCodes,
		Message:     "MFA enabled. Backup codes above should be saved in a secure location.",
	})
}

// handleMFADisable turns MFA off, given a TOTP code or a backup code.
func (h *QueryHandler) handleMFADisable(w http.ResponseWriter, r *http.Request) {
	var req mfaDisableRequest
	userID, ok := h.mfaRequest(w, r, &req)
	if !ok {
		return
	}
	if req.Code == "" {
		jsonError(w, "code required", http.StatusBadRequest)
		return
	}
	err := h.authService.MFA.Disable(r.Context(), userID, req.Code)
	h.authService.Sessions.Invalidate(userID.String()) // it ended the others
	if err != nil {
		h.mfaError(w, err, http.StatusForbidden)
		return
	}
	writeJSON(w, mfaDisableResponse{Message: "MFA disabled successfully"})
}

// handleMFAChallenge completes a login: it exchanges the mfa_token from
// handleLogin and a TOTP or backup code for a session. Public endpoint.
func (h *QueryHandler) handleMFAChallenge(w http.ResponseWriter, r *http.Request) {
	if !h.mfaAvailable(w) {
		return
	}

	var req mfaChallengeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.MFAToken == "" {
		jsonError(w, "mfa_token required", http.StatusBadRequest)
		return
	}
	if req.Code == "" && req.BackupCode == "" {
		jsonError(w, "code or backup_code required", http.StatusBadRequest)
		return
	}

	claims, err := h.authService.TokenMgr.VerifyMFAToken(req.MFAToken)
	if err != nil {
		jsonError(w, "invalid or expired MFA token", http.StatusUnauthorized)
		return
	}
	// Read before the code is checked, so that completeLogin notices any change
	user, err := h.authService.UserStore.GetUserByID(r.Context(), claims.UserID)
	if err != nil {
		h.mfaError(w, err, http.StatusUnauthorized)
		return
	}
	if !claims.IsForPasswordOf(user) {
		jsonError(w, "invalid or expired MFA token", http.StatusUnauthorized)
		return
	}
	if err := h.authService.MFA.Challenge(r.Context(), user.ID, req.Code, req.BackupCode); err != nil {
		h.mfaError(w, err, http.StatusUnauthorized)
		return
	}
	h.completeLogin(w, r, user)
}
