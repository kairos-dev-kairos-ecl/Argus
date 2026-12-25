//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/argusxdr/argus/internal/storage"
	"github.com/argusxdr/argus/internal/testdb"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openSignals connects as the main user, which creates the signals table if the
// server does not have one yet.
func openSignals(t *testing.T) *storage.ClickHouse {
	t.Helper()
	ch, err := storage.NewClickHouse(context.Background(), testdb.Env(t, "ARGUS_TEST_CLICKHOUSE_DSN"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ch.Close() })
	return ch
}

func TestNewClickHouse_UsesTheUserAndDatabaseOfTheDSN(t *testing.T) {
	var user, database string
	require.NoError(t, openSignals(t).Conn().
		QueryRow(context.Background(), `SELECT currentUser(), currentDatabase()`).Scan(&user, &database))
	assert.Equal(t, "argus", user)
	assert.Equal(t, "default", database)
}

// openQueryClient connects as argus_query, after making sure that the table it
// may read exists.
func openQueryClient(t *testing.T) *storage.QueryClient {
	t.Helper()
	openSignals(t)
	client, err := storage.NewQueryClient(testdb.Env(t, "ARGUS_TEST_CLICKHOUSE_QUERY_DSN"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestQueryClient_ReadsSignals(t *testing.T) {
	client := openQueryClient(t)

	rows, err := client.Query(context.Background(), `SELECT count() >= 0 AS a FROM signals`)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.JSONEq(t, `{"a": 1}`, string(rows[0]))

	// A deadline must not make the driver send a setting: this user may not
	// change any
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = client.Query(ctx, `SELECT count() FROM signals`)
	require.NoError(t, err)

	rows, err = client.Query(context.Background(), `SELECT number FROM numbers(10000)`)
	require.NoError(t, err)
	assert.Len(t, rows, 10000, "the row limit is inclusive")

	rows, err = client.Query(context.Background(), `SELECT signal_id FROM signals WHERE 0`)
	require.NoError(t, err)
	assert.NotNil(t, rows, "no rows must encode as [], not null")
}

// What ClickHouse itself refuses argus_query, without the checks of QueryClient.
func TestQueryUser_Grants(t *testing.T) {
	openSignals(t)
	opts, err := clickhouse.ParseDSN(testdb.Env(t, "ARGUS_TEST_CLICKHOUSE_QUERY_DSN"))
	require.NoError(t, err)
	conn, err := clickhouse.Open(opts)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	for _, sql := range []string{
		`INSERT INTO signals (signal_id) VALUES ('x')`,
		`DROP TABLE signals`,
		`SET readonly = 0`,
		`SELECT 1 SETTINGS max_execution_time = 0`,
		`SELECT 1 SETTINGS limit = 1`,
		`SELECT name FROM system.users`,
		`SELECT query FROM system.query_log`,
		`SELECT query FROM system.processes`,
		`SELECT * FROM (SELECT name FROM system.users SETTINGS readonly = 0)`,
		`SELECT * FROM file('/etc/passwd', LineAsString)`,
		`SELECT * FROM url('http://127.0.0.1:1/', CSV, 'a String')`,
		`SELECT * FROM urlCluster('default', 'http://127.0.0.1:1/', 'CSV', 'a String')`,
		`SELECT * FROM remote('127.0.0.1', system.one)`,
		`SELECT * FROM cluster('default', system.one)`,
		`SELECT * FROM s3('http://127.0.0.1:1/bucket/key', 'CSV', 'a String')`,
		`SELECT * FROM gcs('http://127.0.0.1:1/bucket/key', 'CSV', 'a String')`,
		`SELECT * FROM hdfs('hdfs://127.0.0.1:1/x', 'CSV', 'a String')`,
		`SELECT * FROM mysql('127.0.0.1:1', 'd', 't', 'u', 'p')`,
		`SELECT * FROM postgresql('127.0.0.1:1', 'd', 't', 'u', 'p')`,
		`SELECT * FROM jdbc('x', 'y', 'z')`,
		`SELECT * FROM odbc('x', 'y', 'z')`,
		`SELECT * FROM executable('x.sh', 'CSV', 'a String')`,
		`SELECT * FROM input('a String')`,
		`SELECT * FROM merge('system', '.*')`,
		`SELECT * FROM dictionary('d')`,
		// The limits hold for the whole query, whatever a part of it asks for
		`SELECT length(groupArray(s)) FROM (SELECT repeat('x', 1000000) AS s FROM numbers(3000) SETTINGS max_memory_usage = 0)`,
	} {
		var exception *clickhouse.Exception
		assert.ErrorAs(t, conn.Exec(context.Background(), sql), &exception, sql)
	}
}

func TestQueryClient_Refuses(t *testing.T) {
	client := openQueryClient(t)
	const describe = "DESCRIBE TABLE urlCluster('default', 'http://127.0.0.1:1/', 'CSVWithNames')"

	for _, tc := range []struct {
		sql  string
		want error
	}{
		{`INSERT INTO signals (signal_id) VALUES ('x')`, storage.ErrQueryNotSelect},
		{`DROP TABLE signals`, storage.ErrQueryNotSelect},
		{`SHOW TABLES`, storage.ErrQueryNotSelect},
		{`SET readonly = 0`, storage.ErrQueryNotSelect},
		{describe, storage.ErrQueryNotSelect},
		{"/* SELECT */ " + describe, storage.ErrQueryNotSelect},
		{"-- SELECT\n" + describe, storage.ErrQueryNotSelect},
		{"# SELECT\n" + describe, storage.ErrQueryNotSelect},

		{``, storage.ErrQueryRejected},
		{`--`, storage.ErrQueryRejected},
		{`/* SELECT 1`, storage.ErrQueryRejected},
		{`SELECTED`, storage.ErrQueryRejected},
		{`SELECT 1; SELECT 2`, storage.ErrQueryRejected},
		{"SELECT 1; " + describe, storage.ErrQueryRejected},
		{"/**/SELECT 1;\n--\n" + describe, storage.ErrQueryRejected},
		{`SELECT * FROM (` + describe + `)`, storage.ErrQueryRejected},
		{`WITH 1 AS x INSERT INTO signals (signal_id) SELECT 'x'`, storage.ErrQueryRejected},
		{`SELECT name FROM system.users`, storage.ErrQueryRejected},
		{`SELECT {x:String}`, storage.ErrQueryRejected},

		{`SELECT 1 SETTINGS max_execution_time = 0`, storage.ErrQuerySettings},
		{`SELECT * FROM (SELECT 1 SETTINGS readonly = 0)`, storage.ErrQuerySettings},
		{`SELECT 1 UNION ALL (SELECT 1 settings max_result_rows = 0)`, storage.ErrQuerySettings},

		// Limits. ClickHouse itself does not count the rows of the second.
		{`SELECT number FROM numbers(10001)`, storage.ErrQueryTooLarge},
		{`SELECT arrayJoin(range(10001))`, storage.ErrQueryTooLarge},
		{`SELECT arrayStringConcat(arrayWithConstant(1000000, 'x')) FROM numbers(40)`, storage.ErrQueryTooLarge},
		{`SELECT toLowCardinality(arrayStringConcat(arrayWithConstant(1000000, 'x'))) FROM numbers(40)`, storage.ErrQueryTooLarge},
		{`SELECT arrayWithConstant(20000000, 'x')`, storage.ErrQueryMemory},
		{`SELECT arrayWithConstant(3000000, 1) FROM numbers(7)`, storage.ErrQueryTooLarge},
		{`SELECT length(groupArray(arrayStringConcat(arrayWithConstant(1000000, 'x')))) FROM numbers(3000)`, storage.ErrQueryMemory},
	} {
		_, err := client.Query(context.Background(), tc.sql)
		assert.ErrorIs(t, err, tc.want, "%q", tc.sql)
	}

	// Refusals leave the client usable
	_, err := client.Query(context.Background(), `SELECT count() FROM signals`)
	assert.NoError(t, err)
}

// ClickHouse quotes a value that it cannot parse in the text of the error, and
// spends many times its size on that outside of its memory limits.
func TestQueryClient_LimitsErrorText(t *testing.T) {
	client := openQueryClient(t)
	bad := func(megabytes int) string {
		return fmt.Sprintf(`SELECT toUUID(arrayStringConcat(arrayWithConstant(%d, a)))
			FROM (SELECT materialize(arrayStringConcat(arrayWithConstant(100000, 'x'))) AS a)`, megabytes*10)
	}
	var err error
	peak := heapPeak(func() { _, err = client.Query(context.Background(), bad(20)) })
	t.Logf("peak heap %d MB", peak)
	assert.ErrorIs(t, err, storage.ErrQueryRejected)
	assert.Less(t, len(fmt.Sprint(err)), 1000, "the text must not be copied")
	var exception *clickhouse.Exception
	require.ErrorAs(t, err, &exception)
	assert.EqualValues(t, 6, exception.Code)
	assert.Empty(t, exception.Message, "it holds the value")
	assert.Less(t, peak, uint64(100), "MB of heap")
}

// The profile keeps values small enough, not the client: the size of an error
// depends on that of the longest string.
func TestQueryUser_MemoryLimits(t *testing.T) {
	openSignals(t)
	opts, err := clickhouse.ParseDSN(testdb.Env(t, "ARGUS_TEST_CLICKHOUSE_QUERY_DSN"))
	require.NoError(t, err)
	conn, err := clickhouse.Open(opts)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	var query, user, log, threads string
	require.NoError(t, conn.QueryRow(context.Background(), `SELECT toString(getSetting('max_memory_usage')),
		toString(getSetting('max_memory_usage_for_user')), toString(getSetting('log_queries')),
		toString(getSetting('max_threads'))`).Scan(&query, &user, &log, &threads))
	assert.Equal(t, []string{"200000000", "600000000", "false", "1"}, []string{query, user, log, threads})
}

func TestQueryClient_RefusesWhatWouldBeWrong(t *testing.T) {
	client := openQueryClient(t)
	for sql, want := range map[string]error{
		`SELECT *, upper(c) AS c FROM (SELECT concat('x', toString(number)) AS c FROM numbers(2))`: storage.ErrQueryColumns,
		`SELECT number, number FROM numbers(2)`:                                                    storage.ErrQueryColumns,
		`SELECT number % 2 AS k, count() FROM numbers(5) GROUP BY k WITH TOTALS`:                   storage.ErrQueryTotals,
		`SELECT * FROM (SELECT number AS k, count() FROM numbers(5) GROUP BY k with totals)`:       storage.ErrQueryTotals,
	} {
		rows, err := client.Query(context.Background(), sql)
		assert.ErrorIs(t, err, want, "%s: %s", sql, rows)
	}
	for _, sql := range []string{
		`SELECT 'a":1,"b' AS a, '{"b":[{"b":1}],"a":"\\' AS b, [map('a', 1)] AS c, (1, 'x') AS "d""e", map('a', (1, [2])) AS e`,
		`WITH totals AS (SELECT 1 AS x) SELECT x FROM totals`,
		`WITH TOTALS AS (SELECT 1 AS x) SELECT x FROM TOTALS`,
	} {
		_, err := client.Query(context.Background(), sql)
		assert.NoError(t, err, sql)
	}
}

func TestQueryClient_TimeLimit(t *testing.T) {
	client := openQueryClient(t)
	const slow = `SELECT count() FROM numbers(1000000000000) WHERE NOT ignore(sipHash64(number))`

	start := time.Now()
	_, err := client.Query(context.Background(), slow)
	assert.ErrorIs(t, err, storage.ErrQueryTimeout)
	assert.ErrorContains(t, err, "159", "ended by ClickHouse")
	assert.InDelta(t, 10, time.Since(start).Seconds(), 2)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = client.Query(ctx, slow)
	assert.ErrorIs(t, err, storage.ErrQueryTimeout, "the caller's deadline")
}

func TestQueryClient_RefusesUnsafeUsers(t *testing.T) {
	client, err := storage.NewQueryClient(testdb.Env(t, "ARGUS_TEST_CLICKHOUSE_DSN"))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	_, err = client.Query(context.Background(), `SELECT 1`)
	assert.ErrorIs(t, err, storage.ErrQueryUnavailable)
	assert.ErrorContains(t, err, "not restricted", "the main user")

	dsn, err := url.Parse(testdb.Env(t, "ARGUS_TEST_CLICKHOUSE_QUERY_DSN"))
	require.NoError(t, err)
	dsn.User = url.User("argus_query")
	_, err = storage.NewQueryClient(dsn.String())
	assert.ErrorContains(t, err, "no password")
}

// heapPeak runs f and returns the highest heap use seen meanwhile, over what was
// in use before, in megabytes.
func heapPeak(f func()) uint64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC() // the first one only marks pooled buffers
	runtime.ReadMemStats(&m)
	base, peak := m.HeapAlloc, m.HeapAlloc
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	for {
		select {
		case <-done:
			return (peak - base) >> 20
		case <-time.After(5 * time.Millisecond):
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapAlloc)
		}
	}
}

// However a result is made up, reading it must take little memory. The sizes are
// such that most get past the memory limit of ClickHouse.
func TestQueryClient_LimitsMemory(t *testing.T) {
	client := openQueryClient(t)
	array := func(n int, element string) string {
		return fmt.Sprintf(`SELECT arrayWithConstant(%d, %s) AS x`, n, element)
	}
	columns := make([]string, 1000)
	for i := range columns {
		columns[i] = fmt.Sprintf("number AS c%d", i)
	}

	for name, sql := range map[string]string{
		"stopped by ClickHouse":      `SELECT arrayStringConcat(arrayWithConstant(1000000, 'x')) AS s FROM (SELECT number FROM numbers(1000000000) WHERE number % 65536 = 0) LIMIT 1500`,
		"no table, small rows":       `SELECT arrayJoin(arrayMap(x -> arrayStringConcat(arrayWithConstant(1000000, 'x')), range(200)))`,
		"no table, one huge block":   `SELECT arrayJoin(arrayMap(x -> arrayStringConcat(arrayWithConstant(1000000, 'x')), range(400)))`,
		"no table, one value":        `SELECT arrayStringConcat(arrayMap(x -> arrayStringConcat(arrayWithConstant(1000000, 'x')), range(100)))`,
		"text that grows in JSON":    `SELECT arrayStringConcat(arrayMap(x -> arrayStringConcat(arrayWithConstant(1000000, '"')), range(20)))`,
		"low cardinality":            `SELECT toLowCardinality(arrayStringConcat(arrayWithConstant(1000000, 'x'))) FROM numbers(10000)`,
		"Array(Tuple)":               array(2000000, `tuple(1)`),
		"Array(named Tuple)":         array(2000000, `CAST(tuple(1) AS Tuple(a UInt8))`),
		"Array(empty Tuple)":         array(3000000, `tuple()`),
		"Array(Map)":                 array(1500000, `map('a', 1)`),
		"Array(empty Map)":           array(3000000, `CAST(map() AS Map(String, String))`),
		"Array(Array)":               array(1500000, `[1, 2]`),
		"Array(empty Array)":         array(3000000, `CAST([] AS Array(UInt8))`),
		"Array(Date)":                array(3000000, `toDate('2020-01-01')`),
		"Array(DateTime64)":          array(3000000, `now64()`),
		"Array(Enum8)":               array(3000000, `CAST('a' AS Enum8('a' = 1))`),
		"Array(Enum8), long name":    array(300000, `CAST('`+strings.Repeat("a", 1000)+`' AS Enum8('`+strings.Repeat("a", 1000)+`' = 1))`),
		"Array(Nullable(UInt8))":     array(3000000, `toNullable(1)`),
		"Array(Nullable(String))":    array(3000000, `toNullable('')`),
		"Array(LowCardinality)":      array(200000, `toLowCardinality(arrayStringConcat(arrayWithConstant(1000, 'x')))`),
		"Array(String), empty":       array(3000000, `''`),
		"Array(String), first long":  `SELECT arrayPushFront(arrayWithConstant(2000000, ''), arrayStringConcat(arrayWithConstant(127, 'x'))) AS x`,
		"Array(Bool)":                array(3000000, `true`),
		"Array(UInt64)":              array(3000000, `toUInt64(1)`),
		"Array(UInt256)":             array(4000000, `toUInt256(1)`),
		"Map":                        `SELECT mapFromArrays(range(1000000), range(1000000))`,
		"Tuple of arrays":            `SELECT tuple(1, arrayWithConstant(5000000, true))`,
		"many columns":               `SELECT ` + strings.Join(columns, ", ") + ` FROM numbers(10000)`,
		"long column name":           `SELECT 1 AS ` + strings.Repeat("a", 10000) + ` FROM numbers(10000)`,
		"long column name, few rows": `SELECT ` + strings.Repeat("[", 20) + `1` + strings.Repeat("]", 20) + ` AS ` + strings.Repeat("a", 200000) + ` FROM numbers(1000)`,
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			peak := heapPeak(func() { _, err = client.Query(context.Background(), sql) })
			t.Logf("peak heap %d MB, %.120v", peak, err)
			if err != nil { // some fit in 32 MB
				assert.True(t, errors.Is(err, storage.ErrQueryTooLarge) || errors.Is(err, storage.ErrQueryMemory), err)
			}
			assert.Less(t, peak, uint64(300), "MB of heap")
		})
	}

	// The most that is let through: 32 MB of rows, small and large
	for _, sql := range []string{
		`SELECT arrayStringConcat(arrayWithConstant(3200, 'x')) AS s FROM numbers(10000)`,
		`SELECT arrayStringConcat(arrayMap(x -> arrayStringConcat(arrayWithConstant(1000000, 'x')), range(3))) AS s FROM numbers(10)`,
		array(6000000, `toUInt32(1234)`),
	} {
		var err error
		peak := heapPeak(func() { _, err = client.Query(context.Background(), sql) })
		t.Logf("let through: peak heap %d MB", peak)
		assert.NoError(t, err, sql)
		assert.Less(t, peak, uint64(300), "MB of heap")
	}

	_, err := client.Query(context.Background(), `SELECT * FROM signals LIMIT 1000`)
	assert.NoError(t, err, "still usable")
}

