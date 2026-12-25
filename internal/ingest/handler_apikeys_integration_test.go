//go:build integration

package ingest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/metrics"
	"github.com/argusxdr/argus/internal/server"
	"github.com/argusxdr/argus/internal/storage"
	"github.com/argusxdr/argus/internal/testdb"
)

// keyEnv is an mfaEnv whose user is signed in.
type keyEnv struct {
	*mfaEnv
	token string
}

func newKeyEnv(t *testing.T) *keyEnv {
	e := newMFAEnv(t)
	return &keyEnv{e, e.login()}
}

func (e *keyEnv) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.db.Exec(context.Background(), sql, args...)
	require.NoError(e.t, err)
}

func (e *keyEnv) count(sql string, args ...any) (n int) {
	e.t.Helper()
	require.NoError(e.t, e.db.QueryRow(context.Background(), "SELECT count(*) FROM "+sql, args...).Scan(&n))
	return n
}

// call sends a request as the user and returns the status and the decoded body.
func (e *keyEnv) call(method, path string, body any) (int, map[string]any) {
	e.t.Helper()
	sent, err := json.Marshal(body)
	require.NoError(e.t, err)
	req := httptest.NewRequest(method, "/api/v1/"+path, strings.NewReader(string(sent)))
	req.Header.Set("Authorization", "Bearer "+e.token)
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	var got map[string]any
	if strings.HasPrefix(w.Body.String(), "{") {
		require.NoError(e.t, json.Unmarshal(w.Body.Bytes(), &got))
	}
	return w.Code, got
}

type body = map[string]any

// sends sends a signal with the key and returns the status.
func (e *keyEnv) sends(key string) int {
	h := auth.APIKeyMiddleware(e.svc.APIKeyStore, auth.ScopeSignalsWrite)(
		http.HandlerFunc(NewHTTPReceiver(NewQueue(10, nil), nil, nil, nil).HandlePostSignals))
	req := httptest.NewRequest("POST", "/v1/signals", strings.NewReader(`{"signalId":"1","traceId":"t"}`))
	req.Header.Set("X-Argus-API-Key", key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code
}

func (e *keyEnv) createApp(name, appID string) body {
	e.t.Helper()
	code, app := e.call("POST", "apps", body{"name": name, "app_id": appID})
	require.Equal(e.t, http.StatusCreated, code, app)
	return app
}

func TestApps_KeyFromCreationWorks(t *testing.T) {
	e := newKeyEnv(t)
	app := e.createApp("My App", "chosen-id")
	assert.Equal(t, "chosen-id", app["app_id"])
	assert.Equal(t, http.StatusCreated, e.sends(app["api_key"].(string)))
	assert.Equal(t, 1, e.count("api_keys WHERE app_id = 'chosen-id' AND user_id = $1 AND scopes = '{signals:write}'", e.userID))
	assert.Zero(t, e.count("api_keys WHERE key_hash = $1", app["api_key"]), "the key itself is stored")

	// The ID is suggested from the name
	code, suggested := e.call("POST", "apps", body{"name": "  Checkout & Pay: v2! "})
	require.Equal(t, http.StatusCreated, code, suggested)
	assert.Equal(t, "checkout-pay-v2", suggested["app_id"])

	for name, tc := range map[string]struct {
		body body
		want int
	}{
		"ID taken":           {body{"name": "x", "app_id": "chosen-id"}, 409},
		"suggested ID taken": {body{"name": "Chosen ID"}, 409},
		"bad ID":             {body{"name": "x", "app_id": "Bad ID"}, 400},
		"no usable ID":       {body{"name": "日本"}, 400},
		"no name":            {body{"name": " ", "app_id": "fine"}, 400},
		"NUL in the name":    {body{"name": "a\x00b", "app_id": "fine"}, 400},
	} {
		code, got := e.call("POST", "apps", tc.body)
		assert.Equal(t, tc.want, code, "%s: %v", name, got)
	}
	assert.Equal(t, 2, e.count("apps"))
	assert.Equal(t, 2, e.count("api_keys"))

	code, list := e.call("GET", "apps", nil)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, list["apps"], 2)
	assert.Equal(t, "chosen-id", list["apps"].([]any)[1].(body)["app_id"])
}

