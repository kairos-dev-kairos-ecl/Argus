package main

import (
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"
)

// bindFlags lets the flags of cmd set the settings that flags names. Commands call
// it when they run, not in init: a setting has one flag at a time, and more than
// one command has a flag for some.
func bindFlags(cmd *cobra.Command, flags map[string]string) {
	for setting, flag := range flags {
		if err := viper.BindPFlag(setting, cmd.Flags().Lookup(flag)); err != nil {
			panic(err) // there is no such flag
		}
	}
}

// newLogger creates a zap logger configured for dev or production mode.
func newLogger(isDev bool) (*zap.Logger, error) {
	if isDev {
		return zap.NewDevelopment()
	}
	cfg := zap.NewProductionConfig()
	// The default drops repeated messages, and with them refused logins
	cfg.Sampling = nil
	return cfg.Build()
}

// maskDSN masks sensitive parts of a DSN for safe logging.
// Replaces password in DSN patterns like "user:password@host" with "user:***@host".
func maskDSN(dsn string) string {
	// PostgreSQL: postgresql://user:password@host:port/db
	if strings.Contains(dsn, "://") {
		parts := strings.Split(dsn, "://")
		if len(parts) == 2 {
			scheme := parts[0]
			rest := parts[1]

			// Find @ to split auth from host
			if idx := strings.LastIndex(rest, "@"); idx > 0 {
				auth := rest[:idx]
				host := rest[idx:]

				// Mask password in auth (user:password format)
				if idx := strings.Index(auth, ":"); idx > 0 {
					user := auth[:idx]
					auth = user + ":***"
				}

				return scheme + "://" + auth + host
			}
		}
	}

	// ClickHouse: clickhouse://host:port (no auth typical, but be safe)
	if strings.Contains(dsn, ":") && !strings.Contains(dsn, "://") {
		// Simple host:port, no masking needed
		return dsn
	}

	// Fallback: return as-is
	return dsn
}
