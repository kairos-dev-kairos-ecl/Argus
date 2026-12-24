package storage

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCheckFormattedQuery(t *testing.T) {
	refusedName := func(sql string) string {
		var refused *FunctionNotAllowedError
		if errors.As(checkFormattedQuery(sql), &refused) {
			return refused.Name
		}
		return ""
	}

	for _, sql := range []string{
		"SELECT 1",
		"(SELECT 1) UNION ALL (SELECT 2)",
		"WITH 1 AS x SELECT x, 1.5, 1e-5, 100000., -(-1), (a.1).2",
		"SELECT COUNTDistinct(a), sumIf(a, b), quantileExactArrayIf(0.5)(a, b), minMap(a, b)",
		`SELECT 'file(', 'it\'s file(', '\\', file, a AS file, "sleep", ` + "`x\\` file(`",
		"SELECT 'file(\n日本'",
		"SELECT * APPLY upper, * APPLY (toString, 'p_'), * APPLY file -> upper(file)",
		"SELECT * REPLACE (a AS b) FROM t WHERE (a IN (1)) AND (NOT (b))",
	} {
		assert.NoError(t, checkFormattedQuery(sql), sql)
	}

	for sql, name := range map[string]string{
		"SELECT file('x')":                       "file",
		"SELECT file\n('x')":                     "file",
		"SELECT `file`('x')":                     "file",
		`SELECT "file"('x')`:                     "file",
		"SELECT `upp\\er`('x')":                  `upp\er`,
		"SELECT '\\'', file('x')":                "file",
		"SELECT '\\\\', file('x'), ''":           "file",
		"SELECT upper(file('x'))":                "file",
		"SELECT * APPLY file":                    "file",
		"SELECT * apply file":                    "file",
		"SELECT * APPLY (file, 'p_')":            "file",
		"SELECT * APPLY (file `->`)":             "file",
		"SELECT repeat('x', 5)":                  "repeat",
		"SELECT * APPLY `file`":                  "file",
		"SELECT * APPLY upper APPLY file":        "file",
		"SELECT * APPLY x -> file(x)":            "file",
		"SELECT * FROM VALUES('a String', 'x')":  "VALUES",
		"SELECT * FROM db.upper(a = 1)":          "upper",
		"SELECT countState(a)":                   "countState",
		"SELECT sumMergeIf(a)":                   "sumMergeIf",
		"SELECT upperIf(a)":                      "upperIf",
		"SELECT If(a), Array(b), Distinct(a, b)": "Distinct",
		"SELECT where(a)":                        "where",
		"SELECT `WHERE`(a)":                      "WHERE",
	} {
		assert.Equal(t, name, refusedName(sql), sql)
	}

	// Not something that formatQuery writes, or that this can read
	for _, sql := range []string{
		"SELECT 1 -- x", "SELECT 1 --", "SELECT 1 /* x */", "SELECT 1 # x", "SELECT 1; SELECT 2",
		"SELECT 'x", "SELECT `x", `SELECT "x`, `SELECT 'x\'`, `SELECT 'x\`,
		"SELECT $$x$$", "SELECT $a$x$a$", "SELECT {x:String}", "SELECT @@version", "SELECT a::String", "SELECT a ? b : c",
		"SELECT 1file('x')", "SELECT 1.file('x')", "SELECT 1e5file('x')", "SELECT 0x1F", "SELECT 1`file`('x')",
		`SELECT x'5c', file('x'), '`, `SELECT 'a''b'`, "SELECT `a``b`", "SELECT upper'x'", "SELECT `a`b(1)", "SELECT a$b(1)",
		"SELECT é(1)", "SELECT\u00a0file(1)", "SELECT ‘x’", "SELECT −1", "SELECT\t1", "SELECT 1\x00", "SELECT a\xff(1)",
	} {
		assert.ErrorIs(t, checkFormattedQuery(sql), errUnreadable, "%q", sql)
	}

	for _, sql := range []string{"", "(", "`(` SELECT 1", "DESCRIBE TABLE t", "'SELECT'", "`SELECT` 1", "INSERT INTO t SELECT 1", "EXPLAIN SELECT 1"} {
		assert.ErrorIs(t, checkFormattedQuery(sql), ErrQueryNotSelect, "%q", sql)
	}

	for _, sql := range []string{
		"SELECT CAST(a, 'String'), CAST(f(a, [b, 1]), 'Array(UInt8)')",
		"SELECT accurateCastOrDefault(a, 'UInt8', b)",
		"SELECT JSONExtract(a, 'b', 'c', 'UInt8'), JSONExtract(a, 'UInt8')",
		"SELECT 'AggregateFunction(sum, UInt8)', JSONExtract(a, 'AggregateFunction', 'String'), CAST('AggregateFunction', 'String')",
	} {
		assert.NoError(t, checkFormattedQuery(strings.Replace(sql, "f(", "upper(", 1)), sql)
	}
	for _, sql := range []string{
		"SELECT CAST(a, 'AggregateFunction(groupArray, UInt8)')",
		"SELECT cast(a, 'Array(SimpleAggregateFunction(sum, UInt8))')",
		"SELECT accurateCast(a, 'aggregatefunction(sum, UInt8)')",
		"SELECT accurateCastOrNull(a, concat('Aggregate', 'Function(sum, UInt8)'))",
		"SELECT accurateCastOrDefault(a, 'AggregateFunction(sum, UInt8)', 'UInt8')",
		"SELECT JSONExtract(a, 'b', 'AggregateFunction(sum, UInt8)')",
		"SELECT JSONExtractKeysAndValues(a, 'AggregateFunction(sum, UInt8)')",
		"SELECT CAST(a, t)", "SELECT CAST(a, 'UInt8' AS t)", "SELECT CAST(a, (SELECT 'UInt8'))", "SELECT CAST(a)", "SELECT CAST()",
		"SELECT * APPLY accurateCast('AggregateFunction(sum, UInt8)')",
		"SELECT upper(CAST(CAST(a, 'String'), t))",
		"SELECT tuple(CAST(`(`, 'AggregateFunction(groupArray, UInt8)'), 'String')",
		"SELECT CAST(`)`, 'AggregateFunction(sum, UInt8)')", "SELECT CAST(a[`]`], 'AggregateFunction(sum, UInt8)')",
		"SELECT CAST(a, `,`, 'String')", "SELECT CAST(a, '`Aggregate\\\\x46unction`(sum, UInt8)')",
	} {
		assert.ErrorIs(t, checkFormattedQuery(sql), ErrQueryType, sql)
	}

	assert.ErrorIs(t, checkFormattedQuery("SELECT 1 SETTINGS a = 1"), ErrQuerySettings)
	assert.ErrorIs(t, checkFormattedQuery("SELECT * FROM (SELECT 1 SETTINGS a = 1)"), ErrQuerySettings)
	assert.NoError(t, checkFormattedQuery("SELECT settings, 'SETTINGS', `SETTINGS` FROM t"))

	assert.ErrorIs(t, checkFormattedQuery("SELECT count() GROUP BY a WITH TOTALS"), ErrQueryTotals)
	assert.ErrorIs(t, checkFormattedQuery("SELECT 1 FROM (SELECT count() GROUP BY a WITH TOTALS HAVING 1)"), ErrQueryTotals)
	assert.NoError(t, checkFormattedQuery("WITH TOTALS AS (SELECT 1) SELECT totals, `TOTALS` FROM TOTALS"))
}

func TestDuplicateKey(t *testing.T) {
	for row, want := range map[string]bool{
		`{}`: false, `{"a":1}`: false, `{"a":1,"a":1}`: true, `{"a":"x","b":[1,{"a":2}],"a":null}`: true,
		`{"a":{"a":{"a":1}},"b":"\",\"a\":1"}`: false, `{"a\"":1,"a":2,"a\\":3}`: false, `{"a\"":1,"b":[],"a\"":2}`: true,
		`{"a":"\\","b":"{","c":"}","b":1}`: true, `{"a":["a","a",{"b":1,"b":2}]}`: false, `{"":1,"":2}`: true,
	} {
		assert.Equal(t, want, hasDuplicateKey([]byte(row)), row)
	}
}