func TestApps_RotationRevokesOnlyTheNamedKey(t *testing.T) {
	e := newKeyEnv(t)
	app, other := e.createApp("One", "app-one"), e.createApp("Two", "app-two")
	path := "apps/" + app["id"].(string) + "/key"
	code, second := e.call("POST", "api-keys", body{"name": "second", "app_id": "app-one", "scopes": []string{"signals:read", "signals:write"}})
	require.Equal(t, http.StatusCreated, code, second)

	for name, tc := range map[string]struct {
		body body
		want int
	}{
		"no key":            {body{}, 400},
		"not an ID":         {body{"key_id": "x"}, 400},
		"unknown key":       {body{"key_id": uuid.NewString()}, 404},
		"another app's key": {body{"key_id": other["key_id"]}, 404},
	} {
		code, got := e.call("POST", path+"/rotate", tc.body)
		assert.Equal(t, tc.want, code, "%s: %v", name, got)
	}
	require.Equal(t, 3, e.count("api_keys WHERE revoked_at IS NULL"))

	code, rotated := e.call("POST", path+"/rotate", body{"key_id": second["id"]})
	require.Equal(t, http.StatusOK, code, rotated)
	assert.Equal(t, http.StatusUnauthorized, e.sends(second["key"].(string)))
	for _, key := range []any{app["api_key"], other["api_key"], rotated["api_key"]} {
		assert.Equal(t, http.StatusCreated, e.sends(key.(string)))
	}
	assert.Equal(t, 1, e.count("api_keys WHERE id = $1 AND app_id = 'app-one' AND scopes = '{signals:read,signals:write}' AND name = 'second'", rotated["key_id"]))

	// At once, only one of them replaces the key
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Go(func() { codes[i], _ = e.call("POST", path+"/rotate", body{"key_id": rotated["key_id"]}) })
	}
	wg.Wait()
	counts := map[int]int{}
	for _, c := range codes {
		counts[c]++
	}
	assert.Equal(t, map[int]int{200: 1, 404: 7}, counts)

	code, keys := e.call("GET", path, nil)
	require.Equal(t, http.StatusOK, code, keys)
	assert.Equal(t, "app-one", keys["app_id"])
	assert.Len(t, keys["keys"], 2, "revoked keys and those of other apps are not listed")
	code, _ = e.call("GET", "apps/nonsense/key", nil)
	assert.Equal(t, http.StatusNotFound, code)
}

func TestAPIKeys_AreCheckedAtCreation(t *testing.T) {
	e := newKeyEnv(t)
	e.createApp("App", "my-app")
	before := e.count("api_keys")
	for name, change := range map[string]body{
		"no app": {"app_id": ""}, "unknown app": {"app_id": "nope"}, "other letter case": {"app_id": "My-App"},
		"NUL": {"app_id": "a\x00"}, "no scopes": {"scopes": nil}, "empty scopes": {"scopes": []string{}},
		"unknown scope": {"scopes": []string{"signals:write", "admin"}}, "scope with a space": {"scopes": []string{"signals:write "}},
		"no name": {"name": ""}, "expired": {"expires_at": time.Now().Add(-time.Minute)},
	} {
		req := body{"name": "k", "app_id": "my-app", "scopes": []string{"signals:write"}}
		for k, v := range change {
			req[k] = v
		}
		code, got := e.call("POST", "api-keys", req)
		assert.Equal(t, http.StatusBadRequest, code, "%s: %v", name, got)
		assert.NotContains(t, got["error"], "SQL")
	}
	assert.Equal(t, before, e.count("api_keys"))

	expires := time.Now().Add(time.Hour).Truncate(time.Second)
	code, made := e.call("POST", "api-keys", body{"name": "k", "app_id": "my-app", "expires_at": expires,
		"scopes": []string{"signals:write", "signals:write"}})
	require.Equal(t, http.StatusCreated, code, made)
	assert.Equal(t, 1, e.count("api_keys WHERE id = $1 AND expires_at = $2 AND scopes = '{signals:write}'", made["id"], expires))
	assert.Equal(t, http.StatusCreated, e.sends(made["key"].(string)))
	e.exec("UPDATE api_keys SET expires_at = now() WHERE id = $1", made["id"])
	assert.Equal(t, http.StatusUnauthorized, e.sends(made["key"].(string)))

	// An app from before the rule for IDs
	e.exec("INSERT INTO apps (app_id, name) VALUES ('Old App_1', 'Old')")
	code, old := e.call("POST", "api-keys", body{"name": "k", "app_id": "Old App_1", "scopes": []string{"signals:write"}})
	require.Equal(t, http.StatusCreated, code, old)
	assert.Equal(t, http.StatusCreated, e.sends(old["key"].(string)))
}

