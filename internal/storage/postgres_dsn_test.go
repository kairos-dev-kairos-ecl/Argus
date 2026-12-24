package storage

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The message has to lead to what is wrong, without quoting the DSN.
func TestConnectPostgres_WrongDSN(t *testing.T) {
	for dsn, says := range map[string]string{
		"postgres://argus:hunter2@127.0.0.1:1/argus?sslmode=sometimes":                                "parameter",
		"postgres://argus:hunter2@127.0.0.1:1/argus?sslmode=verify-full&sslrootcert=/none/hunter.crt": "sslrootcert",
		"postgres://argus:hunter2@127.0.0.1:1/argus?connect_timeout=soon":                             "parameter",
		"postgres://argus:hunter/2@127.0.0.1:1/argus":                                                 "percent-encoded",
		"host=127.0.0.1 port=1 password=hunter2":                                                      "postgres:// URL",
	} {
		_, err := NewPostgres(context.Background(), dsn)
		require.Error(t, err)
		assert.Contains(t, err.Error(), says)
		assert.NotContains(t, err.Error(), "hunter")
		assert.NotContains(t, err.Error(), "127.0.0.1")
	}
}
