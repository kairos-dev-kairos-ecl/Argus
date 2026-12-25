//go:build integration

package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/internal/auth"
)

// A server trusts a session for up to 30 seconds, and a token for as long as it
// is valid. Changes must not depend on either.
func TestWrites_NeedAnActorWhoIsStillAllowed(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		change  string // to the actor, after the server has got to know them
		allowed map[string]bool
	}{
		"unchanged":   {"SELECT $1::uuid", map[string]bool{"rules": true, "alerts": true}},
		"deactivated": {"UPDATE users SET status = 'deactivated' WHERE id = $1", nil},
		"analyst":     {"UPDATE users SET role = 'analyst' WHERE id = $1", map[string]bool{"alerts": true}},
		"viewer":      {"UPDATE users SET role = 'viewer' WHERE id = $1", nil},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMFAEnv(t)
			token := e.login()
			send := func(method, path string) int {
				body, err := json.Marshal(map[string]any{"name": "changed", "tier": 1, "severity": 1,
					"action": map[string]any{"title": "t"}})
				require.NoError(t, err)
				req := httptest.NewRequest(method, "/api/v1/"+path, bytes.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+token)
				w := httptest.NewRecorder()
				e.h.ServeHTTP(w, req)
				t.Logf("%s %s: %d %s", method, path, w.Code, w.Body)
				return w.Code
			}
			require.Equal(t, http.StatusOK, send("GET", "alerts"))

			// The migrations do not make the columns that these handlers use
			_, err := e.db.Exec(ctx, `
				DROP TABLE detection_rules CASCADE;
				CREATE TABLE detection_rules (id text PRIMARY KEY, name text, description text, tier int, enabled bool,
					config jsonb, created_at timestamptz, updated_at timestamptz);
				INSERT INTO detection_rules (id, name) VALUES ('updated', 'old'), ('deleted', 'old')`)
			require.NoError(t, err)
			alert, incident, resolved := uuid.New(), uuid.New(), uuid.New()
			_, err = e.db.Exec(ctx, `
				INSERT INTO alerts (id, rule_id, app_id, fingerprint, severity, layer, category, title, signal_ids, signal_count, status, first_seen_at, last_seen_at)
				VALUES ($1, 'r', 'a', 'f', 1, 1, 'c', 't', '{}', 1, 'open', now(), now())`, alert)
			require.NoError(t, err)
			for _, id := range []uuid.UUID{incident, resolved} {
				_, err = e.db.Exec(ctx, `
					INSERT INTO incidents (id, title, severity, app_id, status, alert_ids) VALUES ($1, 't', '1', 'a', 'open', '{}')`, id)
				require.NoError(t, err)
			}
			_, err = e.db.Exec(ctx, tc.change, e.userID)
			require.NoError(t, err)

			for _, w := range []struct{ kind, method, path, unchanged string }{
				{"alerts", "POST", "alerts/" + alert.String() + "/acknowledge",
					"SELECT status = 'open' FROM alerts WHERE id = '" + alert.String() + "'"},
				{"alerts", "POST", "incidents/" + incident.String() + "/acknowledge",
					"SELECT status = 'open' FROM incidents WHERE id = '" + incident.String() + "'"},
				{"alerts", "POST", "incidents/" + resolved.String() + "/resolve",
					"SELECT status = 'open' FROM incidents WHERE id = '" + resolved.String() + "'"},
				{"rules", "POST", "rules", "SELECT count(*) = 2 FROM detection_rules"},
				{"rules", "PUT", "rules/updated", "SELECT name = 'old' FROM detection_rules WHERE id = 'updated'"},
				{"rules", "DELETE", "rules/deleted", "SELECT count(*) = 1 FROM detection_rules WHERE id = 'deleted'"},
			} {
				code := send(w.method, w.path)
				var unchanged bool
				require.NoError(t, e.db.QueryRow(ctx, w.unchanged).Scan(&unchanged))
				if tc.allowed[w.kind] {
					assert.Contains(t, []int{http.StatusOK, http.StatusCreated}, code, w.path)
				} else {
					assert.Equal(t, http.StatusForbidden, code, w.path)
				}
				assert.Equal(t, !tc.allowed[w.kind], unchanged, w.path)
			}
		})
	}
}

func TestReads_BadIDsAreNotFound(t *testing.T) {
	e := newMFAEnv(t)
	token := e.login()
	for _, path := range []string{"alerts/nonsense", "alerts/" + uuid.NewString(), "incidents/nonsense", "incidents/" + uuid.NewString()} {
		req := httptest.NewRequest("GET", "/api/v1/"+path, nil)
		req.Header.Set("Authorization", auth.BearerScheme+" "+token)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusNotFound, w.Code, path)
	}
}
