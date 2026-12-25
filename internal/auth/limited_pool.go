package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// storeTimeout limits each operation of a store, with the wait for a connection.
// A server that hangs would otherwise hold every connection for good, and go on
// doing so after it is well again.
const storeTimeout = 5 * time.Second

// limitedPool is how the stores of this package use Postgres, so that none of
// them can forget the limit. What the caller does between two operations, such
// as checking a password, does not count.
//
// If a statement fails because of its values, the error matches ErrInvalidValue,
// and otherwise ErrAuthUnavailable.
type limitedPool struct {
	pool *pgxpool.Pool
}

// ErrInvalidValue means that the database refused what it was given. The details
// in the error are not for clients.
var ErrInvalidValue = errors.New("invalid value")

// limited returns nil for no pool.
func limited(pool *pgxpool.Pool) *limitedPool {
	if pool == nil {
		return nil
	}
	return &limitedPool{pool: pool}
}

func (p *limitedPool) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	tag, err := p.pool.Exec(ctx, sql, args...)
	return tag, storeError(err)
}

// QueryRow returns a row whose Scan must be called, as with pgx.
func (p *limitedPool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	return limitedRow{p.pool.QueryRow(ctx, sql, args...), cancel}
}

// Query returns rows that must be closed, also after the last one. The limit is
// for reading them all.
func (p *limitedPool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	rows, err := p.pool.Query(ctx, sql, args...)
	if err != nil {
		cancel()
		return nil, storeError(err)
	}
	return limitedRows{rows, cancel}, nil
}

// InTx runs fn in a transaction and commits if it returns nil. The limit is for
// all of it, so fn must use the context it is given. What fn returns stays as it
// is; errors of the statements in it are marked already.
//
// The isolation level does not depend on how the server is set up. Whoever waits
// for a lock has to see afterwards what the holder did, and only at this level
// does each statement see all that was committed before it.
func (p *limitedPool) InTx(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if p == nil {
		return ErrAuthUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	var failed error
	err := pgx.BeginTxFunc(ctx, p.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		failed = fn(ctx, markingTx{tx})
		return failed
	})
	if failed != nil {
		return failed
	}
	return storeError(err)
}

// markingTx marks the errors of its statements as limitedPool does. The limit is
// that of the transaction.
type markingTx struct {
	pgx.Tx
}

func (t markingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := t.Tx.Exec(ctx, sql, args...)
	return tag, storeError(err)
}

func (t markingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return limitedRow{t.Tx.QueryRow(ctx, sql, args...), func() {}}
}

func (t markingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := t.Tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, storeError(err)
	}
	return limitedRows{rows, func() {}}, nil
}

type limitedRow struct {
	row    pgx.Row
	cancel context.CancelFunc
}

func (r limitedRow) Scan(dest ...any) error {
	defer r.cancel()
	return storeError(r.row.Scan(dest...))
}

type limitedRows struct {
	pgx.Rows
	cancel context.CancelFunc
}

func (r limitedRows) Close() {
	r.Rows.Close()
	r.cancel()
}

func (r limitedRows) Err() error { return storeError(r.Rows.Err()) }

func storeError(err error) error {
	if err == nil || errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	// Class 22 is about a value, class 23 about a constraint
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23")) {
		return fmt.Errorf("%w: %w", ErrInvalidValue, err)
	}
	return fmt.Errorf("%w: %w", ErrAuthUnavailable, err)
}
