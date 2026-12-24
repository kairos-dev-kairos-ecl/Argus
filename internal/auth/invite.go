package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Invite represents a pending user invitation.
type Invite struct {
	ID         uuid.UUID
	Email      string
	Role       string
	TokenHash  string
	InvitedBy  uuid.UUID
	ExpiresAt  time.Time
	Expired    bool // by the clock of the database, which also revokes
	AcceptedAt *time.Time
	CreatedAt  time.Time
}

// InviteStore defines the persistence contract for invitations.
type InviteStore interface {
	// Create returns ErrNotAdmin if invitedBy is not an active admin.
	Create(ctx context.Context, email, role string, invitedBy uuid.UUID, tokenHash string, expiresAt time.Time) (*Invite, error)
	GetByTokenHash(ctx context.Context, tokenHash string) (*Invite, error)
	// Accept saves the user made from the invite and marks the invite accepted,
	// or does neither if the invite no longer counts.
	Accept(ctx context.Context, tokenHash string, user *User) error
}

// PgInviteStore is a PostgreSQL-backed InviteStore.
type PgInviteStore struct {
	pool *limitedPool
}

// NewPgInviteStore creates a new PgInviteStore.
func NewPgInviteStore(pool *pgxpool.Pool) *PgInviteStore {
	return &PgInviteStore{pool: limited(pool)}
}

const inviteColumns = `i.id, i.email, i.role, i.token_hash, i.invited_by, i.expires_at, i.expires_at <= now(),
	i.accepted_at, i.created_at`

func scanInvite(row scannable) (*Invite, error) {
	i := &Invite{}
	err := row.Scan(&i.ID, &i.Email, &i.Role, &i.TokenHash, &i.InvitedBy, &i.ExpiresAt, &i.Expired,
		&i.AcceptedAt, &i.CreatedAt)
	if err != nil {
		return nil, err
	}
	return i, nil
}

// Create implements InviteStore.
func (s *PgInviteStore) Create(ctx context.Context, email, role string, invitedBy uuid.UUID, tokenHash string, expiresAt time.Time) (*Invite, error) {
	var invite *Invite
	err := s.pool.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAsAdmin(ctx, tx, invitedBy); err != nil {
			return err
		}
		var err error
		invite, err = scanInvite(tx.QueryRow(ctx,
			`INSERT INTO invites AS i (email, role, token_hash, invited_by, expires_at)
			 VALUES (lower($1), $2, $3, $4, $5)
			 RETURNING `+inviteColumns,
			email, role, tokenHash, invitedBy, expiresAt))
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("create invite: %w", err)
	}
	return invite, nil
}

// inviteByTokenHash finds an invite only while its author is an active admin, or
// an admin who was removed could come back through one.
const inviteByTokenHash = `SELECT ` + inviteColumns + `
	FROM invites i JOIN users u ON u.id = i.invited_by AND u.role = 'admin' AND u.status = 'active'
	WHERE i.token_hash = $1`

// GetByTokenHash looks up an invite by the SHA-256 hash of the raw token.
func (s *PgInviteStore) GetByTokenHash(ctx context.Context, tokenHash string) (*Invite, error) {
	invite, err := scanInvite(s.pool.QueryRow(ctx, inviteByTokenHash, tokenHash))
	if err != nil {
		return nil, fmt.Errorf("get invite by token hash: %w", err)
	}
	return invite, nil
}

// Accept implements InviteStore.
func (s *PgInviteStore) Accept(ctx context.Context, tokenHash string, user *User) error {
	return s.pool.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// The author stays an admin until the end
		if err := lockAccess(ctx, tx); err != nil {
			return err
		}
		invite, err := usable(scanInvite(tx.QueryRow(ctx, inviteByTokenHash+` FOR UPDATE OF i`, tokenHash)))
		if err != nil {
			return err
		}
		if err := insertUser(ctx, tx, user); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE invites SET accepted_at = now() WHERE id = $1`, invite.ID)
		return err
	})
}

// usable returns the invite that was looked up, or an InputError if it does not
// exist or no longer counts.
func usable(invite *Invite, err error) (*Invite, error) {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, &InputError{"invite not found"}
	case err != nil:
		return nil, err
	case invite.AcceptedAt != nil:
		return nil, &InputError{"invite already accepted"}
	case invite.Expired:
		return nil, &InputError{"invite expired"}
	}
	return invite, nil
}

// InviteService orchestrates invite lifecycle: generation, validation, acceptance.
type InviteService struct {
	store InviteStore
	users *UserService
}

// NewInviteService creates an InviteService. Only AcceptInvite needs users.
func NewInviteService(store InviteStore, users *UserService) *InviteService {
	return &InviteService{store: store, users: users}
}

// GenerateToken returns (rawToken, tokenHash).
// rawToken is 32 random bytes encoded as hex (64 characters).
// tokenHash is the SHA-256 of rawToken, also hex-encoded.
func GenerateToken() (string, string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("generate token: %w", err)
	}
	raw := hex.EncodeToString(b)
	h := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(h[:]), nil
}

// hashInviteToken returns the SHA-256 hex of a raw invite token string.
func hashInviteToken(raw string) string {
	h := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(h[:])
}

// CreateInvite generates a token and persists the invite for 7 days.
// Returns the raw token (to embed in the invite URL) and the stored Invite.
// It returns ErrNotAdmin if invitedBy is not an active admin.
func (svc *InviteService) CreateInvite(ctx context.Context, email, role string, invitedBy uuid.UUID) (string, *Invite, error) {
	if !ValidRole(role) {
		return "", nil, errInvalidRole
	}
	raw, hash, err := GenerateToken()
	if err != nil {
		return "", nil, err
	}
	expiresAt := time.Now().Add(7 * 24 * time.Hour)
	invite, err := svc.store.Create(ctx, email, role, invitedBy, hash, expiresAt)
	if err != nil {
		return "", nil, err
	}
	return raw, invite, nil
}

// GetByToken hashes the raw token and fetches the matching invite.
// Returns an InputError if the invite does not exist, is expired, or is already accepted.
func (svc *InviteService) GetByToken(ctx context.Context, rawToken string) (*Invite, error) {
	return usable(svc.store.GetByTokenHash(ctx, hashInviteToken(rawToken)))
}

// AcceptInvite creates the invited user and marks the invite accepted.
func (svc *InviteService) AcceptInvite(ctx context.Context, rawToken, displayName, password string) (*User, error) {
	invite, err := svc.GetByToken(ctx, rawToken)
	if err != nil {
		return nil, err
	}
	// Takes long, so it comes before the transaction, which looks again
	user, err := svc.users.newUser(ctx, invite.Email, displayName, password, invite.Role, &invite.InvitedBy)
	if err != nil {
		return nil, fmt.Errorf("create invited user: %w", err)
	}
	if err := svc.store.Accept(ctx, invite.TokenHash, user); err != nil {
		return nil, fmt.Errorf("accept invite: %w", err)
	}
	return user, nil
}
