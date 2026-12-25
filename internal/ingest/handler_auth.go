package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/httpx"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	AuditLog    *auth.AuditLogger  // audit logging
	APIKeyStore auth.ApiKeyStore   // API key store for machine identities
	Setup       *auth.SetupManager // first-run setup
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

type setupResponse struct {
	User        userResponse `json:"user"`
	App         setupApp     `json:"app"`
	APIKey      string       `json:"api_key"`
	AccessToken string       `json:"access_token,omitempty"`
}

type setupApp struct {
	ID    string `json:"id"`
	AppID string `json:"app_id"`
	Name  string `json:"name"`
}

// ---- handlers ----

// handleSetupStatus reports whether first-run setup is still required.
// GET /api/v1/setup/status — public, no auth required.
func (h *QueryHandler) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() || h.authService.Setup == nil {
		// No auth service means we can't check — treat as setup not required
		writeJSON(w, map[string]bool{"needs_setup": false})
		return
	}
	needed, err := h.authService.Setup.IsSetupRequired(r.Context())
	if err != nil {
		h.serverError(w, "setup status check failed", err)
		return
	}
	writeJSON(w, map[string]bool{"needs_setup": needed})
}

// handleSetup creates the first admin, app and API key, and signs the admin in.
// POST /api/v1/auth/setup — public, but needs the code from the log.
func (h *QueryHandler) handleSetup(w http.ResponseWriter, r *http.Request) {
	if !h.authAvailable() || h.authService.Setup == nil {
		jsonError(w, "auth service unavailable", http.StatusServiceUnavailable)
		return
	}

	var req auth.SetupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		badBody(w, err)
		return
	}

	done, err := h.authService.Setup.PerformSetup(r.Context(), &req)
	switch {
	case errors.Is(err, auth.ErrSetupDone):
		jsonError(w, auth.ErrSetupDone.Error(), http.StatusConflict)
		return
	case errors.Is(err, auth.ErrSetupCode):
		h.log.Warn("setup refused: the code is missing or wrong", zap.String("ip", httpx.RequestIP(r)))
		jsonError(w, auth.ErrSetupCode.Error()+"; it is in the log of this server, from its last start", http.StatusForbidden)
		return
	case err != nil:
		h.accountError(w, "setup failed", err)
		return
	}
	h.audit(r, func(ctx context.Context, log *auth.AuditLogger) error {
		return log.LogAction(ctx, auth.ActionUserCreate, "user", map[string]any{"actor": "setup",
			"user_id": done.User.ID.String(), "email": done.User.Email, "app_id": done.App.AppID, "ip": httpx.RequestIP(r)})
	})

	// Sign the user in. If that fails, setup is still done and the API key below
	// is shown only once, so answer without a token: the user can log in.
	accessToken, _, err := h.startSession(w, r, done.User)
	if err != nil {
		h.log.Warn("no session after setup", zap.Error(err))
	}

	writeJSON(w, setupResponse{
		User:        toUserResponse(done.User),
		App:         setupApp{ID: done.App.ID.String(), AppID: done.App.AppID, Name: done.App.Name},
		APIKey:      done.APIKey,
		AccessToken: accessToken,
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
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		badBody(w, err)
		return
	}
	if req.Email == "" {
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

	baseURL := h.cookies.PublicURL
	if baseURL == "" {
		baseURL = "http://" + r.Host
	}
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
		badBody(w, err)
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
		badBody(w, err)
		return
	}
	if req.Email == "" || req.Password == "" {
		jsonError(w, "email and password required", http.StatusBadRequest)
		return
	}

	user, err := h.authService.UserSvc.AuthenticateUser(r.Context(), req.Email, req.Password, httpx.RequestIP(r))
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
		r.Context(), authenticated, r.UserAgent(), httpx.RequestIP(r))
	if err != nil {
		return "", nil, err
	}
	accessToken, err := h.issueTokens(w, user, sess, refreshToken)
	return accessToken, user, err
}