// Formatting writes a in "a BETWEEN 1 AND 2" twice, so nesting doubles the text
// each time.
func TestQueryClient_LimitsFormattedSQL(t *testing.T) {
	client := openQueryClient(t)
	sql := "number"
	for range 16 {
		sql = "(" + sql + " BETWEEN 1 AND 2)"
	}
	var err error
	peak := heapPeak(func() { _, err = client.Query(context.Background(), "SELECT "+sql+" FROM numbers(1)") })
	t.Logf("peak heap %d MB, %.120v", peak, err)
	assert.ErrorIs(t, err, storage.ErrQueryRejected)
	assert.Less(t, peak, uint64(50), "MB of heap")
}

func TestQueryClient_AcceptsOrdinarySQL(t *testing.T) {
	client := openQueryClient(t)

	for _, sql := range []string{
		"-- newest first\nSELECT 1",
		"/* a */ /* b */\n-- c\n\tselect 1",
		"/* DROP TABLE signals */ WITH 1 AS x SELECT x",
		"SELECT 1;",
		"SELECT 1 ; ",
		"SELECT 1; -- done",
		"SELECT 1 -- done;",
		"SELECT ';' AS s",
	} {
		rows, err := client.Query(context.Background(), sql)
		if assert.NoError(t, err, sql) {
			assert.Len(t, rows, 1, sql)
		}
	}
}

