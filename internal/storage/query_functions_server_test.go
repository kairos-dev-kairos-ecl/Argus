//go:build integration

package storage

import (
	"context"
	"strings"
	"testing"

	"github.com/argusxdr/argus/internal/testdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryFunctions_MatchTheServer(t *testing.T) {
	ch, err := NewClickHouse(context.Background(), testdb.Env(t, "ARGUS_TEST_CLICKHOUSE_DSN"), nil)
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	type function struct {
		Name      string `ch:"name"`
		Aggregate uint8  `ch:"is_aggregate"`
		Alias     string `ch:"alias_to"`
	}
	var functions, tables []function
	require.NoError(t, ch.Conn().Select(context.Background(), &functions, `SELECT name, toUInt8(is_aggregate) AS is_aggregate, alias_to FROM system.functions`))
	require.NoError(t, ch.Conn().Select(context.Background(), &tables, `SELECT name FROM system.table_functions`))

	onServer := map[string]bool{"exists": true, "grouping": true, "untuple": true} // built into the analyzer
	for _, f := range functions {
		name := strings.ToLower(f.Name)
		onServer[name] = true
		listed := queryFunctions[name] || queryAggregates[name]
		assert.Equal(t, listed, functionAllowed(f.Name), "%s is allowed only as an aggregate with a suffix", f.Name)
		assert.Falsef(t, queryKeywords[name] && !listed, "%s is allowed as a keyword", f.Name)
		assert.Falsef(t, queryAggregates[name] && f.Aggregate == 0, "%s is no aggregate", f.Name)
		if listed && f.Alias != "" {
			assert.True(t, functionAllowed(f.Alias), "%s is another name of %s", f.Name, f.Alias)
		}
	}

	// The lists do not say which kind is meant, so no other table function may
	// share a name with something on them
	var allowed []string
	for _, f := range tables {
		name := strings.ToLower(f.Name)
		onServer[name] = true
		if functionAllowed(f.Name) || queryKeywords[name] {
			allowed = append(allowed, f.Name)
		}
	}
	assert.ElementsMatch(t, []string{"numbers", "zeros", "generateSeries", "generate_series"}, allowed)

	for _, list := range []map[string]bool{queryFunctions, queryAggregates} {
		for name := range list {
			assert.True(t, onServer[name], "the server has no %s", name)
		}
	}
}
