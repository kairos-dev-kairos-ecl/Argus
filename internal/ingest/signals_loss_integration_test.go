//go:build integration

package ingest

import (
	"bytes"
	"context"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/metrics"
	"github.com/argusxdr/argus/internal/storage"
)

func storedSignals(t *testing.T, ch *storage.ClickHouse, app string) (n uint64) {
	t.Helper()
	require.NoError(t, ch.Conn().QueryRow(context.Background(), "SELECT count() FROM signals WHERE app_id = ?", app).Scan(&n))
	return n
}

// ClickHouse refuses an insert into more than 100 months, and the signals of all apps
// share their inserts.
func TestIngest_OneAppCannotLoseTheSignalsOfAnother(t *testing.T) {
	ch, _ := newSignalStore(t)
	queue := NewQueue(1000, nil)
	writer, err := storage.NewBatchWriter(t.Context(), ch, 1000, 300*time.Millisecond, metrics.NewStorage(prometheus.NewRegistry()), nil)
	require.NoError(t, err)
	go storage.DrainWorker(t.Context(), queue, writer, nil)
	post := func(app, body string) int {
		w := httptest.NewRecorder()
		NewHTTPReceiver(queue, nil, nil, nil).HandlePostSignals(w, withKey(httptest.NewRequest("POST", "/v1/signals", strings.NewReader(body)), app))
		return w.Code
	}
	var months []string
	for i := range 110 {
		months = append(months, fmt.Sprintf(`{"signalId":"%d","traceId":"t","layer":1,"timestamp":%q}`, i,
			time.Date(2030, time.Month(1+i), 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)))
	}

	assert.Equal(t, 201, post("app-b", `{"signalId":"before","traceId":"t","layer":1}`))
	assert.Equal(t, 400, post("app-a", "["+strings.Join(months, ",")+"]"))
	assert.Equal(t, 201, post("app-b", `{"signalId":"after","traceId":"t","layer":1}`))
	assert.Eventually(t, func() bool { return storedSignals(t, ch, "app-b") == 2 }, 5*time.Second, 100*time.Millisecond,
		"app-b has lost its signals")
}

// Whatever else a sender decides about the content of a signal.
func TestIngest_OddValuesAreStored(t *testing.T) {
	ch, _ := newSignalStore(t)
	queue := NewQueue(1000, nil)
	writer, err := storage.NewBatchWriter(t.Context(), ch, 1000, time.Hour, metrics.NewStorage(prometheus.NewRegistry()), nil)
	require.NoError(t, err)
	post := func(body string) int {
		w := httptest.NewRecorder()
		NewHTTPReceiver(queue, nil, nil, nil).HandlePostSignals(w, withKey(httptest.NewRequest("POST", "/v1/signals", strings.NewReader(body)), "app-a"))
		return w.Code
	}
	odd := []string{
		`"layer":2147483647,"severity":-5,"dataClassification":-2147483648`,
		`"category":"` + strings.Repeat("x", 2<<20) + `"`,
		`"category":"\u0000' \\ \uFFFF"`,
		`"contextL5":{"operation":-1,"seed":"-9223372036854775808","stopSequences":[""` + strings.Repeat(`,""`, 100_000) + `]}`,
		`"contextL10":{"customAttributes":{"":"","\u0000":"\u0000"}}`,
		`"durationMs":-3.4e38`,
	}
	for _, fields := range odd {
		assert.Equal(t, 201, post(`{"signalId":"s","traceId":"t",`+fields+`}`), "%.60s", fields)
	}
	assert.Equal(t, 400, post("{\"signalId\":\"s\",\"traceId\":\"t\",\"category\":\"\xff\"}"), "invalid UTF-8")
	span := []byte{0x2a, 1, 0xff} // the name
	scope := append([]byte{0x12, byte(len(span))}, span...)
	resource := append([]byte{0x12, byte(len(scope))}, scope...)
	w := httptest.NewRecorder()
	NewOTLPReceiver(queue, nil, nil).HandleTraces(w, withKey(httptest.NewRequest("POST", "/v1/traces",
		bytes.NewReader(append([]byte{0x0a, byte(len(resource))}, resource...))), "app-a"))
	assert.Equal(t, 400, w.Code, "invalid UTF-8")

	for queue.Depth() > 0 {
		sig, err := queue.Dequeue(t.Context())
		require.NoError(t, err)
		require.NoError(t, writer.Write(t.Context(), sig))
	}
	assert.NoError(t, writer.Close())
	assert.EqualValues(t, len(odd), storedSignals(t, ch, "app-a"))
}