func TestQueryClient_QueryLimit(t *testing.T) {
	client := openQueryClient(t)

	for _, sql := range []string{
		`SELECT number FROM numbers(1000000)`, // over the row limit without it
		`SELECT number FROM numbers(1000000);`,
		`SELECT arrayJoin(range(1000))`,
		`SELECT 1 UNION ALL SELECT number FROM numbers(1000)`,
	} {
		rows, truncated, err := client.QueryLimit(context.Background(), uuid.NewString(), sql, 7)
		if assert.NoError(t, err, sql) {
			assert.Len(t, rows, 7, sql)
			assert.True(t, truncated, sql)
		}
	}
	for sql, n := range map[string]int{
		`SELECT number FROM numbers(7)`:         7,
		`SELECT number FROM numbers(6)`:         6,
		`SELECT number FROM numbers(6) WHERE 0`: 0,
	} {
		rows, truncated, err := client.QueryLimit(context.Background(), uuid.NewString(), sql, 7)
		if assert.NoError(t, err, sql) {
			assert.Len(t, rows, n, sql)
			assert.False(t, truncated, sql)
		}
	}
	_, _, err := client.QueryLimit(context.Background(), uuid.NewString(), `SELECT number, number FROM numbers(9)`, 7)
	assert.ErrorIs(t, err, storage.ErrQueryColumns)

	// The same rows in the same order as without a limit
	for _, sql := range []string{
		`SELECT number, sipHash64(number) AS h FROM numbers(1000000) ORDER BY h DESC`,
		`SELECT number % 1000 AS k, count() AS c, any(toString(number)) AS s FROM numbers(1000000) GROUP BY k ORDER BY k`,
		`SELECT n FROM ((SELECT number AS n FROM numbers(300000) ORDER BY n DESC) UNION ALL (SELECT 1)) ORDER BY n`,
		`SELECT number, row_number() OVER (ORDER BY sipHash64(number)) AS r FROM numbers(100000) ORDER BY r`,
	} {
		want, err := client.Query(context.Background(), sql+` LIMIT 900`)
		require.NoError(t, err, sql)
		got, truncated, err := client.QueryLimit(context.Background(), uuid.NewString(), sql, 900)
		require.NoError(t, err, sql)
		assert.True(t, truncated, sql)
		assert.Equal(t, want, got, sql)
	}
}

