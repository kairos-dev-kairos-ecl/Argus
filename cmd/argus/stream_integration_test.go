//go:build integration

package main

import (
	"context"
	"net/http"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/argusxdr/argus/internal/testdb"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestServer_Stream opens the live stream of the real program.
func TestServer_Stream(t *testing.T) {
	program := buildProgram(t)
	dsn := testdb.Postgres(t)
	s := startServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": dsn})
	s.waitUntilListening(t)
	b := signIn(t, s, dsn)

	dial := func(header http.Header) (*websocket.Conn, int) {
		conn, resp, err := websocket.DefaultDialer.Dial("ws://"+s.addr+"/v1/signals/stream", header)
		if err != nil {
			require.ErrorIs(t, err, websocket.ErrBadHandshake)
			return nil, resp.StatusCode
		}
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(15*time.Second)))
		return conn, resp.StatusCode
	}
	own := http.Header{"Origin": {"http://" + s.addr}}
	requireReady := func(conn *websocket.Conn) {
		t.Helper()
		_, msg, err := conn.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, `{"type":"ready"}`, string(msg))
	}

	dashboard, _ := dial(own)
	require.NotNil(t, dashboard)
	require.NoError(t, dashboard.WriteJSON(map[string]string{"type": "auth", "token": b.token}))
	requireReady(dashboard)

	terminal, _ := dial(http.Header{"Authorization": {"Bearer " + b.token}})
	require.NotNil(t, terminal)
	requireReady(terminal)

	for name, header := range map[string]http.Header{
		"foreign origin": {"Origin": {"https://evil.example"}, "Authorization": {"Bearer " + b.token}},
		"no origin":      nil,
	} {
		_, status := dial(header)
		assert.Equal(t, http.StatusForbidden, status, name)
	}

	stranger, _ := dial(own)
	require.NotNil(t, stranger)
	require.NoError(t, stranger.WriteJSON(map[string]string{"type": "auth", "token": "wrong"}))
	_, _, err := stranger.ReadMessage()
	assert.True(t, websocket.IsCloseError(err, websocket.ClosePolicyViolation), "%v", err)

	// Another process ends the session. The API still trusts it for up to 30 seconds
	// after its last look, but the streams must not
	require.Equal(t, http.StatusOK, b.sessions()) // fills the cache
	db, err := pgx.Connect(context.Background(), dsn)
	require.NoError(t, err)
	defer func() { _ = db.Close(context.Background()) }()
	_, err = db.Exec(context.Background(), "DELETE FROM sessions")
	require.NoError(t, err)
	ended := time.Now()
	for _, conn := range []*websocket.Conn{dashboard, terminal} {
		require.NoError(t, conn.SetReadDeadline(ended.Add(30*time.Second)))
		_, _, err = conn.ReadMessage()
		assert.True(t, websocket.IsCloseError(err, websocket.ClosePolicyViolation), "%v", err)
	}
	t.Logf("closed after %v", time.Since(ended))
	assert.Equal(t, http.StatusOK, b.sessions(), "the cache was not warm, so this proves nothing")

	// A server that stops says so. Windows cannot send it the signal
	if runtime.GOOS != "windows" {
		waiting, _ := dial(own)
		require.NotNil(t, waiting)
		require.NoError(t, s.cmd.Process.Signal(syscall.SIGTERM))
		_, _, err = waiting.ReadMessage()
		assert.True(t, websocket.IsCloseError(err, websocket.CloseGoingAway), "%v", err)
		select {
		case <-s.exited:
		case <-time.After(10 * time.Second):
			t.Error("the server still runs")
		}
	}

	s.stop()
	assert.NotContains(t, s.output.String(), b.token)
}
