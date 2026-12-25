//go:build integration

package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/metrics"
	"github.com/argusxdr/argus/internal/storage"
)

// Without a time of their own signals were stored with the year 1970, or 1, which is
// past the 90 days that the table keeps them.
func TestSignalsWithoutATime_AreStored(t *testing.T) {
	ctx := context.Background()
	ch, _ := newSignalStore(t)
	queue := NewQueue(1000, nil)
	began := time.Now()

	// Many at once: the table keeps one signal for each app, layer and time
	one := `{"signalId":"http %d","traceId":"t","layer":10}`
	var batch []string
	for i := range 200 {
		batch = append(batch, fmt.Sprintf(one, i))
	}
	w := httptest.NewRecorder()
	NewHTTPReceiver(queue, nil, nil, nil).HandlePostSignals(w, withKey(httptest.NewRequest("POST", "/v1/signals",
		strings.NewReader("["+strings.Join(batch, ",")+"]")), "app-a"))
	require.Equal(t, http.StatusCreated, w.Code, w.Body)

	body, err := proto.Marshal(&collectortrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{TraceId: []byte{1}, SpanId: []byte{2}, Name: "otlp"}}}}}}})
	require.NoError(t, err)
	w = httptest.NewRecorder()
	NewOTLPReceiver(queue, nil, nil).HandleTraces(w, withKey(httptest.NewRequest("POST", "/v1/traces", bytes.NewReader(body)), "app-a"))
	require.Equal(t, http.StatusOK, w.Code)

	stream := openStream(t, grpcClient(t, newFakeKeys(), queue, time.Hour), "authorization", "Bearer key-a")
	require.NoError(t, stream.Send(namedSignal("grpc", "app-a")))
	_, err = stream.CloseAndRecv()
	require.NoError(t, err)

	writer, err := storage.NewBatchWriter(ctx, ch, 1000, time.Hour, metrics.NewStorage(prometheus.NewRegistry()), nil)
	require.NoError(t, err)
	require.Equal(t, 202, queue.Depth())
	for range 202 {
		sig, err := queue.Dequeue(ctx)
		require.NoError(t, err)
		require.NoError(t, writer.Write(ctx, sig))
	}
	require.NoError(t, writer.Close())
	require.NoError(t, ch.Conn().Exec(ctx, "OPTIMIZE TABLE signals FINAL")) // applies the TTL

	var stored, timely uint64
	require.NoError(t, ch.Conn().QueryRow(ctx, "SELECT count(), countIf(timestamp BETWEEN ? AND ?) FROM signals FINAL",
		began.Add(-time.Minute), time.Now().Add(time.Minute)).Scan(&stored, &timely))
	assert.EqualValues(t, 202, stored)
	assert.EqualValues(t, 202, timely)
}

func TestGetSignals_PagesOldTimes(t *testing.T) {
	ctx := context.Background()
	ch, _ := newSignalStore(t)
	require.NoError(t, ch.Conn().Exec(ctx, "ALTER TABLE signals REMOVE TTL"))
	// 1700, 1800, 1899 with nanoseconds, 1970, now
	for i, nanos := range []int64{-8520336000000000000, -5364662399999999999, -2208988800000000001, 0, time.Now().UnixNano()} {
		require.NoError(t, ch.Conn().Exec(ctx, fmt.Sprintf(`INSERT INTO signals (signal_id, trace_id, app_id, layer, timestamp)
			SELECT '%d', 't', 'a', 1, fromUnixTimestamp64Nano(toInt64(%d))`, i, nanos)))
	}
	call := newQueryRouter(t, NewQueryHandler(ch, nil, nil))
	get := func(query string) (page QueryResponse) {
		t.Helper()
		w := call(auth.RoleAdmin, "GET", "/v1/signals?"+query, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		return page
	}
	got, cursor := "", ""
	for range 9 {
		page := get("limit=1&cursor=" + url.QueryEscape(cursor))
		for _, s := range page.Signals {
			got += s.SignalId
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	assert.Equal(t, "01234", got)
	assert.Len(t, get("start=1750-01-01T00:00:00Z&end=1899-12-31T23:59:59.999999999Z").Signals, 2)
	assert.Len(t, get("start=0001-01-01T00:00:00Z&end=9999-01-01T00:00:00Z").Signals, 5)
}

func TestGetSignals_LaterPagesReadLess(t *testing.T) {
	ctx := context.Background()
	ch, _ := newSignalStore(t)
	begin := time.Now().Add(-time.Hour).UnixNano()
	// A file for each of the many columns would take more memory than the test server has
	require.NoError(t, ch.Conn().Exec(ctx, "ALTER TABLE signals MODIFY SETTING min_bytes_for_wide_part = 1000000000"))
	const parts, rows = 8, 2 * 8192
	for part := range parts {
		require.NoError(t, ch.Conn().Exec(ctx, fmt.Sprintf(`INSERT INTO signals (signal_id, trace_id, app_id, layer, timestamp)
			SELECT toString(number), 't', 'a', 1, fromUnixTimestamp64Nano(toInt64(%d + number)) FROM numbers(%d, %d)`,
			begin, part*rows, rows)))
	}
	at := begin + parts*rows - 100
	granules := func(after *signalCursor) (read, all int) {
		t.Helper()
		query, args := buildSignalQuery("a", 0, "", 0, nil, nil, after, 100)
		lines, err := ch.Conn().Query(ctx, "EXPLAIN indexes = 1 "+query, args...)
		require.NoError(t, err)
		defer func() { _ = lines.Close() }()
		var plan string
		for lines.Next() {
			var line string
			require.NoError(t, lines.Scan(&line))
			plan += line + "\n"
		}
		// Of the last index, the primary key
		found := regexp.MustCompile(`Granules: (\d+)/(\d+)`).FindAllStringSubmatch(plan, -1)
		require.NotEmpty(t, found, plan)
		read, err = strconv.Atoi(found[len(found)-1][1])
		require.NoError(t, err)
		all, err = strconv.Atoi(found[len(found)-1][2])
		require.NoError(t, err)
		return read, all
	}
	first, all := granules(nil)
	assert.Equal(t, all, first)
	later, _ := granules(&signalCursor{Time: &at})
	t.Logf("first page: %d granules, near the end: %d", first, later)
	assert.Less(t, later, first/4)
}
