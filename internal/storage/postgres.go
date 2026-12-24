package storage

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// Postgres wraps the pgx/v5 connection pool and migration runner.
// It manages PostgreSQL connections for configuration storage and provides
// transaction support for the control plane.
type Postgres struct {
	Pool *pgxpool.Pool
}

const (
	connectTimeout = 5 * time.Second // for one try, unless the DSN sets connect_timeout
	pingTimeout    = time.Second
	connectPause   = 2 * time.Second // between tries
)

//go:embed migrations/*.sql
var migrations embed.FS

// MigrateDB executes all pending migrations against a PostgreSQL connection pool.
// It is safe to call multiple times: applied versions are recorded and not run again.
// Pass log=nil to disable logging.
func MigrateDB(ctx context.Context, pool *pgxpool.Pool, dsn string, log *zap.Logger) error {
	if log == nil {
		log = zap.NewNop()
	}

	// Run migrations using the iofs source driver
	d, err := iofs.New(migrations, "migrations")
	if err != nil {
		return fmt.Errorf("failed to create migration source: %w", err)
	}

	m, err := migrate.NewWithSourceInstance("iofs", d, dsn)
	if err != nil {
		return fmt.Errorf("failed to create migrator: %w", err)
	}

	// Run up migrations. The migrator has its own connection, closed either way
	upErr := m.Up()
	srcErr, dbErr := m.Close()
	if upErr != nil && !errors.Is(upErr, migrate.ErrNoChange) {
		return fmt.Errorf("failed to run migrations: %w", upErr)
	}
	if srcErr != nil {
		return fmt.Errorf("migration source error: %w", srcErr)
	}
	if dbErr != nil {
		return fmt.Errorf("migration db error: %w", dbErr)
	}

	log.Info("database migrations completed successfully")

	return nil
}

// NewPostgres is ConnectPostgres with one try.
func NewPostgres(ctx context.Context, dsn string) (*Postgres, error) {
	return ConnectPostgres(ctx, dsn, 0, nil)
}

// ConnectPostgres creates a pgx connection pool and runs all pending
// up-migrations. While the database cannot be reached it tries again, for as long
// as retryFor. Pass log=nil to disable logging. The pool connects again by itself
// if the database goes away later.
//
// dsn format: "postgres://[user[:password]@][netloc][:port][/dbname][?param1=value1&...]"
// Example: "postgres://postgres:password@localhost:5432/argus"
func ConnectPostgres(ctx context.Context, dsn string, retryFor time.Duration, log *zap.Logger) (*Postgres, error) {
	if log == nil {
		log = zap.NewNop()
	}
	// pgx also takes "host=... user=...", but the migrator does not. The errors of
	// pgx and net/url can quote the password.
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil || (!strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://")) {
		return nil, errors.New("the postgres DSN must be a valid postgres:// URL, " +
			"with special characters in the password percent-encoded, and each parameter must be valid: " +
			"check sslmode, and that the file named by sslrootcert, sslcert or sslkey can be read")
	}
	if cfg.ConnConfig.ConnectTimeout == 0 {
		cfg.ConnConfig.ConnectTimeout = connectTimeout
	}
	// Idle connections are tried before use. If they hang, a request must have
	// time left to open a new one.
	if cfg.PingTimeout == 0 {
		cfg.PingTimeout = pingTimeout
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create postgres pool: %w", err)
	}

	deadline := time.Now().Add(retryFor)
	for {
		pingCtx, cancel := context.WithTimeout(ctx, connectTimeout)
		err = pool.Ping(pingCtx)
		cancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			pool.Close()
			return nil, fmt.Errorf("failed to ping postgres: %w", err)
		}
		log.Warn("postgres does not answer yet, trying again", zap.Error(err))
		select {
		case <-ctx.Done():
		case <-time.After(min(connectPause, time.Until(deadline))):
		}
	}

	if err := MigrateDB(ctx, pool, dsn, log); err != nil {
		pool.Close()
		return nil, err
	}
	return &Postgres{Pool: pool}, nil
}

// Close closes the PostgreSQL connection pool.
// All pending transactions will be rolled back.
func (p *Postgres) Close() {
	p.Pool.Close()
}

// ExecContext is a helper for executing queries without results (DDL, DML).
func (p *Postgres) ExecContext(ctx context.Context, sql string, args ...interface{}) error {
	return p.Pool.QueryRow(ctx, sql, args...).Scan()
}

// QueryRowContext is a helper for executing queries that return a single row.
func (p *Postgres) QueryRowContext(ctx context.Context, sql string, args ...interface{}) interface{} {
	return p.Pool.QueryRow(ctx, sql, args...)
}

// QueryContext is a helper for executing queries that may return multiple rows.
func (p *Postgres) QueryContext(ctx context.Context, sql string, args ...interface{}) (interface{}, error) {
	return p.Pool.Query(ctx, sql, args...)
}

// Tx returns a new transaction for batch operations.
func (p *Postgres) Tx(ctx context.Context) (interface{}, error) {
	return p.Pool.Begin(ctx)
}
