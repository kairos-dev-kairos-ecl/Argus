//go:build integration

// Package harness runs a real server for the browser tests in the directory above. It
// is a test itself only because internal/testdb, which makes the throwaway databases,
// needs one.
package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/internal/testdb"
)

// TestHarness starts a server on databases of its own, with its output on stdout and
// its address in the environment variable ARGUS_E2E_ADDR. It runs until stdin ends, so
// also if the browser tests are killed, and then removes everything.
//
// Each line on stdin is the ID of an app, as a JSON string, to put into the database.
// The server would refuse IDs with odd characters, but apps from before that rule can
// have them. The answer is a line {"app":"..."}.
func TestHarness(t *testing.T) {
	addr := testdb.Env(t, "ARGUS_E2E_ADDR")
	program := filepath.Join(t.TempDir(), "argus")
	if runtime.GOOS == "windows" {
		program += ".exe"
	}
	build := exec.Command("go", "build", "-o", program, "github.com/argusxdr/argus/cmd/argus")
	build.Dir = testdb.Env(t, "ARGUS_E2E_ROOT")
	out, err := build.CombinedOutput()
	require.NoError(t, err, string(out))

	postgres, clickhouse, home := testdb.Postgres(t), testdb.ClickHouse(t), t.TempDir()
	metrics, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	metricsAddr := metrics.Addr().String()
	require.NoError(t, metrics.Close())

	server := exec.Command(program, "api")
	server.Dir = home
	server.Stdout, server.Stderr = os.Stdout, os.Stdout
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "ARGUS_") {
			server.Env = append(server.Env, kv)
		}
	}
	server.Env = append(server.Env, "HOME="+home, "USERPROFILE="+home,
		"ARGUS_SERVER_HTTP_ADDR="+addr,
		"ARGUS_SERVER_METRICS_ADDR="+metricsAddr,
		"ARGUS_DATABASE_POSTGRES_DSN="+postgres,
		"ARGUS_DATABASE_CLICKHOUSE_DSN="+clickhouse,
		"ARGUS_DATABASE_CLICKHOUSE_QUERY_DSN="+testdb.QueryUser(t, clickhouse),
		"ARGUS_REDIS_ADDR=127.0.0.1:1",                    // it then counts for the rate limits by itself
		"ARGUS_AUTH_BREACH_CHECK_URL=http://127.0.0.1:1/", // never the real service
		"ARGUS_DETECTION_RULES_DIR="+home)
	require.NoError(t, server.Start())
	t.Cleanup(func() {
		_ = server.Process.Kill()
		_ = server.Wait()
	})

	ctx := context.Background()
	for lines := bufio.NewScanner(os.Stdin); lines.Scan(); {
		var appID string
		require.NoError(t, json.Unmarshal(lines.Bytes(), &appID))
		conn, err := pgx.Connect(ctx, postgres)
		require.NoError(t, err)
		_, err = conn.Exec(ctx, "INSERT INTO apps (app_id, name) VALUES ($1, $1)", appID)
		require.NoError(t, err)
		require.NoError(t, conn.Close(ctx))
		answer, err := json.Marshal(map[string]string{"app": appID})
		require.NoError(t, err)
		fmt.Printf("\n%s\n", answer)
	}
}
