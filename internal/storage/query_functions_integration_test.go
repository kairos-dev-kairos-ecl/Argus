//go:build integration

package storage_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/argusxdr/argus/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// connectionTries is how often ClickHouse has tried to connect to a server.
func connectionTries(t *testing.T, ch *storage.ClickHouse) (n uint64) {
	t.Helper()
	require.NoError(t, ch.Conn().QueryRow(context.Background(),
		`SELECT sum(value) FROM system.events WHERE event = 'DistributedConnectionTries'`).Scan(&n))
	return n
}

// Ways to name a function. NET stands for a call that connects out, ARGS for its
// arguments, and NET2 and ARGS2 for the same inside a string.
var bypasses = map[string]string{
	"plain":                       `SELECT NET`,
	"file":                        `SELECT file('x')`,
	"upper case":                  `SELECT FILE('x')`,
	"backticks":                   "SELECT `hasColumnInTable`(ARGS)",
	"double quotes":               `SELECT "hasColumnInTable"(ARGS)`,
	"hex escape in backticks":     "SELECT `hasColumnInT\\x61ble`(ARGS)",
	"hex escape in double quotes": `SELECT "hasColumnInT\x61ble"(ARGS)`,
	"comment before parenthesis":  "SELECT hasColumnInTable /* x */ -- y\n (ARGS)",
	"inline window, partition":    `SELECT count() OVER (PARTITION BY NET) FROM numbers(1)`,
	"inline window, order":        `SELECT count() OVER (ORDER BY NET) FROM numbers(1)`,
	"inline window, frame":        `SELECT count() OVER (ORDER BY number ROWS BETWEEN NET PRECEDING AND CURRENT ROW) FROM numbers(1)`,
	"named window":                `SELECT count() OVER w FROM numbers(1) WINDOW w AS (PARTITION BY NET)`,
	"APPLY":                       `SELECT * APPLY file FROM (SELECT 'x' AS x)`,
	"APPLY in parentheses":        `SELECT * APPLY(file) FROM (SELECT 'x' AS x)`,
	"APPLY with a prefix":         `SELECT * APPLY(file, 'p_') FROM (SELECT 'x' AS x)`,
	"APPLY, quoted":               "SELECT * APPLY `fi\\x6ce` FROM (SELECT 'x' AS x)",
	"APPLY, lambda":               `SELECT * APPLY(x -> file(x)) FROM (SELECT 'x' AS x)`,
	"APPLY, bare lambda":          `SELECT * APPLY x -> file(x) FROM (SELECT 'x' AS x)`,
	"APPLY, second":               `SELECT * APPLY upper APPLY file FROM (SELECT 'x' AS x)`,
	"APPLY, parameter":            `SELECT * APPLY(quantile(NET)) FROM (SELECT 1 AS x)`,
	"COLUMNS APPLY":               `SELECT COLUMNS('x') APPLY file FROM (SELECT 'x' AS x)`,
	"qualified APPLY":             `SELECT t.* APPLY(file) FROM (SELECT 'x' AS x) AS t`,
	"REPLACE":                     `SELECT * REPLACE(file(x) AS x) FROM (SELECT 'x' AS x)`,
	"lambda":                      `SELECT arrayMap(x -> file(x), ['x'])`,
	"function as an argument":     `SELECT arrayMap(file, ['x'])`,
	"named lambda":                `WITH x -> file(x) AS upper SELECT upper('x')`,
	"CTE":                         `WITH c AS (SELECT NET AS a) SELECT a FROM c`,
	"WITH value":                  `WITH NET AS a SELECT a`,
	"UNION":                       `SELECT 1 UNION ALL SELECT NET`,
	"INTERSECT":                   `SELECT 1 INTERSECT (SELECT NET)`,
	"subquery":                    `SELECT * FROM (SELECT * FROM (SELECT NET))`,
	"scalar subquery":             `SELECT (SELECT NET)`,
	"JOIN":                        `SELECT 1 FROM numbers(1) AS a JOIN numbers(1) AS b ON a.number = b.number AND NET`,
	"ARRAY JOIN":                  `SELECT x FROM numbers(1) ARRAY JOIN [NET] AS x`,
	"WHERE":                       `SELECT 1 WHERE NET`,
	"PREWHERE":                    `SELECT 1 FROM signals PREWHERE NET`,
	"QUALIFY":                     `SELECT 1 FROM numbers(1) QUALIFY NET`,
	"GROUP BY":                    `SELECT count() GROUP BY NET`,
	"GROUPING SETS":               `SELECT count() FROM numbers(1) GROUP BY GROUPING SETS ((NET))`,
	"HAVING":                      `SELECT count() FROM numbers(1) HAVING NET`,
	"ORDER BY":                    `SELECT 1 ORDER BY NET`,
	"INTERPOLATE":                 `SELECT number AS n, 'x' AS s FROM numbers(1) ORDER BY n WITH FILL TO 3 INTERPOLATE (s AS file(s))`,
	"FILL":                        `SELECT number AS n FROM numbers(1) ORDER BY n WITH FILL TO NET`,
	"LIMIT":                       `SELECT 1 LIMIT NET`,
	"LIMIT BY":                    `SELECT number FROM numbers(1) LIMIT 1 BY NET`,
	"FILTER":                      `SELECT count() FILTER (WHERE NET) FROM numbers(1)`,
	"parametric aggregate":        `SELECT quantile(NET)(number) FROM numbers(1)`,
	"aggregate argument":          `SELECT quantile(0.5)(NET) FROM numbers(1)`,
	"CASE":                        `SELECT CASE WHEN NET THEN 1 END`,
	"ternary":                     `SELECT 1 ? NET : 2`,
	"cast":                        `SELECT NET::String`,
	"INTERVAL":                    `SELECT now() + INTERVAL NET DAY`,
	"tuple, array, element":       `SELECT ([(NET, 1)][1]).1`,
	"right of IN":                 `SELECT 'x' IN file('x')`,
	"right of IN, table function": `SELECT 1 IN url('http://127.0.0.1:1/', CSV, 'a UInt8')`,
	"argument of numbers":         `SELECT * FROM numbers(NET)`,
	"alias":                       `SELECT NET AS f, f`,
	"values":                      `SELECT * FROM values('s String', 'x')`,
	"values, alias column":        `SELECT * FROM values('a String, s UInt8 ALIAS NET2', ('x'))`,
	"values, concatenated":        `SELECT s FROM values(concat('a String, s UInt8 ALIAS hasColumn', 'InTable(', 'ARGS2)'), ('x'))`,
	"values, nested":              `SELECT * FROM (SELECT * FROM (SELECT s FROM values(concat('a String, s UInt8 ALIAS hasColumn', 'InTable(', 'ARGS2)'), ('x'))))`,
	"VALUES in upper case":        `SELECT * FROM VALUES('s String', 'x')`,
	"values, right of IN":         `SELECT 1 IN values('s UInt8', 1)`,
	"generateRandom":              `SELECT * FROM generateRandom('a UInt8, s UInt8 ALIAS NET2') LIMIT 1`,
	"null":                        `SELECT * FROM null('a UInt8, s UInt8 ALIAS NET2')`,
	"format":                      `SELECT * FROM format(CSV, 'a String, s UInt8 ALIAS NET2', 'x')`,
	"view":                        `SELECT * FROM view(SELECT NET)`,
	"EXPLAIN":                     `SELECT * FROM (EXPLAIN SELECT NET)`,
	"viewExplain":                 `SELECT * FROM viewExplain('EXPLAIN', '', (SELECT 1))`,
	"aggregate named in a string": `SELECT arrayReduce('sum', [1])`,
	"dictGet":                     `SELECT dictGet('d', 'a', 1)`,
	"sleep":                       `SELECT sleep(1)`,
	"server metadata":             `SELECT hostName()`,
	"system variable":             `SELECT @@version`,
	"qualified name":              `SELECT default.count(1)`,
	"parametrised view":           `SELECT * FROM default.v(a = 1)`,

	// Quoted names that ClickHouse prints without the quotes
	"name with a call inside":    "SELECT `upper('a'), hasColumnInTable`(ARGS)",
	"name with a quote inside":   "SELECT `upper('` ,NET, '`(1)",
	"name with a comment inside": "SELECT `upper -- `(1), NET",
	"name with a comment start":  "SELECT `upper /* `(1), NET, ' */ '",
	"name with a newline inside": "SELECT `upper -- \n , hasColumnInTable`(ARGS)",
}