func TestAPIKeys_StopWithTheirOwner(t *testing.T) {
	e := newKeyEnv(t)
	key := e.createApp("App", "my-app")["api_key"].(string)
	admin := uuid.New()
	e.exec("INSERT INTO users (id, email, display_name, role, password_hash) VALUES ($1, 'other@example.com', 'O', 'admin', 'x')", admin)
	set := func(role, status string) {
		t.Helper()
		_, err := e.svc.UserStore.SetAccess(context.Background(), admin, e.userID, role, status)
		require.NoError(t, err)
	}
	for _, status := range []string{"deactivated", "suspended"} {
		require.Equal(t, http.StatusCreated, e.sends(key))
		set("", status)
		assert.Equal(t, http.StatusUnauthorized, e.sends(key), status)
		set("", "active")
	}
	set("viewer", "")
	assert.Equal(t, http.StatusCreated, e.sends(key), "a change of role does not end keys")
	e.exec("UPDATE api_keys SET user_id = NULL")
	assert.Equal(t, http.StatusUnauthorized, e.sends(key), "nobody answers for the key")
}

// See TestWrites_NeedAnActorWhoIsStillAllowed.
func TestAPIKeys_NeedAnActorWhoIsStillAllowed(t *testing.T) {
	for name, tc := range map[string]struct {
		change  string
		allowed string
	}{
		"unchanged":   {"SELECT $1::uuid", "create own foreign app rotate"},
		"deactivated": {"UPDATE users SET status = 'deactivated' WHERE id = $1", ""},
		"suspended":   {"UPDATE users SET status = 'suspended' WHERE id = $1", ""},
		"analyst":     {"UPDATE users SET role = 'analyst' WHERE id = $1", "create own"},
		"viewer":      {"UPDATE users SET role = 'viewer' WHERE id = $1", "own"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newKeyEnv(t)
			other := uuid.New()
			e.exec("INSERT INTO users (id, email, display_name, role, password_hash) VALUES ($1, 'other@example.com', 'O', 'analyst', 'x')", other)
			e.exec("INSERT INTO apps (app_id, name) VALUES ('my-app', 'App')")
			insert := func(owner uuid.UUID) string {
				id := uuid.New()
				e.exec("INSERT INTO api_keys (id, user_id, app_id, key_hash, name, scopes) VALUES ($1, $2, 'my-app', $3, 'k', '{signals:write}')", id, owner, id.String())
				return id.String()
			}
			own, foreign, replaced := insert(e.userID), insert(other), insert(other)
			var appID string
			require.NoError(t, e.db.QueryRow(context.Background(), "SELECT id FROM apps").Scan(&appID))
			code, _ := e.call("GET", "api-keys", nil) // the server now trusts the session
			require.Equal(t, http.StatusOK, code)
			e.exec(tc.change, e.userID)

			for _, w := range []struct {
				kind, method, path string
				body               body
				changed            string
			}{
				{"create", "POST", "api-keys", body{"name": "new", "app_id": "my-app", "scopes": auth.ValidScopes}, "api_keys WHERE name = 'new'"},
				{"own", "DELETE", "api-keys/" + own, nil, "api_keys WHERE revoked_at IS NOT NULL AND id = '" + own + "'"},
				{"foreign", "DELETE", "api-keys/" + foreign, nil, "api_keys WHERE revoked_at IS NOT NULL AND id = '" + foreign + "'"},
				{"app", "POST", "apps", body{"name": "New", "app_id": "new-app"}, "apps WHERE app_id = 'new-app'"},
				{"rotate", "POST", "apps/" + appID + "/key/rotate", body{"key_id": replaced}, "api_keys WHERE revoked_at IS NOT NULL AND id = '" + replaced + "'"},
			} {
				keys := e.count("api_keys")
				code, got := e.call(w.method, w.path, w.body)
				if strings.Contains(tc.allowed, w.kind) {
					assert.Contains(t, []int{200, 201, 204}, code, "%s: %v", w.kind, got)
					assert.Equal(t, 1, e.count(w.changed), w.kind)
				} else {
					assert.Equal(t, http.StatusForbidden, code, "%s: %v", w.kind, got)
					assert.Zero(t, e.count(w.changed), w.kind)
					assert.Equal(t, keys, e.count("api_keys"), w.kind)
				}
			}
		})
	}
}

