package storage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	v1 "github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/metrics"
)

// The check of the time of signals relies on it.
func TestSignalRetention_IsTheTTLOfTheTable(t *testing.T) {
	assert.Contains(t, SignalsTableDDL, fmt.Sprintf("TTL CAST(timestamp, 'DateTime') + INTERVAL %d DAY", SignalRetentionDays))
}

// fakeStore is a connection that stores an insert unless fail returns an error for it.
type fakeStore struct {
	mockClickHouseConn
	mu      sync.Mutex
	fail    func(insert []row) error
	inserts int
	// failSignal refuses inserts by the category of a signal
	failSignal func(category string) bool
	stored     map[string]int // by app
}

type row struct{ id, app, category string }

type fakeInsert struct {
	mockBatch
	store *fakeStore
	rows  []row
}

func (s *fakeStore) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return &fakeInsert{store: s}, nil
}

func (b *fakeInsert) Append(v ...any) error {
	b.rows = append(b.rows, row{v[0].(string), v[4].(string), v[10].(string)})
	return nil
}

func (b *fakeInsert) Send() error {
	b.store.mu.Lock()
	defer b.store.mu.Unlock()
	b.store.inserts++
	if err := b.store.fail(b.rows); err != nil {
		return err
	}
	if b.store.failSignal != nil && b.store.failSignal(b.rows[0].category) {
		return refusal(1)
	}
	for _, r := range b.rows {
		b.store.stored[r.app]++
	}
	return nil
}

func refusal(code int32) error {
	return fmt.Errorf("send: %w", &clickhouse.Exception{Code: code, Message: "refused"})
}

func accept([]row) error { return nil }

func write(t *testing.T, w *BatchWriter, app, id string, n int) {
	t.Helper()
	for range n {
		require.NoError(t, w.Write(t.Context(), &v1.ArgusSignal{SignalId: id, Source: &v1.Source{AppId: app}}))
	}
}

const lostMetric = "argus_storage_signals_lost_total"

// Signals that are fine are not lost because the server refuses an insert for a while,
// or because of its size.
func TestBatchWriter_KeepsGoodSignals(t *testing.T) {
	for _, batchSize := range []int{500, 5000} {
		t.Run(fmt.Sprint("large inserts are refused, batch size ", batchSize), func(t *testing.T) {
			reg := prometheus.NewRegistry()
			store := &fakeStore{stored: map[string]int{}, fail: func(insert []row) error {
				if len(insert) > 1000 {
					return refusal(241)
				}
				return nil
			}}
			w, err := NewBatchWriter(t.Context(), &ClickHouse{conn: store}, batchSize, time.Hour, metrics.NewStorage(reg), nil)
			require.NoError(t, err)
			write(t, w, "busy", "s", 3000)
			write(t, w, "small", "s", 10)
			assert.NoError(t, w.Close())
			assert.Equal(t, map[string]int{"busy": 3000, "small": 10}, store.stored)
			assert.Zero(t, counter(t, reg, lostMetric, ""))
		})
	}

	t.Run("too many parts for a moment", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		store := &fakeStore{stored: map[string]int{}}
		store.fail = func([]row) error {
			if store.inserts <= 4 {
				return refusal(252)
			}
			return nil
		}
		w, err := NewBatchWriter(t.Context(), &ClickHouse{conn: store}, 500, time.Hour, metrics.NewStorage(reg), nil)
		require.NoError(t, err)
		for _, app := range []string{"a", "b", "c", "d"} {
			write(t, w, app, "s", 5)
		}
		assert.NoError(t, w.Close())
		assert.Equal(t, map[string]int{"a": 5, "b": 5, "c": 5, "d": 5}, store.stored)
		assert.Zero(t, counter(t, reg, lostMetric, ""))
	})
}

// flushes returns a writer that flushes only when flush is called, as if the time to
// wait after the last one were over.
func flushes(t *testing.T, store *fakeStore) (w *BatchWriter, flush func() int, reg *prometheus.Registry) {
	reg = prometheus.NewRegistry()
	store.stored = map[string]int{}
	w = newBatchWriter(t.Context(), &ClickHouse{conn: store}, 500, time.Hour, metrics.NewStorage(reg), nil)
	return w, func() int {
		w.retryAfter, w.pauseUntil = time.Time{}, time.Time{}
		for _, it := range w.alone {
			it.next = time.Time{}
		}
		before := store.inserts
		_, _ = w.flush(t.Context(), false)
		return store.inserts - before
	}, reg
}

func refuseBad(insert []row) error {
	if slices.ContainsFunc(insert, func(r row) bool { return r.id == "bad" }) {
		return refusal(1)
	}
	return nil
}