func TestQueryClient_RefusesFunctionsNotOnTheList(t *testing.T) {
	ch := openSignals(t)
	client := openQueryClient(t)
	// A closed port. Refused attempts count too, and need no listener that a
	// ClickHouse in a container can reach.
	const args = `'127.0.0.1:1', 'a', 'b', 'c'`
	quoted := strings.ReplaceAll(args, `'`, `\'`)
	expand := strings.NewReplacer(
		"NET2", `hasColumnInTable(`+quoted+`)`, "ARGS2", quoted,
		"NET", `hasColumnInTable(`+args+`)`, "ARGS", args)

	before := connectionTries(t, ch)
	_ = ch.Conn().Exec(context.Background(), expand.Replace(`SELECT NET`))
	require.Greater(t, connectionTries(t, ch), before, "a call must show, or the test proves nothing")

	for name, sql := range bypasses {
		t.Run(name, func(t *testing.T) {
			sql := expand.Replace(sql)
			before := connectionTries(t, ch)
			_, err := client.Query(context.Background(), sql)
			assert.True(t, errors.Is(err, storage.ErrQueryRejected) || errors.As(err, new(*storage.FunctionNotAllowedError)), "%v: %s", err, sql)
			assert.Equal(t, before, connectionTries(t, ch), "connected out: %s", sql)
			t.Log(err)
		})
	}
}

