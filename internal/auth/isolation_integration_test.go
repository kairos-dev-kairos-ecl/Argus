//go:build integration

package auth_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argusxdr/argus/internal/auth"
)

// At repeatable read, a transaction that waits for the lock would go on with what
// it saw before the wait, and so remove the last admin.
func TestLastAdmin_WhateverTheDefaultIsolation(t *testing.T) {
	ctx := context.Background()
	for _, level := range []string{"repeatable read", "serializable"} {
		t.Run(level, func(t *testing.T) {
			cfg, err := pgxpool.ParseConfig(newDB(t).Config().ConnString())
			require.NoError(t, err)
			cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = level
			db, err := pgxpool.NewWithConfig(ctx, cfg)
			require.NoError(t, err)
			t.Cleanup(db.Close)
			first, second := insertUser(t, db), insertUser(t, db)
			_, err = db.Exec(ctx, `UPDATE users SET role = 'admin'`)
			require.NoError(t, err)

			// Hold the lock that access changes take, with the first change done
			holder, err := db.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = holder.Rollback(ctx) }()
			_, err = holder.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(0x6172677573))
			require.NoError(t, err)
			_, err = holder.Exec(ctx, `UPDATE users SET role = 'viewer' WHERE id = $1`, first)
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() {
				_, err := auth.NewPgUserStore(db).SetAccessByOperator(ctx, second, "viewer", "")
				done <- err
			}()
			require.Eventually(t, func() bool {
				var n int
				err := db.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event = 'advisory'`).Scan(&n)
				return err == nil && n == 1
			}, 4*time.Second, 10*time.Millisecond)
			require.NoError(t, holder.Commit(ctx))
			assert.ErrorIs(t, <-done, auth.ErrLastAdmin)

			var admins int
			require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM users WHERE role = 'admin'`).Scan(&admins))
			assert.Equal(t, 1, admins)
		})
	}
}
