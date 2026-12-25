package auth

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgSetupStore implements SetupStore.
type PgSetupStore struct {
	db *LimitedPool
}

// NewPgSetupStore creates a new PgSetupStore.
func NewPgSetupStore(db *pgxpool.Pool) *PgSetupStore {
	return &PgSetupStore{db: Limited(db)}
}

const hasUsers = `SELECT EXISTS (SELECT 1 FROM users)`

// HasUsers implements SetupStore.
func (s *PgSetupStore) HasUsers(ctx context.Context) (exists bool, err error) {
	err = s.db.QueryRow(ctx, hasUsers).Scan(&exists)
	return exists, err
}

// Save implements SetupStore.
func (s *PgSetupStore) Save(ctx context.Context, admin *User, app *FirstApp, key *APIKey) error {
	return s.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Setups take turns, also with CreateUser, which the command line uses. The
		// next statement then sees the user that the one before has created
		if err := lockAccess(ctx, tx); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, hasUsers).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return ErrSetupDone
		}

		if err := insertUser(ctx, tx, admin); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
            INSERT INTO apps (id, app_id, name, description, owner_id) VALUES ($1, $2, $3, '', $4)`,
			app.ID, app.AppID, app.Name, admin.ID)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "apps_app_id_key" {
			return &InputError{"app_id is taken by an app that exists already"}
		}
		if err != nil {
			return err
		}
		return InsertAPIKey(ctx, tx, key)
	})
}