var analystQueries = []string{
	// The query page's own first query, the dashboard's, and those of
	// docs/REFERENCE_APPS.md
	`SELECT
  timestamp,
  layer,
  category,
  severity,
  signal_id
FROM signals
ORDER BY timestamp DESC
LIMIT 50`,
	`SELECT toStartOfHour(timestamp) AS hr, count() AS cnt FROM signals
	WHERE timestamp >= now() - INTERVAL 25 HOUR GROUP BY hr ORDER BY hr ASC`,
	`SELECT severity, count() AS cnt FROM signals WHERE timestamp >= now() - INTERVAL 1 HOUR GROUP BY severity ORDER BY severity`,
	`SELECT toStartOfHour(timestamp) AS hr, quantile(0.99)(duration_ms) AS p99 FROM signals
	WHERE timestamp >= now() - INTERVAL 25 HOUR AND duration_ms IS NOT NULL GROUP BY hr ORDER BY hr ASC`,
	`SELECT countIf(timestamp >= now() - INTERVAL 1 HOUR) AS last_hour,
	countIf(timestamp >= now() - INTERVAL 2 HOUR AND timestamp < now() - INTERVAL 1 HOUR) AS prev_hour,
	countDistinctIf(app_id, timestamp >= now() - INTERVAL 24 HOUR) AS apps FROM signals`,
	`-- Find slowest operations
	SELECT app_id, category, MAX(duration_ms) as max_latency FROM signals
	WHERE timestamp > now() - interval '1 hour' GROUP BY app_id, category ORDER BY max_latency DESC`,
	`SELECT app_id, layer, COUNT(*) as signal_count FROM signals
	WHERE category IN ('memory.retrieval', 'memory.storage') GROUP BY app_id, layer`,

	`SELECT * FROM signals WHERE app_id LIKE 'rag%' AND NOT (severity < 3 OR category ILIKE '%test%') LIMIT 5`,
	`SELECT app_id, quantiles(0.5, 0.9, 0.99)(duration_ms) AS q, round(avg(duration_ms), 2), COUNT(DISTINCT trace_id)
	FROM signals GROUP BY app_id HAVING count() > 1 ORDER BY q[3] DESC LIMIT 20`,
	`SELECT toStartOfInterval(timestamp, INTERVAL 5 MINUTE) AS t, layer, count() FILTER (WHERE severity >= 4) AS bad
	FROM signals GROUP BY t, layer ORDER BY t WITH FILL STEP INTERVAL 5 MINUTE LIMIT 100`,
	`SELECT toHour(timestamp) AS h, toDayOfWeek(timestamp), dateDiff('second', min(timestamp), max(timestamp)),
	formatDateTime(max(timestamp), '%Y-%m-%d %H:%i') FROM signals GROUP BY ALL ORDER BY ALL`,
	`SELECT arrayJoin(ctx_l8_permissions_used) AS permission, uniq(app_id) FROM signals GROUP BY permission ORDER BY 2 DESC`,
	`SELECT signal_id, arrayFilter(x -> x NOT IN ('read', 'write'), ctx_l8_permissions_used) AS extra,
	length(extra) AS n, arrayStringConcat(arrayMap((x, i) -> concat(toString(i), ':', upper(x)), extra, arrayEnumerate(extra)), ', ')
	FROM signals WHERE notEmpty(extra)`,
	`SELECT tag, count() FROM signals LEFT ARRAY JOIN ctx_l8_data_flow_tags AS tag GROUP BY tag`,
	`SELECT JSONExtractFloat(ctx_l6_category_scores, 'violence') AS v, JSONHas(ctx_l6_category_scores, 'hate'),
	JSONExtract(ifNull(ctx_l6_category_scores, '{}'), 'Map(String, Float64)') AS m, m['violence'], mapKeys(m)
	FROM signals WHERE isValidJSON(ctx_l6_category_scores) ORDER BY v DESC`,
	`SELECT ctx_l10_feature_flags['beta'] AS beta, mapContains(ctx_l10_custom_attributes, 'plan'), count() FROM signals GROUP BY 1, 2`,
	`SELECT app_id, timestamp, duration_ms,
	duration_ms - lagInFrame(duration_ms) OVER (PARTITION BY app_id ORDER BY timestamp ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) AS delta,
	row_number() OVER w AS n, avg(duration_ms) OVER (w ROWS BETWEEN 10 PRECEDING AND CURRENT ROW)
	FROM signals WINDOW w AS (PARTITION BY app_id ORDER BY timestamp) ORDER BY app_id, n LIMIT 100`,
	`WITH stats AS (SELECT app_id, avg(duration_ms) AS mean, stddevPop(duration_ms) AS sd FROM signals GROUP BY app_id)
	SELECT s.signal_id, (s.duration_ms - stats.mean) / nullIf(stats.sd, 0) AS z
	FROM signals AS s INNER JOIN stats ON s.app_id = stats.app_id WHERE abs(z) > 3 ORDER BY z DESC`,
	`SELECT a.trace_id, a.category, b.category, dateDiff('millisecond', a.timestamp, b.timestamp) AS gap FROM signals a
	JOIN signals b USING (trace_id) WHERE a.layer = 7 AND b.layer = 5 AND a.span_id != b.span_id LIMIT 10`,
	`SELECT child.signal_id FROM signals child LEFT JOIN signals parent
	ON child.parent_span_id = parent.span_id AND child.trace_id = parent.trace_id WHERE parent.span_id = ''`,
	`SELECT CASE WHEN severity >= 4 THEN 'high' WHEN severity = 3 THEN 'medium' ELSE 'low' END AS level,
	CASE layer WHEN 5 THEN 'output' ELSE 'other' END AS part, count() FROM signals GROUP BY level, part`,
	`SELECT user_id, groupUniqArray(10)(ctx_l9_client_ip) AS ips, topK(3)(category), argMax(category, timestamp),
	max(ctx_l6_prompt_injection_score) FROM signals WHERE user_id IS NOT NULL GROUP BY user_id HAVING length(ips) > 1`,
	`SELECT ctx_l9_client_ip, count() FROM signals
	WHERE isIPAddressInRange(assumeNotNull(ctx_l9_client_ip), '10.0.0.0/8') OR match(ctx_l9_user_agent, '(?i)curl|python')
	GROUP BY ctx_l9_client_ip`,
	`SELECT user_id, windowFunnel(600)(toDateTime(timestamp), ctx_l6_jailbreak_detected = 1, layer = 8, ctx_l9_status_code = 200) AS steps
	FROM signals GROUP BY user_id ORDER BY steps DESC`,
	`SELECT layer, category, sum(ctx_l5_total_tokens) FROM signals GROUP BY ROLLUP(layer, category) ORDER BY layer, category`,
	`SELECT layer, app_id, grouping(app_id), count() FROM signals GROUP BY GROUPING SETS ((layer), (layer, app_id), ())`,
	`SELECT 'apps' AS k, toString(uniqExact(app_id)) AS v FROM signals UNION ALL (SELECT 'last', toString(max(timestamp)) FROM signals)`,
	`SELECT signal_id FROM signals WHERE trace_id IN (SELECT trace_id FROM signals WHERE severity = 5) AND layer BETWEEN 5 AND 8`,
	`SELECT duration_ms::Int32, CAST(severity AS String), severity::Nullable(Decimal(10, 2)), toFloat64OrNull(app_version) FROM signals LIMIT 1`,
	`SELECT DISTINCT ON (app_id) app_id, category FROM signals ORDER BY app_id, timestamp DESC`,
	`SELECT * EXCEPT (ingested_at) REPLACE (upper(category) AS category) FROM signals LIMIT 1`,
	`SELECT COLUMNS('^ctx_l1_.*_pct$') APPLY(avg), COLUMNS('^ctx_l4_.*_ms$') APPLY(quantile(0.9)), COLUMNS('^ctx_l5_t') APPLY(x -> max(x)) FROM signals`,
	`SELECT EXTRACT(HOUR FROM timestamp), DATE_TRUNC('day', timestamp), TRIM(BOTH ' ' FROM category), SUBSTRING(category FROM 1 FOR 3),
	date_add(DAY, 1, timestamp), severity > 3 ? 'x' : 'y', category || '!' FROM signals LIMIT 1`,
	`SELECT row_number() OVER (PARTITION BY app_id ORDER BY timestamp DESC) AS n, app_id FROM signals QUALIFY n = 1`,
	`WITH RECURSIVE t AS (SELECT 1 AS n UNION ALL SELECT n + 1 FROM t WHERE n < 5) SELECT sum(n) FROM t`,
	`(SELECT 1) UNION ALL (SELECT 2)`,

	// Names of refused functions are fine as text, columns and aliases
	`SELECT 'file(' || 'hasColumnInTable(\'a\')' AS s, count() FROM signals WHERE category LIKE '%url(%' OR category = 'it''s sleep(1) -- /* " ` + "`" + `'`,
	`SELECT category AS file, file AS "url (x)", 1 AS format, 2 AS values /* sleep(3) */ FROM signals`,
	"SELECT 'é 日本 \\\\ \\n \\0', '😀' AS `emoji 😀 file(`",
}

