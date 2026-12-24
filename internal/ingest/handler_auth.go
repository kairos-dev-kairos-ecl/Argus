package ingest

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

// AuthService is a convenience facade holding all auth subsystem components.
// Injected into QueryHandler via SetAuthService.
type AuthService struct {
	UserSvc     *auth.UserService // AuthenticateUser, CreateUser
	UserStore   auth.UserStore    // ListUsers, GetUserByID
	MFA         *auth.MFAService
	SessionMgr  *auth.SessionManager // starts and ends sessions
	Sessions    *auth.SessionChecker // checks them; Invalidate after a change that ends some
	TokenMgr    *auth.TokenManager
	AuditLog    *auth.AuditLogger // audit logging
	APIKeyStore auth.ApiKeyStore  // API key store for machine identities
}

// ---- request/response types ----

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type loginResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"` // seconds
	TokenType   string `json:"token_type"`
}

type setupRequest struct {
	Email        string `json:"email"`
	Password     string `json:"password"`
	DisplayName  string `json:"display_name"`
	InstanceName string `json:"instance_name"`
	AppName      string `json:"app_name"`
}

// ---- handlers ----

// handleSetupStatus reports whether first-run setup is still required.
// GET /api/v1/setup/status — public, no auth required.
func (h *QueryHandler) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() {
		// No auth service means we can't check — treat as setup not required
		writeJSON(w, map[string]bool{"needs_setup": false})
		return
	}
	sm := auth.NewSetupManager(h.authService.UserSvc, h.authService.UserStore)
	needed, err := sm.IsSetupRequired(r.Context())
	if err != nil {
		h.serverError(w, "setup status check failed", err)
		return
	}
	writeJSON(w, map[string]bool{"needs_setup": needed})
}

