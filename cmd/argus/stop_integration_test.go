//go:build integration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/argusxdr/argus/internal/testdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestServer_StopLosesNothing stops a server that is receiving signals. Each one that
// it has accepted must be in ClickHouse afterwards.
func TestServer_StopLosesNothing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot send the signal to stop")
	}
	program := buildProgram(t)
	dsn, clickHouse := testdb.Postgres(t), testdb.ClickHouse(t)
	s := startServer(t, program, map[string]string{
		"ARGUS_DATABASE_POSTGRES_DSN":   dsn,
		"ARGUS_DATABASE_CLICKHOUSE_DSN": clickHouse,
	})
	s.waitUntilListening(t)
	b := signIn(t, s, dsn)
	var app struct {
		Key string `json:"api_key"`
	}
	require.Equal(t, http.StatusCreated, b.call("POST", "/api/v1/apps", `{"name":"stop","app_id":"stop"}`, &app))

	// Batches, so that signals are waiting to be stored when it stops
	const senders, batch = 8, 200
	var (
		mu       sync.Mutex
		accepted = map[string]bool{}
		wg       sync.WaitGroup
	)
	for sender := range senders {
		wg.Go(func() {
			client := &http.Client{Timeout: 20 * time.Second}
			for i := 0; ; i++ {
				ids, signals := make([]string, batch), make([]string, batch)
				for n := range batch {
					ids[n] = fmt.Sprintf("stop-%d-%d-%d", sender, i, n)
					signals[n] = fmt.Sprintf(`{"signal_id":%q,"trace_id":"stop","layer":"L5_OUTPUT_DECODING","category":"a.b","severity":"INFO"}`, ids[n])
				}
				req, err := http.NewRequest("POST", "http://"+s.addr+"/v1/signals", strings.NewReader("["+strings.Join(signals, ",")+"]"))
				if err != nil {
					t.Error(err)
					return
				}
				req.Header.Set("X-Argus-API-Key", app.Key)
				req.Header.Set("Content-Type", "application/json")
				resp, err := client.Do(req)
				if err != nil {
					return // the server has stopped
				}
				var answer struct{ Accepted int }
				err = json.NewDecoder(resp.Body).Decode(&answer)
				_ = resp.Body.Close()
				if err == nil && resp.StatusCode == http.StatusCreated && answer.Accepted == batch {
					mu.Lock()
					for _, id := range ids {
						accepted[id] = true
					}
					mu.Unlock()
				}
			}
		})
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(accepted)
	}
	require.Eventually(t, func() bool { return count() > 5000 }, 30*time.Second, 5*time.Millisecond)
	require.NoError(t, s.cmd.Process.Signal(syscall.SIGTERM))
	select {
	case <-s.exited:
	case <-time.After(40 * time.Second):
		t.Fatal("the server still runs")
	}
	wg.Wait()
	assert.Equal(t, 0, s.cmd.ProcessState.ExitCode())

	options, err := clickhouse.ParseDSN(clickHouse)
	require.NoError(t, err)
	conn, err := clickhouse.Open(options)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	rows, err := conn.Query(context.Background(), "SELECT DISTINCT signal_id FROM signals")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	stored := map[string]bool{}
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		stored[id] = true
	}
	require.NoError(t, rows.Err())
	t.Logf("%d accepted, %d stored", len(accepted), len(stored))
	var lost []string
	for id := range accepted {
		if !stored[id] {
			lost = append(lost, id)
		}
	}
	assert.Empty(t, lost, "accepted but not stored")
}
