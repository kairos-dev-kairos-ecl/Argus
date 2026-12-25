package auth

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgAPIKeyStore implements ApiKeyStore against the api_keys table.
type PgAPIKeyStore struct {
	db *LimitedPool
}

// NewPgAPIKeyStore creates a new PgAPIKeyStore.
func NewPgAPIKeyStore(db *pgxpool.Pool) *PgAPIKeyStore {
	return &PgAPIKeyStore{db: Limited(db)}
}

const apiKeyColumns = `id, user_id, app_id, name, key_prefix, key_hash, scopes, last_used_at, expires_at, revoked_at, created_at`

// Create implements ApiKeyStore.
func (s *PgAPIKeyStore) Create(ctx context.Context, k *APIKey) error {
	return s.db.InTxAs(ctx, k.UserID, PermAPIKeysCreate, func(ctx context.Context, tx pgx.Tx) error {
		return InsertAPIKey(ctx, tx, k)
	})
}

// InsertAPIKey saves a key in a transaction that has checked who creates it. It
// returns ErrAppNotFound if there is no such app.
func InsertAPIKey(ctx context.Context, tx pgx.Tx, k *APIKey) error {
	_, err := tx.Exec(ctx, `
        INSERT INTO api_keys (id, user_id, app_id, name, key_prefix, key_hash, scopes, expires_at, created_at)
        VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
    `,
		k.ID, k.UserID, k.AppID, k.Name, k.KeyPrefix, k.KeyHash, k.Scopes, k.ExpiresAt, k.CreatedAt,
	)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "api_keys_app_id_fkey" {
		return ErrAppNotFound
	}
	return err
}

// GetByHash implements ApiKeyStore.
func (s *PgAPIKeyStore) GetByHash(ctx context.Context, hash string) (*APIKey, error) {
	if s.db == nil {
		return nil, ErrAuthUnavailable
	}
	row := s.db.QueryRow(ctx, `
        SELECT `+apiKeyColumns+`
        FROM api_keys WHERE key_hash = $1
            AND EXISTS (SELECT 1 FROM users WHERE users.id = api_keys.user_id AND users.status = 'active')
    `, hash)
	return scanAPIKey(row)
}

func (s *PgAPIKeyStore) ListByUser(ctx context.Context, userID uuid.UUID) ([]*APIKey, error) {
	if s.db == nil {
		return nil, ErrAuthUnavailable
	}
	rows, err := s.db.Query(ctx, `
        SELECT `+apiKeyColumns+`
        FROM api_keys WHERE user_id = $1 ORDER BY created_at DESC
    `, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var keys []*APIKey
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// Revoke implements ApiKeyStore.
func (s *PgAPIKeyStore) Revoke(ctx context.Context, actorID, id uuid.UUID) error {
	return s.db.inTxAsActive(ctx, actorID, func(ctx context.Context, tx pgx.Tx, role string) error {
		var own bool
		err := tx.QueryRow(ctx, `SELECT user_id IS NOT DISTINCT FROM $2 FROM api_keys WHERE id = $1`, id, actorID).Scan(&own)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAPIKeyNotFound
		}
		if err != nil {
			return err
		}
		if !own && role != RoleAdmin {
			return ErrNotPermitted
		}
		_, err = tx.Exec(ctx, `UPDATE api_keys SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, id)
		return err
	})
}

func (s *PgAPIKeyStore) TouchLastUsed(ctx context.Context, id uuid.UUID, t time.Time) error {
	if s.db == nil {
		return nil // non-fatal
	}
	_, err := s.db.Exec(ctx, `
        UPDATE api_keys SET last_used_at = $2 WHERE id = $1
    `, id, t)
	return err
}

// scanAPIKey scans a single API key row.
func scanAPIKey(row interface{ Scan(dest ...any) error }) (*APIKey, error) {
	k := &APIKey{}
	err := row.Scan(
		&k.ID, &k.UserID, &k.AppID, &k.Name, &k.KeyPrefix, &k.KeyHash,
		&k.Scopes, &k.LastUsedAt, &k.ExpiresAt, &k.RevokedAt, &k.CreatedAt,
	)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil // not found → nil, nil
		}
		return nil, err
	}
	return k, nil
}