func (h *QueryHandler) handleSetup(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() {
		jsonError(w, "auth service unavailable", http.StatusServiceUnavailable)
		return
	}

	var req setupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	sm := auth.NewSetupManager(h.authService.UserSvc, h.authService.UserStore)
	required, err := sm.IsSetupRequired(r.Context())
	if err != nil {
		h.serverError(w, "setup check failed", err)
		return
	}
	if !required {
		jsonError(w, "setup already completed", http.StatusConflict)
		return
	}

	setupResp, err := sm.PerformSetup(r.Context(), &auth.SetupRequest{
		Email:        req.Email,
		Password:     req.Password,
		DisplayName:  req.DisplayName,
		InstanceName: req.InstanceName,
		AppName:      req.AppName,
	})
	if err != nil {
		h.accountError(w, "setup failed", err)
		return
	}

	// Sign the user in. If that fails, setup is still done and the API key below
	// is shown only once, so answer without a token: the user can log in.
	accessToken, _, err := h.startSession(w, r, setupResp.User)
	if err != nil {
		h.log.Warn("no session after setup", zap.Error(err))
	}

	type setupWithToken struct {
		User        userResponse           `json:"user"`
		App         map[string]interface{} `json:"app"`
		APIKey      string                 `json:"api_key"`
		AccessToken string                 `json:"access_token,omitempty"`
		Message     string                 `json:"message"`
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(setupWithToken{
		User:        toUserResponse(setupResp.User),
		App:         setupResp.App,
		APIKey:      setupResp.APIKey,
		AccessToken: accessToken,
		Message:     setupResp.Message,
	})
}

// ---- invite handlers ----

type inviteCreateRequest struct {
	Email string `json:"email"`
	Role  string `json:"role"`
}

type inviteAcceptRequest struct {
	DisplayName string `json:"display_name"`
	Password    string `json:"password"`
}

// handleInviteCreate creates an invite for a new user.
// POST /api/v1/users/invite — requires admin JWT.
func (h *QueryHandler) handleInviteCreate(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() || h.pool == nil {
		jsonError(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}

	var req inviteCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Email == "" {
		jsonError(w, "email and role required", http.StatusBadRequest)
		return
	}
	if req.Role == "" {
		req.Role = "analyst"
	}

	// Get the inviting admin's ID from the JWT claims in context.
	callerID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// Accepting it would fail
	existing, err := h.authService.UserStore.GetUserByEmail(r.Context(), req.Email)
	if err == nil && existing != nil {
		err = auth.ErrEmailTaken
	}
	if err != nil {
		h.accountError(w, "create invite failed", err)
		return
	}

	store := auth.NewPgInviteStore(h.pool)
	svc := auth.NewInviteService(store, h.authService.UserSvc)

	rawToken, invite, err := svc.CreateInvite(r.Context(), req.Email, req.Role, callerID)
	if err != nil {
		h.accountError(w, "create invite failed", err)
		return
	}

	// Build shareable URL using server.base_url config or Host header fallback.
	baseURL := fmt.Sprintf("http://%s", r.Host)
	inviteURL := fmt.Sprintf("%s/accept-invite?token=%s", baseURL, rawToken)

	writeJSON(w, map[string]interface{}{
		"invite_url": inviteURL,
		"token":      rawToken,
		"expires_at": invite.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// handleInviteGet validates an invite token and returns the associated email/role.
// GET /api/v1/invite/{token} — public.
func (h *QueryHandler) handleInviteGet(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		writeJSON(w, map[string]interface{}{"valid": false, "reason": "service unavailable"})
		return
	}

	rawToken := chi.URLParam(r, "token")
	if rawToken == "" {
		writeJSON(w, map[string]interface{}{"valid": false, "reason": "missing token"})
		return
	}

	store := auth.NewPgInviteStore(h.pool)
	svc := auth.NewInviteService(store, h.authService.UserSvc)

	invite, err := svc.GetByToken(r.Context(), rawToken)
	var input *auth.InputError
	if errors.As(err, &input) {
		writeJSON(w, map[string]interface{}{"valid": false, "reason": input.Reason})
		return
	}
	if err != nil {
		h.serverError(w, "get invite failed", err)
		return
	}

	writeJSON(w, map[string]interface{}{
		"valid": true,
		"email": invite.Email,
		"role":  invite.Role,
	})
}

// handleInviteAccept completes invite acceptance: creates the user account and issues a JWT.
// POST /api/v1/invite/{token}/accept — public.
func (h *QueryHandler) handleInviteAccept(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() || h.pool == nil {
		jsonError(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}

	rawToken := chi.URLParam(r, "token")
	if rawToken == "" {
		jsonError(w, "missing token", http.StatusBadRequest)
		return
	}

	var req inviteAcceptRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.DisplayName == "" || req.Password == "" {
		jsonError(w, "display_name and password required", http.StatusBadRequest)
		return
	}

	store := auth.NewPgInviteStore(h.pool)
	svc := auth.NewInviteService(store, h.authService.UserSvc)

	user, err := svc.AcceptInvite(r.Context(), rawToken, req.DisplayName, req.Password)
	if err != nil {
		h.accountError(w, "accept invite failed", err)
		return
	}

	accessToken, user, err := h.startSession(w, r, user)
	if err != nil {
		h.sessionFailed(w, err)
		return
	}

	writeJSON(w, map[string]interface{}{
		"access_token": accessToken,
		"user":         toUserResponse(user),
	})
}

func (h *QueryHandler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() {
		jsonError(w, "auth service unavailable", http.StatusServiceUnavailable)
		return
	}

	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.Email == "" || req.Password == "" {
		jsonError(w, "email and password required", http.StatusBadRequest)
		return
	}

	user, err := h.authService.UserSvc.AuthenticateUser(r.Context(), req.Email, req.Password, getIP(r))
	if errors.Is(err, auth.ErrInvalidCredentials) {
		// The reason is for the log only, or anybody could find out who has an account
		h.log.Info("login refused", zap.Error(err))
		jsonError(w, "invalid credentials", http.StatusUnauthorized)
		return
	}
	if err != nil {
		h.serverError(w, "login failed", err)
		return
	}

	// If MFA is enabled, issue an MFA token instead of full access token
	if user.MFAEnabled {
		mfaToken, err := h.authService.TokenMgr.IssueMFAToken(user)
		if err != nil {
			h.log.Error("failed to issue MFA token", zap.Error(err))
			jsonError(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(map[string]any{
			"mfa_required": true,
			"mfa_token":    mfaToken,
		})
		return
	}

	h.completeLogin(w, r, user)
}

// startSession saves a session for a user who has proved every factor, sets its
// refresh cookie, and returns an access token and the user as it is now.
// authenticated is the user as read when that was checked. The error is
// auth.ErrInvalidCredentials if the account has changed since; no cookie is set
// if there is an error.
func (h *QueryHandler) startSession(w http.ResponseWriter, r *http.Request, authenticated *auth.User) (string, *auth.User, error) {
	refreshToken, sess, user, err := h.authService.SessionMgr.CreateSession(
		r.Context(), authenticated, r.UserAgent(), getIP(r))
	if err != nil {
		return "", nil, err
	}
	accessToken, err := h.issueTokens(w, r, user, sess, refreshToken)
	return accessToken, user, err
}

// issueTokens sets the refresh cookie and returns an access token.
func (h *QueryHandler) issueTokens(w http.ResponseWriter, r *http.Request, user *auth.User, sess *auth.Session, refreshToken string) (string, error) {
	perms := auth.NewPermissionChecker().GetPermissionsForRole(user.Role)
	accessToken, err := h.authService.TokenMgr.IssueAccessToken(
		user.ID, user.Email, user.DisplayName, user.Role, perms, sess.ID)
	if err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "refresh_token",
		Value:    refreshToken,
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   max(1, int(sess.ExpiresAt-time.Now().Unix())),
	})
	return accessToken, nil
}

// serverError answers a request that failed for no fault of the client. Only if
// Postgres does not answer is it worth trying again, which 503 says.
func (h *QueryHandler) serverError(w http.ResponseWriter, what string, err error) {
	h.log.Error(what, zap.Error(err))
	if errors.Is(err, auth.ErrAuthUnavailable) {
		jsonError(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	jsonError(w, "internal error", http.StatusInternalServerError)
}

// sessionFailed answers a request for which startSession returned err.
func (h *QueryHandler) sessionFailed(w http.ResponseWriter, err error) {
	if errors.Is(err, auth.ErrInvalidCredentials) {
		jsonError(w, "invalid credentials", http.StatusUnauthorized)
		return
	}
	h.serverError(w, "failed to start a session", err)
}

// completeLogin answers a user who has proved every factor with an access token
// and a refresh cookie. See startSession for authenticated.
func (h *QueryHandler) completeLogin(w http.ResponseWriter, r *http.Request, authenticated *auth.User) {
	accessToken, user, err := h.startSession(w, r, authenticated)
	if err != nil {
		h.sessionFailed(w, err)
		return
	}
	if h.authService.AuditLog != nil {
		h.authService.AuditLog.LogLogin(r.Context(), user.ID, true, getIP(r))
	}
	writeJSON(w, loginResponse{
		AccessToken: accessToken,
		ExpiresIn:   int((15 * time.Minute).Seconds()),
		TokenType:   "Bearer",
	})
}

func (h *QueryHandler) handleRefreshToken(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() {
		jsonError(w, "auth service unavailable", http.StatusServiceUnavailable)
		return
	}

	cookie, err := r.Cookie("refresh_token")
	if err != nil || cookie.Value == "" {
		jsonError(w, "missing refresh token", http.StatusUnauthorized)
		return
	}

	next, sess, user, err := h.authService.SessionMgr.Refresh(r.Context(), cookie.Value)
	if errors.Is(err, auth.ErrSessionInvalid) {
		var reused *auth.RefreshTokenReusedError
		if errors.As(err, &reused) {
			h.log.Warn("old refresh token used again, session revoked",
				zap.String("session_id", reused.SessionID), zap.String("user_id", reused.UserID))
		}
		jsonError(w, "invalid refresh token", http.StatusUnauthorized)
		return
	}
	if err != nil {
		h.serverError(w, "refresh failed", err)
		return
	}
	accessToken, err := h.issueTokens(w, r, user, sess, next)
	if err != nil {
		h.serverError(w, "failed to issue access token", err)
		return
	}
	writeJSON(w, loginResponse{
		AccessToken: accessToken,
		ExpiresIn:   int((15 * time.Minute).Seconds()),
		TokenType:   "Bearer",
	})
}

func (h *QueryHandler) handleLogout(w http.ResponseWriter, r *http.Request) {
	// 200 whether or not there was a session, so as not to reveal it. But if one
	// may go on, the user has to know.
	var failed error
	if h.authAvailable() {
		if cookie, err := r.Cookie("refresh_token"); err == nil && cookie.Value != "" {
			failed = h.authService.SessionMgr.RevokeByRefreshToken(r.Context(), cookie.Value)
		}
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), auth.BearerScheme+" "); ok && failed == nil {
			// An expired token will do: it still names the session to end
			if claims, err := h.authService.TokenMgr.VerifyTokenSignature(token); err == nil && claims.SessionID != "" {
				err := h.authService.SessionMgr.Revoke(r.Context(), claims.UserID, claims.SessionID)
				if err != nil && !errors.Is(err, auth.ErrSessionInvalid) {
					failed = err
				}
			}
		}
	}

	http.SetCookie(w, &http.Cookie{
		Name:   "refresh_token",
		Value:  "",
		Path:   "/",
		MaxAge: -1,
	})
	if failed != nil {
		h.serverError(w, "logout failed", failed)
		return
	}
	writeJSON(w, map[string]string{"status": "logged out"})
}

// ---- helpers ----

func getIP(r *http.Request) string {
	var ip string
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		ip = xff
	} else if xri := r.Header.Get("X-Real-IP"); xri != "" {
		ip = xri
	} else {
		ip = r.RemoteAddr
	}

	// Safeguard against empty IP
	if len(ip) == 0 {
		return ""
	}

	// Strip port from IP:port format (required for PostgreSQL INET type)
	// Format is "IP:port", we only want the IP
	if idx := lastIndexOf(ip, ':'); idx > 0 {
		// Check if it's IPv6 (has multiple colons)
		if countChar(ip, ':') > 1 {
			// IPv6 address in brackets like [::1]:port, strip port
			if ip[0] == '[' && idx > 1 {
				return ip[1 : idx-1]
			}
			// IPv6 without brackets, return as-is
			return ip
		}
		// IPv4 address, strip port
		return ip[:idx]
	}
	return ip
}

// Helper functions for IP parsing
func lastIndexOf(s string, c byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == c {
			return i
		}
	}
	return -1
}

func countChar(s string, c byte) int {
	count := 0
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			count++
		}
	}
	return count
}

func (h *QueryHandler) handleCSRFToken(w http.ResponseWriter, r *http.Request) {
	// This handler is called AFTER CSRFMiddleware has set the cookie and header
	// Extract the csrf_token cookie or generate one if absent
	cookie, err := r.Cookie("csrf_token")
	var tokenValue string

	if err != nil || cookie.Value == "" {
		// Generate new token
		token, err := auth.GenerateCSRFToken()
		if err != nil {
			jsonError(w, "csrf token generation failed", http.StatusInternalServerError)
			return
		}
		tokenValue = token

		// Set cookie
		http.SetCookie(w, &http.Cookie{
			Name:     "csrf_token",
			Value:    tokenValue,
			Path:     "/api/v1/auth",
			HttpOnly: false,
			Secure:   r.TLS != nil,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   12 * 3600,
		})
	} else {
		tokenValue = cookie.Value
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{
		"csrf_token": tokenValue,
	})
}

// writeJSON serialises v as JSON with 200 OK. Used by handlers that always succeed.
func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(v)
}
