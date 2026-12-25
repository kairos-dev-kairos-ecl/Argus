//go:build integration

package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/ingest"
	"github.com/argusxdr/argus/internal/storage"
	"github.com/argusxdr/argus/internal/testdb"
)

// The whole of argus ingest, with a key from the database.
func TestIngestServer(t *testing.T) {
	program := filepath.Join(t.TempDir(), "argus")
	if runtime.GOOS == "windows" {
		program += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", program, ".").CombinedOutput()
	require.NoError(t, err, "%s", out)

	ctx := context.Background()
	dsn, p := throughProxy(t)
	pg, err := storage.NewPostgres(ctx, dsn) // migrates
	require.NoError(t, err)
	pg.Close()
	createUser(t, dsn)
	db, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	var owner uuid.UUID
	require.NoError(t, db.QueryRow(ctx, "SELECT id FROM users").Scan(&owner))
	_, err = db.Exec(ctx, "INSERT INTO apps (app_id, name) VALUES ('my-app', 'App')")
	require.NoError(t, err)
	key, raw, err := auth.NewAPIKey(owner, "my-app", "k", []string{auth.ScopeSignalsWrite})
	require.NoError(t, err)
	require.NoError(t, auth.NewPgAPIKeyStore(db).Create(ctx, key))
	db.Close()

	free, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcAddr := free.Addr().String()
	require.NoError(t, free.Close())
	chDSN := testdb.ClickHouse(t)
	env := map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": dsn, "ARGUS_DATABASE_CLICKHOUSE_DSN": chDSN,
		"ARGUS_SERVER_GRPC_ADDR": grpcAddr}

	env["ARGUS_SERVER_METRICS_ADDR"] = "nonsense"
	assert.Contains(t, startServer(t, program, env, "ingest").requireRefusesToStart(t), "server.metrics.addr")
	delete(env, "ARGUS_SERVER_METRICS_ADDR")

	s := startServer(t, program, env, "ingest", "--batch-interval", "100ms", "--grpc-addr", grpcAddr)
	s.waitUntilListening(t)
	post := func(app string) (int, string) {
		code, _, answer := s.send(t, "POST", "/v1/signals", `{"signalId":"http","traceId":"t","layer":1,"timestamp":"`+
			time.Now().UTC().Format(time.RFC3339)+`","source":{"appId":"`+app+`"}}`,
			"X-Argus-API-Key", raw)
		return code, answer
	}
	conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	stream := func() error {
		ctx, cancel := context.WithTimeout(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+raw), 15*time.Second)
		defer cancel()
		stream, err := v1.NewIngestServiceClient(conn).StreamSignals(ctx)
		if err != nil {
			return err
		}
		_ = stream.Send(&v1.ArgusSignal{SignalId: "grpc", TraceId: "t", Layer: v1.Layer_L2_MODEL_WEIGHTS, Timestamp: timestamppb.Now()})
		_, err = stream.CloseAndRecv()
		return err
	}

	code, answer := post("")
	require.Equal(t, http.StatusCreated, code, answer)
	require.NoError(t, stream())
	code, answer = post("billing")
	assert.Equal(t, http.StatusForbidden, code, answer)
	ch, err := storage.NewClickHouse(ctx, chDSN, nil)
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	assert.Eventually(t, func() bool {
		var n, own uint64
		err := ch.Conn().QueryRow(ctx, "SELECT count(), countIf(app_id = 'my-app') FROM signals").Scan(&n, &own)
		return err == nil && n == 2 && own == 2
	}, 20*time.Second, 100*time.Millisecond)

	code, _, _ = s.send(t, "GET", "/metrics", "")
	assert.Equal(t, http.StatusNotFound, code)
	resp, err := http.Get("http://" + s.metrics + "/metrics")
	require.NoError(t, err)
	shown, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Contains(t, string(shown), "argus_")

	// Without Postgres senders must learn that they can try again
	unavailable := func() {
		t.Helper()
		code, answer := post("")
		assert.Equal(t, http.StatusServiceUnavailable, code)
		assert.NotContains(t, answer, "127.0.0.1")
		assert.Equal(t, codes.Unavailable, status.Code(stream()))
	}
	p.freeze()
	unavailable()
	p.cut()
	unavailable()
	p.open(t)
	assert.Eventually(t, func() bool { code, _ := post(""); return code == http.StatusCreated }, 20*time.Second, 100*time.Millisecond)
}

func TestCloseIngest_StoresTheQueue(t *testing.T) {
	ctx := context.Background()
	ch, err := storage.NewClickHouse(ctx, testdb.ClickHouse(t), nil)
	require.NoError(t, err)
	defer ch.Close()
	queue := ingest.NewQueue(5000, nil)
	for range 5000 {
		require.NoError(t, queue.Enqueue(&v1.ArgusSignal{Source: &v1.Source{AppId: "my-app"}}))
	}
	writer, err := storage.NewBatchWriter(ctx, ch, 500, time.Hour, nil, nil)
	require.NoError(t, err)
	go storage.DrainWorker(ctx, queue, writer, nil)
	closeIngest(queue, writer, zap.NewNop())
	var n uint64
	require.NoError(t, ch.Conn().QueryRow(ctx, "SELECT count() FROM signals").Scan(&n))
	assert.EqualValues(t, 5000, n)
}
