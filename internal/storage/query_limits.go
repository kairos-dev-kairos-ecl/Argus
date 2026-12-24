package storage

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// maxQueryBytes limits one response. The rows arrive as JSON text, so this is
// also about the size of the answer to the user.
const maxQueryBytes = 32 << 20

var errQueryWireBytes = errors.New("response is over the byte limit")

// limitedConn fails once one response is over maxQueryBytes. The driver
// runs one query at a time on a connection, so a write starts a new response.
type limitedConn struct {
	net.Conn
	received atomic.Int64
}

func (c *limitedConn) Write(b []byte) (int, error) {
	c.received.Store(0)
	return c.Conn.Write(b)
}

func (c *limitedConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.received.Add(int64(n)) > maxQueryBytes {
		return 0, errQueryWireBytes
	}
	return n, err
}

// SyscallConn lets the driver notice that ClickHouse closed an idle connection.
func (c *limitedConn) SyscallConn() (syscall.RawConn, error) {
	conn := c.Conn
	if t, ok := conn.(*tls.Conn); ok {
		conn = t.NetConn()
	}
	s, ok := conn.(syscall.Conn)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	return s.SyscallConn()
}

// limitResponses makes every connection opened with opts a limitedConn.
func limitResponses(opts *clickhouse.Options) {
	opts.Compression = nil // the limit is on what arrives, so it must arrive as it is
	tlsConfig, dialer := opts.TLS, &net.Dialer{Timeout: opts.DialTimeout}
	if dialer.Timeout == 0 {
		dialer.Timeout = 30 * time.Second // the driver's default
	}
	opts.DialContext = func(ctx context.Context, addr string) (net.Conn, error) {
		var conn net.Conn
		var err error
		if tlsConfig != nil {
			// With a DialContext the driver leaves TLS to it
			conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsConfig}).DialContext(ctx, "tcp", addr)
		} else {
			conn, err = dialer.DialContext(ctx, "tcp", addr)
		}
		if err != nil {
			return nil, err
		}
		return &limitedConn{Conn: conn}, nil
	}
}
