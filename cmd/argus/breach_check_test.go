package main

import (
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/argusxdr/argus/internal/auth"
)

func TestNewBreachChecker_LogsAnotherHost(t *testing.T) {
	before := viper.Get("auth.breach_check.url")
	t.Cleanup(func() { viper.Set("auth.breach_check.url", before) })
	for url, host := range map[string]string{
		auth.DefaultBreachCheckURL:                            "",
		"https://someone:secret@breaches.example:8443/range/": "breaches.example:8443",
	} {
		viper.Set("auth.breach_check.url", url)
		core, logs := observer.New(zap.DebugLevel)
		_, err := newBreachChecker(zap.New(core))
		require.NoError(t, err)
		if host == "" {
			assert.Zero(t, logs.Len())
			continue
		}
		require.Equal(t, 1, logs.Len())
		assert.Equal(t, map[string]any{"host": host}, logs.All()[0].ContextMap())
	}
}