func TestSignals_KeySeesItsAppOnly(t *testing.T) {
	ctx := context.Background()
	ch, err := storage.NewClickHouse(ctx, testdb.ClickHouse(t), nil)
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	writer, err := storage.NewBatchWriter(ctx, ch, 10, time.Hour, metrics.NewStorage(prometheus.NewRegistry()), nil)
	require.NoError(t, err)
	for _, app := range []string{"app-a", "app-b", "Old App_1"} {
		latency := float32(1.5)
		require.NoError(t, writer.Write(ctx, &v1.ArgusSignal{SignalId: "of " + app, TraceId: "t", Source: &v1.Source{AppId: app},
			Layer: v1.Layer_L1_HARDWARE, Category: "c", Severity: v1.Severity_INFO, Timestamp: timestamppb.Now(), DurationMs: &latency}))
	}
	require.NoError(t, writer.Close())
	keys := newFakeKeys()
	keys.keys["old"] = auth.APIKey{AppID: "Old App_1", Scopes: []string{auth.ScopeSignalsRead}}
	keys.keys["no app"] = auth.APIKey{Scopes: []string{auth.ScopeSignalsRead}}
	h := newRouter(t, NewQueryHandler(ch, nil, nil), server.Config{APIKeys: keys})
	read := func(key, query string) (int, string) {
		req := httptest.NewRequest("GET", "/v1/signals"+query, nil)
		req.Header.Set("X-Argus-API-Key", key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	for _, query := range []string{"", "?app_id=", "?app_id=app-a", "?app_id=app-b", "?app_id=app-a&app_id=app-b", "?app_id=app-b&app_id=app-a",
		"?APP_ID=app-b", "?appId=app-b", "?app_id%5B%5D=app-b", "?app_id=APP-B", "?app_id=%25", "?app_id=app-b;app_id=app-b", "?app%5Fid=app-b",
		"?app_id='+OR+1=1--", "?category=c&layer=1&severity=1&limit=1000"} {
		code, answer := read("reader", query)
		require.Equal(t, http.StatusOK, code, "%s: %s", query, answer)
		var got struct {
			Signals []*v1.ArgusSignal `json:"signals"`
			Total   int               `json:"total_hint"`
		}
		require.NoError(t, json.Unmarshal([]byte(answer), &got))
		require.Len(t, got.Signals, 1, query)
		assert.Equal(t, "app-a", got.Signals[0].Source.AppId, query)
		assert.Equal(t, 1, got.Total, query)
	}
	_, answer := read("old", "")
	assert.Contains(t, answer, "of Old App_1")
	assert.NotContains(t, answer, "app-a")
	code, answer := read("no app", "")
	assert.Equal(t, http.StatusForbidden, code, answer)

	// What the database says is not for clients
	require.NoError(t, ch.Conn().Exec(ctx, "DROP TABLE signals"))
	code, answer = read("reader", "")
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.JSONEq(t, `{"error":"query failed"}`, answer)
}

// The first statement of each must not stay when the second fails.
func TestApps_SaveAllOrNothing(t *testing.T) {
	e := newKeyEnv(t)
	app := e.createApp("App", "my-app")
	e.exec(`CREATE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no'; END $$`)
	e.exec(`CREATE TRIGGER fail BEFORE INSERT ON api_keys FOR EACH ROW EXECUTE FUNCTION fail()`)

	code, got := e.call("POST", "apps", body{"name": "New", "app_id": "new-app"})
	assert.Equal(t, http.StatusInternalServerError, code, got)
	assert.Equal(t, 1, e.count("apps"))

	code, got = e.call("POST", "apps/"+app["id"].(string)+"/key/rotate", body{"key_id": app["key_id"]})
	assert.Equal(t, http.StatusInternalServerError, code, got)
	assert.Equal(t, 1, e.count("api_keys WHERE revoked_at IS NULL"))
	assert.Equal(t, http.StatusCreated, e.sends(app["api_key"].(string)), "the old key still works")
}

func TestApps_KeyListSaysWhichKeysWork(t *testing.T) {
	e := newKeyEnv(t)
	app := e.createApp("App", "my-app")
	other := uuid.New()
	e.exec("INSERT INTO users (id, email, display_name, role, password_hash, status) VALUES ($1, 'other@example.com', 'O', 'admin', 'x', 'suspended')", other)
	for name, owner := range map[string]any{"suspended": other, "nobody": nil} {
		e.exec("INSERT INTO api_keys (id, user_id, app_id, key_hash, name, scopes) VALUES ($1, $2, 'my-app', $3, $3, '{signals:write}')", uuid.New(), owner, name)
	}
	code, got := e.call("GET", "apps/"+app["id"].(string)+"/key", nil)
	require.Equal(t, http.StatusOK, code, got)
	active := map[string]any{}
	for _, k := range got["keys"].([]any) {
		active[k.(body)["name"].(string)] = k.(body)["active"]
	}
	assert.Equal(t, map[string]any{"App": true, "suspended": false, "nobody": false}, active)
}
