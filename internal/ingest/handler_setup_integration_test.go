//go:build integration

package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/internal/auth"
)

const setupCode = "ABCDEFGHIJKLMNOPQRSTUVWX23"

// newSetupEnv is newMFAEnv without the user.
func newSetupEnv(t *testing.T) *mfaEnv {
	t.Helper()
	e := newMFAEnv(t)
	e.exec(`DELETE FROM users`)
	return e
}

func setupBody(changes map[string]string) map[string]string {
	body := map[string]string{"setup_code": setupCode, "email": "New@Example.com", "password": newPassword,
		"display_name": "A", "instance_name": "i", "app_name": "My app", "app_id": "my-app"}
	maps.Copy(body, changes)
	return body
}

// setUp sends a good request but for the changes.
func (e *mfaEnv) setUp(changes map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.send("POST", "/api/v1/auth/setup", "", toJSON(e.t, setupBody(changes)))
}

// setupRows counts what setup saves.
const setupRows = `SELECT (SELECT count(*) FROM users) + (SELECT count(*) FROM apps) + (SELECT count(*) FROM api_keys)`

func TestSetup(t *testing.T) {
	e := newSetupEnv(t)
	assert.JSONEq(t, `{"needs_setup":true}`, e.send("GET", "/api/v1/setup/status", "", "").Body.String())
	w := e.setUp(nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), setupCode)
	var got map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Len(t, got, 4)
	user, app := got["user"].(map[string]any), got["app"].(map[string]any)
	assert.Equal(t, "new@example.com", user["email"])
	assert.Equal(t, auth.RoleAdmin, user["role"])
	assert.Equal(t, map[string]any{"id": app["id"], "app_id": "my-app", "name": "My app"}, app)

	assert.Equal(t, 1, e.count(`SELECT count(*) FROM apps WHERE id = $1 AND app_id = 'my-app' AND name = 'My app' AND owner_id = $2`,
		app["id"], user["id"]))
	key, err := auth.ValidateAPIKey(context.Background(), auth.NewPgAPIKeyStore(e.db), got["api_key"].(string))
	require.NoError(t, err)
	assert.Equal(t, "my-app", key.AppID)
	assert.Equal(t, []string{"signals:write"}, key.Scopes)
	assert.Equal(t, user["id"], key.UserID.String())
	assert.Nil(t, key.ExpiresAt)

	entries, err := auth.NewPgAuditStore(e.db).GetEntries(context.Background(), nil, 10, 0)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, auth.ActionUserCreate, entries[0].Action)
	assert.Equal(t, "setup", entries[0].Detail["actor"])
	assert.Equal(t, user["id"], entries[0].Detail["user_id"])
	for _, secret := range []string{setupCode, newPassword, got["api_key"].(string)} {
		assert.NotContains(t, toJSON(t, entries[0].Detail), secret)
	}

	// Over, whatever is sent, and every answer is the same
	assert.JSONEq(t, `{"needs_setup":false}`, e.send("GET", "/api/v1/setup/status", "", "").Body.String())
	for name, changes := range map[string]map[string]string{"again": nil, "other": {"email": "x@example.com", "app_id": "x-app"},
		"wrong code": {"setup_code": "wrong"}, "no code": {"setup_code": ""}, "bad": {"password": "x", "app_id": "X"}} {
		w := e.setUp(changes)
		assert.Equal(t, http.StatusConflict, w.Code, name)
		assert.JSONEq(t, `{"error":"setup already completed"}`, w.Body.String(), name)
		assert.Empty(t, w.Result().Cookies(), name)
	}
	assert.Equal(t, 3, e.count(setupRows))
}