func TestQueryClient_RunsAnalystQueries(t *testing.T) {
	ch := openSignals(t)
	client := openQueryClient(t)

	tree := func(sql string) (lines []string) {
		t.Helper()
		rows, err := ch.Conn().Query(context.Background(), "EXPLAIN QUERY TREE run_passes = 0 "+sql)
		require.NoError(t, err, sql)
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			lines = append(lines, line)
		}
		require.NoError(t, rows.Err())
		return lines
	}

	for _, sql := range analystQueries {
		rows, err := client.Query(context.Background(), sql)
		assert.NoError(t, err, sql)
		if len(rows) > 0 {
			direct, err := ch.Conn().Query(context.Background(), sql)
			require.NoError(t, err, sql)
			var row map[string]any
			require.NoError(t, json.Unmarshal(rows[0], &row))
			for _, name := range direct.Columns() {
				assert.Contains(t, row, name, sql)
			}
			require.NoError(t, direct.Close())
		}

		var formatted string
		require.NoError(t, ch.Conn().QueryRow(context.Background(), "SELECT formatQuerySingleLine(unhex(?))",
			hex.EncodeToString([]byte(sql))).Scan(&formatted))
		assert.Equal(t, tree(sql), tree(formatted), "formatting changed the meaning")
	}
}

