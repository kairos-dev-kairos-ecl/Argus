package main

import (
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// api and ingest have flags of the same names, with other defaults. Each has to
// see its own.
func TestFlags_OfTheCommandThatRuns(t *testing.T) {
	t.Setenv("ARGUS_DATABASE_POSTGRES_DSN", "")

	bindFlags(apiCmd, apiFlags)
	assert.Empty(t, viper.GetString("database.postgres.dsn"), "the default of ingest")
	require.NoError(t, apiCmd.Flags().Set("postgres-dsn", "postgres://api"))
	defer func() {
		flag := apiCmd.Flags().Lookup("postgres-dsn")
		_ = flag.Value.Set("")
		flag.Changed = false
	}()
	assert.Equal(t, "postgres://api", viper.GetString("database.postgres.dsn"))

	bindFlags(ingestCmd, ingestFlags)
	assert.Equal(t, "postgres://postgres:password@localhost:5432/argus", viper.GetString("database.postgres.dsn"))
}
