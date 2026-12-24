package storage

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ClickHouse may come up after Argus.
func TestNewQueryClient_ConnectsLater(t *testing.T) {
	client, err := NewQueryClient("clickhouse://argus_query:x@127.0.0.1:1/default")
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	_, err = client.Query(context.Background(), "SELECT 1")
	assert.ErrorIs(t, err, ErrQueryUnavailable)
	assert.False(t, errors.As(err, new(*AbandonedError)), "nothing was sent")
}

// With a DialContext the driver no longer does TLS itself, so a DSN with
// secure=true would silently send the password in the clear.
func TestLimitResponses_KeepsTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	addr := srv.Listener.Addr().String()

	opts := &clickhouse.Options{TLS: srv.Client().Transport.(*http.Transport).TLSClientConfig}
	limitResponses(opts)
	conn, err := opts.DialContext(context.Background(), addr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	assert.IsType(t, &tls.Conn{}, conn.(*limitedConn).Conn)
	_, err = conn.(*limitedConn).SyscallConn()
	assert.NoError(t, err)

	opts = &clickhouse.Options{TLS: &tls.Config{}}
	limitResponses(opts)
	_, err = opts.DialContext(context.Background(), addr)
	assert.Error(t, err, "the certificate is checked")
}
