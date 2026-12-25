//go:build integration

package main

import (
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/internal/testdb"
)

// The ports for tests are in blocks from firstPort to lastPort. That is below those
// that systems give to outgoing connections and to listeners on port 0 (from 32768 on
// Linux, 49152 on Windows), so none of these can take a port before its server does.
const (
	firstPort = 20000
	lastPort  = 31999
	portBlock = 100
)

var ports struct {
	mu        sync.Mutex
	guards    []net.Listener // on the first port of each block that is ours
	next, end int
}

// freePort returns a local address for a program that the test starts. It never
// returns the same one twice. Other test processes do not get it either, since this
// one listens on the first port of the block until it ends.
func freePort(t *testing.T) string {
	t.Helper()
	ports.mu.Lock()
	defer ports.mu.Unlock()
	for {
		for ports.next < ports.end {
			addr := fmt.Sprintf("127.0.0.1:%d", ports.next)
			ports.next++
			if ln, err := net.Listen("tcp", addr); err == nil { // no other program has it
				require.NoError(t, ln.Close())
				return addr
			}
		}
		const blocks = (lastPort - firstPort + 1) / portBlock
		start, found := rand.N(blocks), false
		for i := 0; i < blocks && !found; i++ {
			first := firstPort + (start+i)%blocks*portBlock
			if guard, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", first)); err == nil {
				ports.guards = append(ports.guards, guard)
				ports.next, ports.end, found = first+1, first+portBlock, true
			}
		}
		require.True(t, found, "no free block of ports")
	}
}

func TestFreePort(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 2 * portBlock / 20 { // more than one block
				addr := freePort(t)
				mu.Lock()
				assert.False(t, seen[addr], "%s twice", addr)
				seen[addr] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	for _, guard := range ports.guards {
		_, err := net.Listen("tcp", guard.Addr().String())
		assert.Error(t, err, "another process could take the block")
	}
}

// Another program can still take a port after freePort looked.
func TestStartServer_PortTaken(t *testing.T) {
	program := buildProgram(t)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "another server")
	}))
	t.Cleanup(other.Close)
	taken := other.Listener.Addr().String()

	for name, take := range map[string]func(*server){
		"HTTP":    func(s *server) { s.addr = taken },
		"metrics": func(s *server) { s.metrics = taken },
		"HTTP, from a flag": func(s *server) {
			s.addr = taken
			s.args = append(s.args, "--http-addr", taken)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newServer(t, program, map[string]string{"ARGUS_DATABASE_POSTGRES_DSN": testdb.Postgres(t)})
			take(s)
			s.start(t)
			s.waitUntilListening(t)
			assert.NotEqual(t, taken, s.addr)
			assert.NotEqual(t, taken, s.metrics)
			_, _, body := s.send(t, "GET", "/health", "")
			assert.JSONEq(t, `{"status":"degraded"}`, body)
		})
	}
}
