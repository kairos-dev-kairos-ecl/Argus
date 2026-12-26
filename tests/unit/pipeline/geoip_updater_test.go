package pipeline_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/argusxdr/argus/internal/pipeline"
	"github.com/argusxdr/argus/internal/pipeline/mmdbtest"
)

// newEnricher returns a GeoIPEnricher on a database of the given age, the path of that
// database, and what the enricher logs.
func newEnricher(t *testing.T, age time.Duration) (*pipeline.GeoIPEnricher, string, *observer.ObservedLogs) {
	t.Helper()
	path := mmdbtest.Write(t, "Old Town")
	modified := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(path, modified, modified))

	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	core, logs := observer.New(zapcore.DebugLevel)
	enricher, err := pipeline.NewGeoIPEnricher(path, client, zap.New(core))
	require.NoError(t, err)
	t.Cleanup(func() { _ = enricher.Close() })
	return enricher, path, logs
}

func TestCheckDatabaseAge(t *testing.T) {
	const day = 24 * time.Hour
	for name, c := range map[string]struct {
		age   time.Duration
		level zapcore.Level
	}{
		"fresh":      {0, zapcore.DebugLevel},
		"stale":      {26 * day, zapcore.WarnLevel},
		"very stale": {31 * day, zapcore.ErrorLevel},
	} {
		t.Run(name, func(t *testing.T) {
			enricher, path, logs := newEnricher(t, c.age)
			logs.TakeAll()
			require.NoError(t, enricher.CheckDatabaseAge(path))
			require.Equal(t, 1, logs.Len())
			assert.Equal(t, c.level, logs.All()[0].Level)
		})
	}
}

func TestCheckDatabaseAge_InaccessibleFile(t *testing.T) {
	enricher, _, _ := newEnricher(t, 0)
	assert.Error(t, enricher.CheckDatabaseAge(filepath.Join(t.TempDir(), "nonexistent.mmdb")))
}

func TestUpdateDatabase(t *testing.T) {
	ctx := context.Background()
	enricher, _, _ := newEnricher(t, 0)
	city := func(ip string) string { // another address each time: the last one is cached
		t.Helper()
		place, err := enricher.LookupIP(ctx, ip)
		require.NoError(t, err)
		require.NotNil(t, place)
		return place.GetCity()
	}
	require.Equal(t, "Old Town", city("8.8.8.1"))

	broken := filepath.Join(t.TempDir(), "broken.mmdb")
	require.NoError(t, os.WriteFile(broken, []byte("not a database"), 0o600))
	assert.Error(t, enricher.UpdateDatabase(ctx, broken))
	assert.Error(t, enricher.UpdateDatabase(ctx, filepath.Join(t.TempDir(), "nonexistent.mmdb")))
	assert.Equal(t, "Old Town", city("8.8.8.2"), "a failed update must keep the old database")

	require.NoError(t, enricher.UpdateDatabase(ctx, mmdbtest.Write(t, "New Town")))
	assert.Equal(t, "New Town", city("8.8.8.3"))
}

func TestGeoIPUpdater_StartAndStop(t *testing.T) {
	enricher, _, _ := newEnricher(t, 0)
	updater := pipeline.NewGeoIPUpdater(enricher, zap.NewNop())
	require.NoError(t, updater.Start(context.Background()))
	require.NoError(t, updater.Start(context.Background()), "a second start does nothing")
	assert.NoError(t, updater.Stop())
}

func TestGeoIPUpdater_StopAfterCancel(t *testing.T) {
	enricher, _, _ := newEnricher(t, 0)
	updater := pipeline.NewGeoIPUpdater(enricher, zap.NewNop())
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, updater.Start(ctx))
	cancel()
	assert.NoError(t, updater.Stop())
}

func TestGeoIPUpdater_RegisterMetrics(t *testing.T) {
	enricher, _, _ := newEnricher(t, 0)
	updater := pipeline.NewGeoIPUpdater(enricher, zap.NewNop())
	for range 2 {
		assert.NoError(t, updater.RegisterMetrics(prometheus.NewRegistry()))
	}
}
