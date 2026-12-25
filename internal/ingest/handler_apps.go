package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"

	"github.com/argusxdr/argus/internal/auth"
)

type appView struct {
	ID          uuid.UUID `json:"id"`
	AppID       string    `json:"app_id"` // what signals carry
	Name        string    `json:"name"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// appKeyView is a key of an app, without the key itself.
type appKeyView struct {
	ID         uuid.UUID  `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Scopes     []string   `json:"scopes"`
	Active     bool       `json:"active"` // whether its owner is; otherwise the key does not work
	LastUsedAt *time.Time `json:"last_used_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

// handleListApps lists all apps.
// GET /api/v1/apps
func (h *QueryHandler) handleListApps(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		jsonError(w, "storage unavailable", http.StatusServiceUnavailable)
		return
	}
	rows, err := h.pool.Query(r.Context(), `
		SELECT id, app_id, name, COALESCE(description, ''), created_at, updated_at
		FROM apps ORDER BY created_at DESC, id`)
	if err != nil {
		h.dbError(w, "failed to list apps", err)
		return
	}
	defer rows.Close()

	apps := []appView{}
	for rows.Next() {
		var a appView
		if err := rows.Scan(&a.ID, &a.AppID, &a.Name, &a.Description, &a.CreatedAt, &a.UpdatedAt); err != nil {
			h.dbError(w, "failed to list apps", err)
			return
		}
		apps = append(apps, a)
	}
	if err := rows.Err(); err != nil {
		h.dbError(w, "failed to list apps", err)
		return
	}
	writeJSON(w, map[string]any{"apps": apps})
}

// suggestAppID makes an ID out of the name of an app: "My App!" becomes "my-app".
// The result is not valid if the name has too few letters and digits for that.
func suggestAppID(name string) string {
	words := strings.FieldsFunc(strings.ToLower(name), func(c rune) bool {
		return (c < 'a' || c > 'z') && (c < '0' || c > '9')
	})
	id := strings.Join(words, "-")
	return strings.TrimRight(id[:min(len(id), 63)], "-")
}

// handleCreateApp creates an app and a first key for it, which may send signals.
// Without app_id the ID is made out of the name.
// POST /api/v1/apps
func (h *QueryHandler) handleCreateApp(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		jsonError(w, "storage unavailable", http.StatusServiceUnavailable)
		return
	}
	actorID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		Name        string `json:"name"`
		AppID       string `json:"app_id"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		badBody(w, err)
		return
	}
	if req.Name = strings.TrimSpace(req.Name); req.Name == "" {
		jsonError(w, "name is required", http.StatusBadRequest)
		return
	}
	if req.AppID == "" {
		req.AppID = suggestAppID(req.Name)
	}
	if !auth.ValidAppID(req.AppID) {
		jsonError(w, "app_id must have 2 to 63 characters: a-z, 0-9 and hyphens, but no hyphen at the start", http.StatusBadRequest)
		return
	}

	key, fullKey, err := auth.NewAPIKey(actorID, req.AppID, req.Name, []string{auth.ScopeSignalsWrite})
	if err != nil {
		h.serverError(w, "failed to generate api key", err)
		return
	}
	id := uuid.New()
	err = h.pool.InTxAs(r.Context(), actorID, auth.PermAppsManage, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO apps (id, app_id, name, description, owner_id) VALUES ($1, $2, $3, $4, $5)`,
			id, req.AppID, req.Name, req.Description, actorID); err != nil {
			return err
		}
		return auth.InsertAPIKey(ctx, tx, key)
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "apps_app_id_key" {
		jsonError(w, "another app has this app_id, choose a different one", http.StatusConflict)
		return
	}
	if err != nil {
		h.dbError(w, "failed to create app", err)
		return
	}

	h.log.Info("app created", zap.String("app_id", req.AppID), zap.Stringer("key_id", key.ID), zap.Stringer("by", actorID))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, map[string]any{
		"id":             id,
		"app_id":         req.AppID,
		"name":           req.Name,
		"description":    req.Description,
		"api_key":        fullKey, // returned ONCE at creation
		"api_key_prefix": key.KeyPrefix,
		"key_id":         key.ID,
	})
}

// handleGetAppKey lists the keys of an app that are not revoked, whoever they belong
// to. Their IDs are what rotating takes.
// GET /api/v1/apps/{id}/key
func (h *QueryHandler) handleGetAppKey(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		jsonError(w, "storage unavailable", http.StatusServiceUnavailable)
		return
	}
	id := chi.URLParam(r, "id")
	var appID string
	err := h.pool.QueryRow(r.Context(), `SELECT app_id FROM apps WHERE id = $1`, id).Scan(&appID)
	if notFound(err) {
		jsonError(w, "app not found", http.StatusNotFound)
		return
	}
	if err != nil {
		h.dbError(w, "failed to read app", err)
		return
	}
	rows, err := h.pool.Query(r.Context(), `
		SELECT id, name, key_prefix, scopes,
			EXISTS (SELECT 1 FROM users WHERE users.id = api_keys.user_id AND users.status = 'active'),
			last_used_at, expires_at, created_at
		FROM api_keys WHERE app_id = $1 AND revoked_at IS NULL ORDER BY created_at DESC, id`, appID)
	if err != nil {
		h.dbError(w, "failed to list the keys of an app", err)
		return
	}
	defer rows.Close()
	keys := []appKeyView{}
	for rows.Next() {
		var k appKeyView
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &k.Scopes, &k.Active, &k.LastUsedAt, &k.ExpiresAt, &k.CreatedAt); err != nil {
			h.dbError(w, "failed to list the keys of an app", err)
			return
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		h.dbError(w, "failed to list the keys of an app", err)
		return
	}
	writeJSON(w, map[string]any{"id": id, "app_id": appID, "keys": keys})
}

// handleRotateAppKey replaces one key of an app: the new one has the same name,
// scopes and expiry, and belongs to whoever rotates. Other keys go on working.
// POST /api/v1/apps/{id}/key/rotate {"key_id": "..."}
func (h *QueryHandler) handleRotateAppKey(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		jsonError(w, "storage unavailable", http.StatusServiceUnavailable)
		return
	}
	actorID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		jsonError(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		KeyID uuid.UUID `json:"key_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		badBody(w, err)
		return
	}
	if req.KeyID == uuid.Nil {
		jsonError(w, "key_id is required: the ID of the key to replace", http.StatusBadRequest)
		return
	}
	key, fullKey, err := auth.NewAPIKey(actorID, "", "", nil)
	if err != nil {
		h.serverError(w, "failed to generate api key", err)
		return
	}
	id := chi.URLParam(r, "id")
	err = h.pool.InTxAs(r.Context(), actorID, auth.PermAppsManage, func(ctx context.Context, tx pgx.Tx) error {
		// Of two at once the second waits here, and then finds the key revoked
		err := tx.QueryRow(ctx, `
			UPDATE api_keys SET revoked_at = now()
			WHERE id = $1 AND app_id = (SELECT app_id FROM apps WHERE id = $2)
				AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now())
			RETURNING app_id, name, scopes, expires_at`, req.KeyID, id).
			Scan(&key.AppID, &key.Name, &key.Scopes, &key.ExpiresAt)
		if err != nil {
			return err
		}
		return auth.InsertAPIKey(ctx, tx, key)
	})
	if notFound(err) {
		jsonError(w, "this app has no such key in use", http.StatusNotFound)
		return
	}
	if err != nil {
		h.dbError(w, "failed to rotate app key", err)
		return
	}

	h.log.Info("app key rotated", zap.String("app_id", key.AppID), zap.Stringer("revoked", req.KeyID),
		zap.Stringer("key_id", key.ID), zap.Stringer("by", actorID))
	writeJSON(w, map[string]any{
		"id":             id,
		"app_id":         key.AppID,
		"api_key":        fullKey, // returned ONCE
		"api_key_prefix": key.KeyPrefix,
		"key_id":         key.ID,
		"revoked_key_id": req.KeyID,
	})
}