// A refused insert must not cost anybody signals, without the check of the time either.
func TestBatchWriter_RefusedInsertIsSplit(t *testing.T) {
	ctx := context.Background()
	ch, _ := newSignalStore(t)
	reg := prometheus.NewRegistry()
	writer, err := storage.NewBatchWriter(ctx, ch, 1000, time.Hour, metrics.NewStorage(reg), nil)
	require.NoError(t, err)
	write := func(app string, at time.Time) {
		require.NoError(t, writer.Write(ctx, &v1.ArgusSignal{SignalId: "s", TraceId: "t", Layer: 1,
			Timestamp: timestamppb.New(at), Source: &v1.Source{AppId: app}}))
	}
	write("app-b", time.Now())
	for i := range 110 {
		write("app-a", time.Date(2030, time.Month(1+i), 1, 0, 0, 0, 0, time.UTC))
	}
	write("app-c", time.Now())
	assert.NoError(t, writer.Close(), "smaller inserts have fewer partitions")
	assert.EqualValues(t, 1, storedSignals(t, ch, "app-b"))
	assert.EqualValues(t, 1, storedSignals(t, ch, "app-c"))
	assert.EqualValues(t, 110, storedSignals(t, ch, "app-a"))
	assert.Zero(t, counterValue(t, reg, "argus_storage_signals_lost_total", ""))
}

// The settings only save memory, so a server without the right to change them starts.
func TestSignalsTable_WithoutTheRightToAlter(t *testing.T) {
	ctx := context.Background()
	ch, dsn := newSignalStore(t)
	own, err := url.Parse(dsn)
	require.NoError(t, err)
	database, user := strings.TrimPrefix(own.Path, "/"), "argus_test_"+strings.ReplaceAll(uuid.NewString(), "-", "")
	require.NoError(t, ch.Conn().Exec(ctx, "CREATE USER "+user+" IDENTIFIED BY 'test'"))
	t.Cleanup(func() { assert.NoError(t, ch.Conn().Exec(context.Background(), "DROP USER "+user)) })
	require.NoError(t, ch.Conn().Exec(ctx, "GRANT SELECT, INSERT, CREATE TABLE ON "+database+".* TO "+user))
	own.User = url.UserPassword(user, "test")

	logs, observed := observer.New(zap.WarnLevel)
	limited, err := storage.NewClickHouse(ctx, own.String(), zap.New(logs))
	require.NoError(t, err)
	defer func() { _ = limited.Close() }()
	require.Equal(t, 1, observed.Len())
	assert.Contains(t, observed.All()[0].Message, "ALTER SETTINGS")

	writer, err := storage.NewBatchWriter(ctx, limited, 500, time.Hour, nil, nil)
	require.NoError(t, err)
	require.NoError(t, writer.Write(ctx, &v1.ArgusSignal{Timestamp: timestamppb.Now(), Source: &v1.Source{AppId: "app-a"}}))
	assert.NoError(t, writer.Close())
	assert.EqualValues(t, 1, storedSignals(t, ch, "app-a"))
}

// With the defaults of ClickHouse an insert of 10 MiB takes about 1 GB of memory for a
// table with so many columns, however few signals it has. So does a merge.
func TestSignalsTable_NeedsLittleMemory(t *testing.T) {
	ctx := context.Background()
	ch, dsn := newSignalStore(t)
	settings := func() (create string) {
		require.NoError(t, ch.Conn().QueryRow(ctx, "SELECT engine_full FROM system.tables WHERE database = currentDatabase() AND name = 'signals'").Scan(&create))
		return create
	}
	created := settings()

	// A table from before gets the settings when the server starts
	require.NoError(t, ch.Conn().Exec(ctx, "ALTER TABLE signals RESET SETTING min_bytes_for_wide_part, max_compress_block_size"))
	again, err := storage.NewClickHouse(ctx, dsn, nil)
	require.NoError(t, err)
	require.NoError(t, again.Close())
	assert.Equal(t, created, settings())

	signals := []*v1.ArgusSignal{
		{Category: strings.Repeat("x", 10<<20-100)},
		{RelatedSignals: make([]string, 1_390_000)},
	}
	for range 100 { // the merge below makes a wide part of these
		signals = append(signals, &v1.ArgusSignal{Category: strings.Repeat("x", 1<<20)})
	}
	for i, sig := range signals {
		writer, err := storage.NewBatchWriter(ctx, ch, 500, time.Hour, nil, nil)
		require.NoError(t, err)
		sig.Source = &v1.Source{AppId: "app-a"}
		sig.Timestamp = timestamppb.New(time.Now().Add(time.Duration(i) * time.Second))
		require.NoError(t, writer.Write(ctx, sig))
		assert.NoError(t, writer.Close(), i)
	}
	assert.EqualValues(t, len(signals), storedSignals(t, ch, "app-a"))
	assert.NoError(t, ch.Conn().Exec(ctx, "OPTIMIZE TABLE signals FINAL"))
	var wide uint64
	require.NoError(t, ch.Conn().QueryRow(ctx, "SELECT count() FROM system.parts WHERE active AND database = currentDatabase() AND table = 'signals' AND part_type = 'Wide'").Scan(&wide))
	assert.EqualValues(t, 1, wide)
}
