package auth

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgMFAStore implements MFAStore on Postgres.
type PgMFAStore struct {
	db *limitedPool
}

// NewPgMFAStore creates a new PgMFAStore.
func NewPgMFAStore(db *pgxpool.Pool) *PgMFAStore {
	return &PgMFAStore{db: limited(db)}
}

// InTx implements MFAStore.
func (s *PgMFAStore) InTx(ctx context.Context, userID uuid.UUID, fn func(context.Context, MFAState, MFATx) error) error {
	return s.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var st MFAState
		// NO KEY: inserting a session for the user need not wait
		err := tx.QueryRow(ctx, `
			SELECT email, status = 'active', mfa_enabled, COALESCE(mfa_secret_encrypted, ''), mfa_locked_until
			FROM users WHERE id = $1 FOR NO KEY UPDATE`, userID,
		).Scan(&st.Email, &st.Active, &st.Enabled, &st.SecretEncrypted, &st.LockedUntil)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUserNotFound
		}
		if err != nil {
			return err
		}
		return fn(ctx, st, &pgMFATx{tx: tx, userID: userID})
	})
}

type pgMFATx struct {
	tx     pgx.Tx
	userID uuid.UUID
}

func (t *pgMFATx) exec(ctx context.Context, sql string, args ...any) error {
	_, err := t.tx.Exec(ctx, sql, append([]any{t.userID}, args...)...)
	return err
}

// execOne reports whether exactly one row was affected.
func (t *pgMFATx) execOne(ctx context.Context, sql string, args ...any) (bool, error) {
	tag, err := t.tx.Exec(ctx, sql, append([]any{t.userID}, args...)...)
	return err == nil && tag.RowsAffected() == 1, err
}

func (t *pgMFATx) SavePending(ctx context.Context, secretEncrypted string, expiresAt time.Time) error {
	return t.exec(ctx, `
		INSERT INTO mfa_enrollments (user_id, secret_encrypted, expires_at) VALUES ($1, $2, $3)
		ON CONFLICT (user_id) DO UPDATE
		SET secret_encrypted = EXCLUDED.secret_encrypted, expires_at = EXCLUDED.expires_at`,
		secretEncrypted, expiresAt)
}

func (t *pgMFATx) Pending(ctx context.Context, now time.Time) (string, error) {
	var secret string
	err := t.tx.QueryRow(ctx, `
		SELECT secret_encrypted FROM mfa_enrollments WHERE user_id = $1 AND expires_at > $2`,
		t.userID, now).Scan(&secret)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return secret, err
}

func (t *pgMFATx) Enable(ctx context.Context, secretEncrypted string, step int64, backupHashes []string) (bool, error) {
	ok, err := t.execOne(ctx, `
		UPDATE users SET mfa_enabled = true, mfa_secret_encrypted = $2, mfa_last_step = $3, updated_at = now()
		WHERE id = $1 AND mfa_enabled = false`, secretEncrypted, step)
	if err != nil || !ok {
		return false, err
	}
	if err := t.exec(ctx, `DELETE FROM mfa_enrollments WHERE user_id = $1`); err != nil {
		return false, err
	}
	if err := t.exec(ctx, `DELETE FROM user_backup_codes WHERE user_id = $1`); err != nil {
		return false, err
	}
	return true, t.exec(ctx, `
		INSERT INTO user_backup_codes (user_id, code_hash) SELECT $1, unnest($2::text[])`, backupHashes)
}

func (t *pgMFATx) AcceptStep(ctx context.Context, step int64) (bool, error) {
	return t.execOne(ctx, `
		UPDATE users SET mfa_last_step=$2 WHERE id=$1 AND (mfa_last_step IS NULL OR mfa_last_step < $2)`, step)
}

func (t *pgMFATx) UseBackupCode(ctx context.Context, hash string) (bool, error) {
	return t.execOne(ctx, `
		UPDATE user_backup_codes SET used_at = now()
		WHERE user_id = $1 AND code_hash = $2 AND used_at IS NULL`, hash)
}

func (t *pgMFATx) RecordFailure(ctx context.Context, maxFailures int, lockUntil time.Time) error {
	return t.exec(ctx, `
		UPDATE users SET mfa_failed_count = mfa_failed_count + 1,
			mfa_locked_until = CASE WHEN mfa_failed_count + 1 >= $2 THEN $3 ELSE mfa_locked_until END
		WHERE id = $1`, maxFailures, lockUntil)
}

func (t *pgMFATx) ClearFailures(ctx context.Context) error {
	return t.exec(ctx, `UPDATE users SET mfa_failed_count = 0, mfa_locked_until = NULL WHERE id = $1`)
}

func (t *pgMFATx) Clear(ctx context.Context) error {
	if err := t.exec(ctx, `
		UPDATE users SET mfa_enabled = false, mfa_secret_encrypted = NULL, mfa_last_step = NULL,
			mfa_failed_count = 0, mfa_locked_until = NULL, updated_at = now()
		WHERE id = $1`); err != nil {
		return err
	}
	if err := t.exec(ctx, `DELETE FROM mfa_enrollments WHERE user_id = $1`); err != nil {
		return err
	}
	return t.exec(ctx, `DELETE FROM user_backup_codes WHERE user_id = $1`)
}

func (t *pgMFATx) RevokeSessions(ctx context.Context, keep string) error {
	return t.exec(ctx, revokeSessions, keep)
}
