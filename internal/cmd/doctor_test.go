package cmd

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
)

func TestDoctor_AsksTheConfiguredAddress(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	t.Cleanup(viper.Reset)
	viper.Set("server.http.addr", strings.TrimPrefix(srv.URL, "http://"))
	assert.True(t, checkArgusAPI(zap.NewNop()))
	viper.Set("server.http.addr", "127.0.0.1:1")
	assert.False(t, checkArgusAPI(zap.NewNop()))
}