// The limit must reach the source of the rows. Otherwise ClickHouse writes whole
// blocks of 8192 as JSON first, and SELECT * takes too much memory.
func TestQueryClient_LimitSavesMemory(t *testing.T) {
	rows, truncated, err := openQueryClient(t).QueryLimit(context.Background(), uuid.NewString(),
		`SELECT number, concat(toString(number), '`+strings.Repeat("x", 20000)+`') AS s FROM numbers(80000)`, 1000)
	require.NoError(t, err)
	assert.Len(t, rows, 1000)
	assert.True(t, truncated)
}

func TestQueryClient_WritesValuesAsJSON(t *testing.T) {
	client := openQueryClient(t)
	rows, err := client.Query(context.Background(), `SELECT
		toUInt64(5) AS u, toFloat32(0.1) AS f, nan AS nan, -inf AS inf, NULL AS n, true AS b,
		toDateTime('2026-01-02 03:04:05', 'UTC') AS t, toDateTime64('2026-01-02 03:04:05.678', 3, 'UTC') AS t3, toDate('2026-01-02') AS d,
		[toUInt8(1), 2] AS a, map('k', [1]) AS m, (1, 'x') AS tup, CAST((1, 'x') AS Tuple(p UInt8, q String)) AS named,
		toDecimal128('12345678901234567890.123456789', 9) AS dec, unhex('ff') AS bad, '<\n"' AS s, 1 AS row, count(), 1 AS "a""b" FROM numbers(3)`)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.True(t, utf8.Valid(rows[0]))
	assert.JSONEq(t, `{"u":5, "f":0.1, "nan":null, "inf":null, "n":null, "b":true,
		"t":"2026-01-02T03:04:05Z", "t3":"2026-01-02T03:04:05.678Z", "d":"2026-01-02",
		"a":[1,2], "m":{"k":[1]}, "tup":[1,"x"], "named":{"p":1,"q":"x"},
		"dec":"12345678901234567890.123456789", "bad":"\ufffd", "s":"<\n\"", "row":1, "count()":3, "a\"b":1}`, string(rows[0]))
}