func TestQueryClient_RefusesAggregateStates(t *testing.T) {
	client := openQueryClient(t)
	for _, sql := range []string{
		`SELECT CAST(unhex('0105') AS AggregateFunction(groupArray, UInt8))`,
		`SELECT unhex('0105')::AggregateFunction(groupArray, UInt8)`,
		`SELECT CAST(unhex('0105'), 'SimpleAggregateFunction(sum, UInt64)')`,
		`SELECT CAST(unhex('0105'), concat('Aggregate', 'Function(groupArray, UInt8)'))`,
		`WITH 'AggregateFunction(groupArray, UInt8)' AS t SELECT CAST(unhex('0105'), t)`,
		`SELECT CAST(unhex('0105'), (SELECT 'AggregateFunction(groupArray, UInt8)'))`,
		`SELECT accurateCastOrNull(unhex('0105'), unhex(hex('AggregateFunction(groupArray, UInt8)')))`,
		`SELECT JSONExtract('{"a":"x"}', 'a', 'AggregateFunction(groupArray, UInt8)')`,
		// Quoted names that look like syntax, and escapes inside the type's own quotes
		"SELECT tuple(CAST(`(`, 'AggregateFunction(groupArray, UInt8)'), 'String') AS x FROM (SELECT unhex('0105') AS `(`)",
		"SELECT CAST(`,`, 'AggregateFunction(groupArray, UInt8)') AS x FROM (SELECT unhex('0105') AS `,`)",
		"SELECT CAST(unhex('0105'), '`Aggregate\\\\x46unction`(groupArray, UInt8)')",
		"SELECT CAST(unhex('0105'), '`Aggregate\\x46unction`(groupArray, UInt8)')",
	} {
		_, err := client.Query(context.Background(), sql)
		assert.ErrorIs(t, err, storage.ErrQueryType, sql)
	}
}

func TestQueryClient_KeepsText(t *testing.T) {
	const text = "quotes ' \" ` \\ \\n \n\t\r\x01\x00 {x:String} ? $1 é 日本 😀 -- /* */ ;"
	literal := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(text)
	rows, err := openQueryClient(t).Query(context.Background(), `SELECT '`+literal+`' AS s`)
	require.NoError(t, err)
	var row struct{ S string }
	require.NoError(t, json.Unmarshal(rows[0], &row))
	assert.Equal(t, text, row.S)
}