func TestSetup_NeedsTheCode(t *testing.T) {
	e := newSetupEnv(t)
	var answers []string
	for _, changes := range []map[string]string{{"setup_code": ""}, {"setup_code": "wrong"},
		{"setup_code": "wrong", "password": "short", "app_id": "?", "email": ""}, {"setup_code": "wrong", "password": breachedPassword}} {
		w := e.setUp(changes)
		assert.Equal(t, http.StatusForbidden, w.Code, "%v", changes)
		answers = append(answers, w.Body.String())
	}
	for _, answer := range answers {
		assert.Equal(t, answers[0], answer, "it says more than that the code is wrong")
		assert.NotContains(t, answer, setupCode)
	}
	assert.Zero(t, e.count(setupRows))
	assert.Zero(t, e.count(`SELECT count(*) FROM audit_log`))
	assert.Equal(t, http.StatusOK, e.setUp(map[string]string{"setup_code": " " + strings.ToLower(setupCode) + "\n"}).Code)
}

func TestSetup_Refuses(t *testing.T) {
	e := newSetupEnv(t)
	e.exec(`INSERT INTO apps (app_id, name) VALUES ('taken', 'From an older version')`)
	for want, changes := range map[string]map[string]string{
		"app_id must": {"app_id": "My App"}, "app_id is": {"app_id": "taken"}, "display name": {"display_name": ""},
		"app name": {"app_name": ""}, "email": {"email": ""}, "invalid value": {"app_name": "nul\x00"}} {
		w := e.setUp(changes)
		assert.Equal(t, http.StatusBadRequest, w.Code, want)
		assert.Contains(t, w.Body.String(), want)
		assert.Equal(t, 1, e.count(setupRows), want)
	}
	assert.Equal(t, http.StatusOK, e.setUp(nil).Code)
}

func TestSetup_SavesAllOrNothing(t *testing.T) {
	for _, table := range []string{"users", "apps", "api_keys"} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			e := newSetupEnv(t)
			e.exec(`ALTER TABLE ` + table + ` ADD CONSTRAINT refuse CHECK (false)`)
			w := e.setUp(nil)
			assert.GreaterOrEqual(t, w.Code, 400)
			assert.NotContains(t, w.Body.String(), "argus_sk_")
			assert.Empty(t, w.Result().Cookies())
			assert.Zero(t, e.count(setupRows))
			assert.Zero(t, e.count(`SELECT count(*) FROM audit_log`))

			e.exec(`ALTER TABLE ` + table + ` DROP CONSTRAINT refuse`)
			assert.Equal(t, http.StatusOK, e.setUp(nil).Code, "cannot try again")
		})
	}
}

// Setup saves a key as everything else does, with all that it has.
func TestSetupStore_SavesTheWholeKey(t *testing.T) {
	e := newSetupEnv(t)
	store := auth.NewPgSetupStore(e.db)
	admin := &auth.User{ID: uuid.New(), Email: "a@example.com", DisplayName: "A", Role: auth.RoleAdmin, Status: "active"}
	app := &auth.FirstApp{ID: uuid.New(), AppID: "my-app", Name: "My app"}
	expires := time.Now().Add(time.Hour).Truncate(time.Second)
	key, full, err := auth.NewAPIKey(admin.ID, "another-app", "first", []string{auth.ScopeSignalsWrite})
	require.NoError(t, err)
	key.ExpiresAt = &expires
	assert.ErrorIs(t, store.Save(t.Context(), admin, app, key), auth.ErrAppNotFound)
	assert.Zero(t, e.count(setupRows))

	key.AppID = app.AppID
	require.NoError(t, store.Save(t.Context(), admin, app, key))
	saved, err := auth.NewPgAPIKeyStore(e.db).GetByHash(t.Context(), auth.HashAPIKey(full))
	require.NoError(t, err)
	require.NotNil(t, saved.ExpiresAt)
	assert.True(t, expires.Equal(*saved.ExpiresAt))
}

