package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// storeTimeout limits each operation of a LimitedPool, with the wait for a
// connection. A server that hangs would otherwise hold every connection for good, and
// go on doing so after it is well again.
const storeTimeout = 5 * time.Second

// LimitedPool is how the server uses Postgres, so that nothing can forget the
// limit. What the caller does between two operations, such as checking a password,
// does not count.
//
// If a statement fails because of its values, the error matches ErrInvalidValue,
// and otherwise ErrAuthUnavailable.
type LimitedPool struct {
	pool *pgxpool.Pool
}

// ErrInvalidValue means that the database refused what it was given. The details
// in the error are not for clients.
var ErrInvalidValue = errors.New("invalid value")

// Limited returns nil for no pool.
func Limited(pool *pgxpool.Pool) *LimitedPool {
	if pool == nil {
		return nil
	}
	return &LimitedPool{pool: pool}
}

func (p *LimitedPool) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	tag, err := p.pool.Exec(ctx, sql, args...)
	return tag, storeError(err)
}

// QueryRow returns a row whose Scan must be called, as with pgx.
func (p *LimitedPool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	return limitedRow{p.pool.QueryRow(ctx, sql, args...), cancel}
}

// Query returns rows that must be closed, also after the last one. The limit is
// for reading them all.
func (p *LimitedPool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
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
func (p *LimitedPool) InTx(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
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

// ErrNotPermitted means that the acting user may not do this now, whatever their
// access token says.
var ErrNotPermitted = errors.New("the acting user does not have the permission")

// InTxAs is InTx for something that needs a permission. It returns ErrNotPermitted,
// without calling fn, if actorID is not active or their role lacks it. The access
// token does not settle this, because it can be out of date. SetAccess waits until
// the transaction ends, so nobody loses the permission halfway.
func (p *LimitedPool) InTxAs(ctx context.Context, actorID uuid.UUID, permission string,
	fn func(ctx context.Context, tx pgx.Tx) error) error {
	return p.inTxAsActive(ctx, actorID, func(ctx context.Context, tx pgx.Tx, role string) error {
		if !NewPermissionChecker().HasPermission(role, permission) {
			return ErrNotPermitted
		}
		return fn(ctx, tx)
	})
}

// inTxAsActive is InTxAs for something that needs an active user, whatever their
// role, which fn is given.
func (p *LimitedPool) inTxAsActive(ctx context.Context, actorID uuid.UUID,
	fn func(ctx context.Context, tx pgx.Tx, role string) error) error {
	return p.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// The same lock as in lockAccess, but such transactions need not take turns
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, int64(accessLock)); err != nil {
			return err
		}
		var role string
		err := tx.QueryRow(ctx, `SELECT role FROM users WHERE id = $1 AND status = 'active'`, actorID).Scan(&role)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotPermitted
		}
		if err != nil {
			return err
		}
		return fn(ctx, tx, role)
	})
}

// markingTx marks the errors of its statements as LimitedPool does. The limit is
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