func TestBatchWriter_BadSignal(t *testing.T) {
	store := &fakeStore{fail: refuseBad}
	w, flush, reg := flushes(t, store)
	logs, observed := observer.New(zap.DebugLevel)
	w.log = zap.New(logs)
	write(t, w, "a", "s", 321)
	write(t, w, "a", "bad", 1)
	write(t, w, "a", "s", 178)

	// The search starts at a random place, so it can need a second flush, seldom a third
	rounds := 0
	for ; rounds == 0 || len(w.refused) > 0 && rounds < 5; rounds++ {
		n := flush()
		t.Logf("%d inserts to find 1 bad signal in 500", n)
		assert.LessOrEqual(t, n, maxNewInserts+maxRetries)
	}
	assert.LessOrEqual(t, rounds, 3)
	assert.Equal(t, map[string]int{"a": 499}, store.stored, "the good ones are all stored")
	require.Len(t, w.alone, 1)
	refusals := w.alone[0].refusals
	assert.LessOrEqual(t, refusals, rounds)
	for range 10 {
		assert.Equal(t, 1, flush())
	}
	require.Len(t, w.alone, 1, "nothing else was stored, so the server may be at fault")
	assert.Equal(t, refusals, w.alone[0].refusals)

	for i := range maxRefusals - refusals {
		assert.Zero(t, counter(t, reg, lostMetric, ""), i)
		write(t, w, "a", "s", 1)
		flush()
	}
	assert.Zero(t, w.held)
	assert.EqualValues(t, 1, counter(t, reg, lostMetric, ""))
	given := observed.FilterMessage("signal refused by ClickHouse, given up").All()
	require.Len(t, given, 1)
	for name := range given[0].ContextMap() {
		assert.Contains(t, []string{"app_id", "signals", "bytes", "clickhouse_code"}, name)
	}
	assert.NoError(t, w.Close())
}

func TestBatchWriter_BadSignalsDoNotBlock(t *testing.T) {
	store := &fakeStore{fail: refuseBad}
	w, flush, reg := flushes(t, store)
	write(t, w, "a", "bad", 1200)
	write(t, w, "a", "s", 1)
	write(t, w, "a", "bad", 299)
	write(t, w, "b", "s", 500)
	flush()
	assert.Equal(t, 500, store.stored["b"])

	rounds := 1
	for ; store.stored["a"] == 0 && rounds < 1000; rounds++ {
		assert.LessOrEqual(t, flush(), maxNewInserts+maxRetries)
	}
	t.Logf("%d flushes to find 1 good signal among 1499 bad ones", rounds)
	assert.Equal(t, 1, store.stored["a"])

	// Those known to be bad, over 1000 by now, come after the ones refused together
	write(t, w, "c", "s", 1)
	write(t, w, "c", "bad", 1)
	for range 60 {
		flush()
	}
	assert.Equal(t, 1, store.stored["c"])
	assert.LessOrEqual(t, counter(t, reg, lostMetric, ""), 1500.0)
}

func TestBatchWriter_ServerRefusesEverything(t *testing.T) {
	store := &fakeStore{fail: func([]row) error { return refusal(241) }}
	w, flush, reg := flushes(t, store)
	write(t, w, "a", "s", 6000)
	var waits []time.Duration
	for range 20 {
		assert.LessOrEqual(t, flush(), maxNewInserts+maxRetries)
		waits = append(waits, w.backoff)
	}
	assert.Equal(t, []time.Duration{1e9, 2e9, 4e9, 8e9, 16e9, 30e9, 30e9}, waits[:7])
	assert.Zero(t, counter(t, reg, lostMetric, ""))

	// Before the time is over nothing is sent
	write(t, w, "a", "s", 1)
	flush()
	before := store.inserts
	_, err := w.flush(t.Context(), false)
	assert.NoError(t, err)
	assert.Equal(t, before, store.inserts)

	store.fail = accept
	total := 0
	for range 3 {
		total += flush()
	}
	t.Logf("%d inserts for the 6001 signals afterwards", total)
	assert.Equal(t, map[string]int{"a": 6001}, store.stored)
	assert.Zero(t, w.backoff)
}

func TestBatchWriter_Outage(t *testing.T) {
	for _, outage := range []error{errors.New("connection refused"), context.DeadlineExceeded, refusal(159), refusal(209)} {
		store := &fakeStore{}
		w, flush, reg := flushes(t, store)
		store.fail = func([]row) error {
			assert.NoError(t, w.Write(t.Context(), &v1.ArgusSignal{}), "an insert must not block Write")
			return outage
		}
		write(t, w, "a", "s", 1000)
		for range 10 {
			assert.Equal(t, 1, flush(), outage)
		}
		assert.Zero(t, counter(t, reg, lostMetric, ""))
		assert.Len(t, w.buffer, 1010)

		store.fail = func([]row) error { return outage }
		err := w.Close()
		assert.ErrorIs(t, err, outage)
		assert.ErrorContains(t, err, "1010 signals lost")
		assert.EqualValues(t, 1010, counter(t, reg, lostMetric, ""))
	}
}