func TestSetup_OnlyOneOfManySucceeds(t *testing.T) {
	e := newSetupEnv(t)
	// A second process has a code of its own
	const otherCode = "ZZZZZZZZZZZZZZZZZZZZZZZZZZ"
	other := e.otherServer()
	other.svc.Setup = auth.NewSetupManager(e.svc.UserSvc, auth.NewPgSetupStore(e.db), otherCode)
	assert.Equal(t, http.StatusForbidden, other.setUp(nil).Code, "the code of the first one")

	codes := make([]int, 20)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() {
			id := uuid.NewString()
			changes := map[string]string{"app_id": id}
			if i%4 > 1 { // the others all have the same address
				changes["email"] = id + "@example.com"
			}
			if i%2 == 0 {
				codes[i] = e.setUp(changes).Code
			} else {
				changes["setup_code"] = otherCode
				codes[i] = other.setUp(changes).Code
			}
		})
	}
	wg.Wait()
	count := map[int]int{}
	for _, code := range codes {
		count[code]++
	}
	assert.Equal(t, map[int]int{http.StatusOK: 1, http.StatusConflict: 19}, count)
	assert.Equal(t, 3, e.count(setupRows))
	assert.Equal(t, 1, e.count(`SELECT count(*) FROM audit_log`))
}

// The command line creates the first admin while the server waits for setup, or
// halfway through it.
func TestSetup_AfterTheCommandLine(t *testing.T) {
	create := func(e *mfaEnv) {
		_, err := e.svc.UserSvc.CreateUser(context.Background(), "cli@example.com", "C", newPassword, auth.RoleAdmin, nil)
		assert.NoError(e.t, err)
	}
	t.Run("before", func(t *testing.T) {
		e := newSetupEnv(t)
		create(e)
		assert.Equal(t, http.StatusConflict, e.setUp(nil).Code)
		// The code is over for good
		e.exec(`DELETE FROM users`)
		assert.Equal(t, http.StatusConflict, e.setUp(nil).Code)
		assert.JSONEq(t, `{"needs_setup":false}`, e.send("GET", "/api/v1/setup/status", "", "").Body.String())
	})
	t.Run("halfway", func(t *testing.T) {
		e := newSetupEnv(t)
		slow := auth.NewUserService(e.svc.UserStore, duringCheck(func() { create(e) }))
		e.svc.Setup = auth.NewSetupManager(slow, auth.NewPgSetupStore(e.db), setupCode)
		assert.Equal(t, http.StatusConflict, e.setUp(nil).Code)
		assert.Equal(t, 1, e.count(setupRows))
	})
}

// Both wait for whoever holds the lock, and then see what they did.
func TestSetup_TakesTurnsWithTheCommandLine(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		start func(e *mfaEnv) error
		rows  int
	}{
		"setup": {func(e *mfaEnv) error {
			if code := e.setUp(nil).Code; code != http.StatusConflict {
				return errors.New(http.StatusText(code))
			}
			return nil
		}, 1},
		"command line": {func(e *mfaEnv) error {
			_, err := e.svc.UserSvc.CreateUser(ctx, "cli@example.com", "C", newPassword, auth.RoleAdmin, nil)
			return err
		}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newSetupEnv(t)
			tx, err := e.db.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(ctx) }()
			_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(0x6172677573))
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO users (email, display_name, role, password_hash) VALUES ('first@example.com', 'F', 'admin', 'x')`)
			require.NoError(t, err)

			finished := make(chan error, 1)
			go func() { finished <- tc.start(e) }()
			assert.Eventually(t, func() bool {
				return e.count(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
					AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`) == 1
			}, time.Minute, 10*time.Millisecond, "it does not wait") // hashing can take long
			require.NoError(t, tx.Commit(ctx))
			assert.NoError(t, <-finished)
			assert.Equal(t, tc.rows, e.count(setupRows))
		})
	}
}

// The user must not be stuck: the key is in the answer, and they can sign in.
func TestSetup_SessionFails(t *testing.T) {
	e := newSetupEnv(t)
	e.exec(`ALTER TABLE sessions RENAME TO gone`)
	w := e.setUp(nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), "access_token")
	assert.Contains(t, w.Body.String(), "argus_sk_")
	assert.Empty(t, w.Result().Cookies())
	e.exec(`ALTER TABLE gone RENAME TO sessions`)
	assert.Equal(t, http.StatusOK, e.tryLogin("new@example.com", newPassword).Code)
}
