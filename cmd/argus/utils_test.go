package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Security events often repeat one message, and each of them counts.
func TestNewLogger_KeepsEveryLine(t *testing.T) {
	for _, dev := range []bool{false, true} {
		file, err := os.Create(filepath.Join(t.TempDir(), "log"))
		require.NoError(t, err)
		stderr := os.Stderr
		os.Stderr = file // the logger takes it when it is built
		log, err := newLogger(dev)
		os.Stderr = stderr
		require.NoError(t, err)

		for i := range 300 {
			log.Info("refused", zap.Int("n", i))
		}
		require.NoError(t, file.Close())
		written, err := os.ReadFile(file.Name())
		require.NoError(t, err)
		assert.Equal(t, 300, bytes.Count(written, []byte("refused")), "dev %v", dev)
	}
}