func TestQueryClient_KeepsOrder(t *testing.T) {
	rows, err := openQueryClient(t).Query(context.Background(),
		`SELECT sipHash64(number) AS h FROM numbers(1000000) ORDER BY h LIMIT 10000`)
	require.NoError(t, err)
	require.Len(t, rows, 10000)
	var last uint64
	for i := range rows {
		var row struct{ H uint64 }
		require.NoError(t, json.Unmarshal(rows[i], &row))
		require.GreaterOrEqual(t, row.H, last, "row %d", i)
		last = row.H
	}
}

// A query that Argus gives up on must be found under its ID until it has ended.
func TestQueryClient_ReportsAbandonedQueries(t *testing.T) {
	ch := openSignals(t)
	client := openQueryClient(t)
	const slow = `SELECT max(position(arrayStringConcat(arrayWithConstant(200000, 'a')), concat(arrayStringConcat(arrayWithConstant(100000, 'a')), 'b', toString(number)))) FROM numbers(1)`

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := client.Query(ctx, slow)
	assert.ErrorIs(t, err, storage.ErrQueryTimeout)
	var abandoned *storage.AbandonedError
	require.ErrorAs(t, err, &abandoned)
	running, err := ch.QueryRunning(context.Background(), abandoned.QueryID)
	require.NoError(t, err)
	assert.True(t, running)
	assert.Eventually(t, func() bool {
		running, err := ch.QueryRunning(context.Background(), abandoned.QueryID)
		return err == nil && !running
	}, time.Minute, 200*time.Millisecond)

	for _, sql := range []string{`SELECT nothing`, `SELECT file('x')`, `SELECT toUUID(toString(number)) FROM numbers(1)`} {
		_, err := client.Query(context.Background(), sql)
		assert.Error(t, err, sql)
		assert.False(t, errors.As(err, &abandoned), "%s has ended", sql)
	}
}

