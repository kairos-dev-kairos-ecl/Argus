package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The health check of the Docker image is this command, without arguments.
func TestServerStatus(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			status = http.StatusNotFound
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	_, port, _ := strings.Cut(addr, ":")
	run := func() error { return serverStatusCmd.RunE(serverStatusCmd, nil) }

	for _, listen := range []string{addr, "0.0.0.0:" + port, ":" + port} {
		t.Setenv("ARGUS_SERVER_HTTP_ADDR", listen)
		assert.NoError(t, run(), listen)
	}
	status = http.StatusInternalServerError
	assert.ErrorContains(t, run(), "500")
	status = http.StatusOK

	t.Setenv("ARGUS_SERVER_HTTP_ADDR", "127.0.0.1:1")
	assert.Error(t, run(), "nobody listens")

	require.NoError(t, serverStatusCmd.Flags().Set("http-port", port))
	t.Cleanup(func() {
		_ = serverStatusCmd.Flags().Set("http-port", "")
		serverStatusCmd.Flags().Lookup("http-port").Changed = false
	})
	assert.NoError(t, run(), "the flag wins")
}

// The server has no address to stop it. The command must not claim that it did.
func TestServerStop(t *testing.T) {
	status := http.StatusNotFound
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/shutdown" {
			w.WriteHeader(status)
		}
	}))
	defer srv.Close()
	t.Setenv("ARGUS_SERVER_HTTP_ADDR", strings.TrimPrefix(srv.URL, "http://"))
	assert.ErrorContains(t, serverStopCmd.RunE(serverStopCmd, nil), "still running")
	assert.Equal(t, []string{"GET /health", "POST /shutdown"}, asked)
	status = http.StatusOK
	assert.NoError(t, serverStopCmd.RunE(serverStopCmd, nil))

	t.Setenv("ARGUS_SERVER_HTTP_ADDR", "127.0.0.1:1")
	assert.ErrorContains(t, serverStopCmd.RunE(serverStopCmd, nil), "127.0.0.1:1")
}

func TestDoctor_AsksTheConfiguredAddress(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	t.Setenv("ARGUS_SERVER_HTTP_ADDR", strings.TrimPrefix(srv.URL, "http://"))
	assert.True(t, checkArgusAPI())
	t.Setenv("ARGUS_SERVER_HTTP_ADDR", "127.0.0.1:1")
	assert.False(t, checkArgusAPI())
}