// issueTokens sets the refresh cookie and returns an access token.
func (h *QueryHandler) issueTokens(w http.ResponseWriter, user *auth.User, sess *auth.Session, refreshToken string) (string, error) {
	perms := auth.NewPermissionChecker().GetPermissionsForRole(user.Role)
	accessToken, err := h.authService.TokenMgr.IssueAccessToken(
		user.ID, user.Email, user.DisplayName, user.Role, perms, sess.ID)
	if err != nil {
		return "", err
	}
	http.SetCookie(w, h.cookies.RefreshCookie(refreshToken, time.Until(time.Unix(sess.ExpiresAt, 0))))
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

// dbError answers a request that failed in Postgres, or that InTxAs has refused.
func (h *QueryHandler) dbError(w http.ResponseWriter, what string, err error) {
	var pgErr *pgconn.PgError
	var scanErr pgx.ScanArgError
	switch {
	case errors.Is(err, auth.ErrNotPermitted):
		h.log.Warn(what, zap.Error(err))
		jsonError(w, "forbidden", http.StatusForbidden)
	case errors.Is(err, auth.ErrInvalidValue):
		h.log.Info(what, zap.Error(err))
		jsonError(w, "invalid value in the request", http.StatusBadRequest)
	// Postgres has answered. Unless it is about a connection (class 08), resources
	// (53) or an operator (57), trying again does not help
	case errors.As(err, &scanErr), errors.As(err, &pgErr) && !slices.Contains([]string{"08", "53", "57"}, pgErr.Code[:min(2, len(pgErr.Code))]):
		h.log.Error(what, zap.Error(err))
		jsonError(w, "internal error", http.StatusInternalServerError)
	default:
		h.serverError(w, what, err)
	}
}

// notFound reports whether err means that there is no row with the ID in the path,
// which can also be because it is not a valid ID.
func notFound(err error) bool {
	return errors.Is(err, pgx.ErrNoRows) || errors.Is(err, auth.ErrInvalidValue)
}

// changeAs runs a statement for the user who sent the request, if they still have
// the permission, and returns how many rows it has changed. It answers the request
// itself if it reports false.
func (h *QueryHandler) changeAs(w http.ResponseWriter, r *http.Request, db *auth.LimitedPool, permission, what, sql string, args ...any) (int64, bool) {
	actorID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return 0, false
	}
	var changed int64
	err := db.InTxAs(r.Context(), actorID, permission, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, sql, args...)
		changed = tag.RowsAffected()
		return err
	})
	if err != nil {
		h.dbError(w, what, err)
		return 0, false
	}
	return changed, true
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
		h.authService.AuditLog.LogLogin(r.Context(), user.ID, true, httpx.RequestIP(r))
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

	token := h.cookies.ReadRefresh(r)
	if token == "" {
		jsonError(w, "missing refresh token", http.StatusUnauthorized)
		return
	}

	next, sess, user, err := h.authService.SessionMgr.Refresh(r.Context(), token)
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
	accessToken, err := h.issueTokens(w, user, sess, next)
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

// handleLogout ends the session of the refresh cookie, and that of the access token
// if there is a valid one. It needs only one of them, as an access token has often
// expired by the time somebody signs out. Each proves that the session is theirs.
// POST /api/v1/auth/logout — no login required.
func (h *QueryHandler) handleLogout(w http.ResponseWriter, r *http.Request) {
	// 200 whether or not there was a session, so as not to reveal it. But if one
	// may go on, the user has to know.
	var failed error
	if h.authAvailable() {
		if token := h.cookies.ReadRefresh(r); token != "" {
			failed = h.authService.SessionMgr.RevokeByRefreshToken(r.Context(), token)
		}
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), auth.BearerScheme+" "); ok && failed == nil {
			if claims, err := h.authService.TokenMgr.VerifyAccessToken(token); err == nil {
				err := h.authService.SessionMgr.Revoke(r.Context(), claims.UserID, claims.SessionID)
				if err != nil && !errors.Is(err, auth.ErrSessionInvalid) {
					failed = err
				}
			}
		}
	}

	if failed != nil {
		// The cookie stays, because trying again needs it to end the session
		h.serverError(w, "logout failed", failed)
		return
	}
	http.SetCookie(w, h.cookies.ClearRefreshCookie())
	writeJSON(w, map[string]string{"status": "logged out"})
}

// ---- helpers ----

// handleCSRFToken returns the token that CSRFMiddleware has put in the header, and
// in the cookie if there was none.
// GET /api/v1/auth/csrf-token
func (h *QueryHandler) handleCSRFToken(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]string{"csrf_token": w.Header().Get("X-CSRF-Token")})
}

// writeJSON serialises v as JSON with 200 OK. Used by handlers that always succeed.
func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(v)
}
