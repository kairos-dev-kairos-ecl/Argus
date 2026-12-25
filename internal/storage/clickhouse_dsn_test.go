package storage

import (
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseClickHouseDSN(t *testing.T) {
	for _, tc := range []struct {
		dsn, addr string
		auth      clickhouse.Auth
		tls       bool
	}{
		// The bare form is what docker-compose.yml and existing configs use
		{dsn: "clickhouse:9000", addr: "clickhouse:9000"},
		{dsn: "localhost", addr: "localhost:9000"},
		{dsn: "[::1]", addr: "[::1]:9000"},
		{dsn: "[::1]:9001", addr: "[::1]:9001"},
		{dsn: "clickhouse://localhost/default", addr: "localhost:9000", auth: clickhouse.Auth{Database: "default"}},
		{
			dsn: "clickhouse://u:p%40ss@h:9440/db?secure=true", addr: "h:9440", tls: true,
			auth: clickhouse.Auth{Username: "u", Password: "p@ss", Database: "db"},
		},
		{dsn: "clickhouse://h?secure=true", addr: "h:9440", tls: true},
	} {
		opts, err := parseClickHouseDSN(tc.dsn)
		require.NoError(t, err, tc.dsn)
		assert.Equal(t, []string{tc.addr}, opts.Addr, tc.dsn)
		assert.Equal(t, tc.auth, opts.Auth, tc.dsn)
		assert.Equal(t, tc.tls, opts.TLS != nil, tc.dsn)
	}

	for dsn, want := range map[string]time.Duration{"h:9000": 5 * time.Second, "clickhouse://h?dial_timeout=20s": 20 * time.Second} {
		opts, err := parseClickHouseDSN(dsn)
		require.NoError(t, err)
		assert.Equal(t, want, opts.DialTimeout)
	}

	_, err := parseClickHouseDSN("clickhouse://u:hunter2@h:notaport/db")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "hunter2")
}