// A full buffer leaves signals in the queue, where senders get 429 for more.
func TestBatchWriter_FullBuffer(t *testing.T) {
	store := &fakeStore{fail: func([]row) error { return errors.New("connection refused") }}
	w, flush, reg := flushes(t, store)
	queue := &mockDequeuer{ch: make(chan *v1.ArgusSignal, 100)}
	go DrainWorker(t.Context(), queue, w, nil)
	fill := func(n int, sig *v1.ArgusSignal) {
		for range n {
			queue.ch <- sig
		}
	}
	fill(minHeldSignals+50, &v1.ArgusSignal{Source: &v1.Source{AppId: "a"}})
	held := func() int {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.held
	}
	time.Sleep(100 * time.Millisecond)
	flush()
	assert.Equal(t, minHeldSignals, held())
	assert.Len(t, queue.ch, 49, "one more waits in Write")

	store.fail = accept
	assert.Eventually(t, func() bool { flush(); return store.stored["a"] == minHeldSignals+50 }, 5*time.Second, 30*time.Millisecond)
	assert.Zero(t, counter(t, reg, lostMetric, ""))

	// By size too, and also each insert
	store.fail = func(insert []row) error {
		assert.LessOrEqual(t, len(insert), 2)
		return nil
	}
	fill(100, &v1.ArgusSignal{Category: strings.Repeat("x", 3<<20)})
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, 86, held())
	assert.Eventually(t, func() bool { flush(); return store.stored[""] == 100 }, 5*time.Second, 30*time.Millisecond)
}

func TestDrainWorker_CountsWhatAClosedWriterRefuses(t *testing.T) {
	w, _, reg := flushes(t, &fakeStore{fail: accept})
	require.NoError(t, w.Close())
	queue := &mockDequeuer{ch: make(chan *v1.ArgusSignal, 1)}
	queue.ch <- &v1.ArgusSignal{}
	DrainWorker(t.Context(), queue, w, nil)
	assert.EqualValues(t, 1, counter(t, reg, lostMetric, ""))
}

// If nothing else can come in, a trace of a refused signal shows whether ClickHouse
// stores anything.
func TestBatchWriter_FullOfRefusedSignals(t *testing.T) {
	store := &fakeStore{fail: func([]row) error { return refusal(241) }}
	w, flush, reg := flushes(t, store)
	fill := func() {
		for n := 0; ; n++ {
			added, err := w.add(&item{sig: &v1.ArgusSignal{SignalId: "bad", Source: &v1.Source{AppId: "a"}}})
			require.NoError(t, err)
			if !added {
				t.Logf("%d bad signals added", n)
				return
			}
		}
	}
	fill()
	for range 100 {
		assert.LessOrEqual(t, flush(), maxNewInserts+maxRetries+1)
	}
	assert.Equal(t, minHeldSignals, w.held)
	assert.Zero(t, counter(t, reg, lostMetric, ""), "the server refuses everything")

	// Traces have the ID of the signal, so they are told apart by their category
	traces := 0
	store.failSignal = func(category string) bool {
		traces += len(category) / len(traceCategory)
		return category != traceCategory
	}
	store.fail = accept
	rounds := 0
	for ; w.held == minHeldSignals && rounds < 5000; rounds++ {
		flush()
	}
	t.Logf("room after %d flushes and %d traces", rounds, traces)
	assert.Less(t, w.held, minHeldSignals)
	assert.Less(t, rounds, 700)
	assert.EqualValues(t, minHeldSignals-w.held, counter(t, reg, lostMetric, ""))
}

// Many bad signals must not keep the good ones that came with others from being stored.
func TestBatchWriter_GoodAmongManyBad(t *testing.T) {
	store := &fakeStore{fail: refuseBad}
	w, flush, reg := flushes(t, store)
	for range 2 {
		write(t, w, "a", "bad", 5000)
		flush()
	}
	for range 20 {
		write(t, w, "b", "s", 499)
		write(t, w, "b", "bad", 1)
	}
	rounds, most := 0, 0
	for ; store.stored["b"] < 9980 && rounds < 1000; rounds++ {
		before := store.stored["b"]
		assert.LessOrEqual(t, flush(), maxNewInserts+maxRetries+1)
		if store.stored["b"] > before {
			assert.LessOrEqual(t, w.backoff, minBackoff)
		}
		if store.stored["b"] < 9000 {
			most = rounds + 1
		}
	}
	t.Logf("9000 of 9980 after %d flushes, all after %d", most, rounds)
	assert.Equal(t, 9980, store.stored["b"])
	assert.Less(t, most, 60)
	assert.LessOrEqual(t, counter(t, reg, lostMetric, ""), 10020.0)
}

// counter returns the value of a counter with one of its labels, or of one without.
func counter(t *testing.T, reg *prometheus.Registry, name, label string) (total float64) {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, family := range families {
		for _, m := range family.GetMetric() {
			if family.GetName() == name && (label == "" || m.GetLabel()[0].GetValue() == label) {
				total += m.GetCounter().GetValue()
			}
		}
	}
	return total
}