// ClickHouse does not stop these at its time limit, and Argus cannot either, so
// there must not be many of them. Each takes some seconds.
func TestQueryClient_SlowQueriesDoNotPileUp(t *testing.T) {
	ch := openSignals(t)
	client := openQueryClient(t)
	const slow = `SELECT max(position(arrayStringConcat(arrayWithConstant(200000, 'a')), concat(arrayStringConcat(arrayWithConstant(100000, 'a')), 'b', toString(number)))) AS pile_up FROM numbers(1)`
	running := func() (n uint64) {
		require.NoError(t, ch.Conn().QueryRow(context.Background(),
			`SELECT count() FROM system.processes WHERE user = 'argus_query'`).Scan(&n))
		return n
	}

	// Callers that give up and come back, more often than there are slots
	var most uint64
	var busy int
	for range 12 {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err := client.Query(ctx, slow)
		cancel()
		assert.Error(t, err)
		if errors.Is(err, storage.ErrQueryBusy) {
			busy++
		}
		most = max(most, running())
	}
	t.Logf("at most %d at once, %d refused", most, busy)
	assert.LessOrEqual(t, most, uint64(4))
	assert.Positive(t, busy)

	// Argus may start at such a moment
	late := openQueryClient(t)
	_, err := late.Query(context.Background(), `SELECT 1`)
	assert.ErrorIs(t, err, storage.ErrQueryBusy)

	assert.Eventually(t, func() bool { return running() == 0 }, time.Minute, 200*time.Millisecond)
	_, err = client.Query(context.Background(), `SELECT 1`)
	assert.NoError(t, err, "works again")
	_, err = late.Query(context.Background(), `SELECT 1`)
	assert.NoError(t, err, "works after a bad start")
}
