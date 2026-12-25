package auth

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ---------- PgUserStore ----------

// PgUserStore implements UserStore against the users table (migration 007).
type PgUserStore struct {
	db *LimitedPool
}

// userColumns are the columns scanUser reads.
const userColumns = `id, email, display_name, role, password_hash, status,
        password_changed_at, last_login_at, last_login_ip,
        failed_login_count, locked_until, created_by,
        invited_at, mfa_enabled, external_provider, external_id,
        created_at, updated_at`

// NewPgUserStore creates a new PgUserStore.
func NewPgUserStore(db *pgxpool.Pool) *PgUserStore {
	return &PgUserStore{db: Limited(db)}
}

// CreateUser implements UserStore.
func (s *PgUserStore) CreateUser(ctx context.Context, user *User) error {
	lock := lockAccess // for the command line: setup in the browser must not run meanwhile
	if user.CreatedBy != nil {
		lock = func(ctx context.Context, tx pgx.Tx) error { return lockAsAdmin(ctx, tx, *user.CreatedBy) }
	}
	return s.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := lock(ctx, tx); err != nil {
			return err
		}
		return insertUser(ctx, tx, user)
	})
}

// insertUser saves a new user, and sets user.Email to the address as saved.
func insertUser(ctx context.Context, tx pgx.Tx, user *User) error {
	err := tx.QueryRow(ctx, `
        INSERT INTO users (id, email, display_name, role, password_hash, status,
            password_changed_at, failed_login_count, created_by, created_at, updated_at)
        VALUES ($1,lower($2),$3,$4,$5,$6,$7,$8,$9,$10,$11)
        RETURNING email
    `,
		user.ID, user.Email, user.DisplayName, user.Role, user.PasswordHash,
		user.Status, user.PasswordChangedAt, user.FailedLoginCount, user.CreatedBy,
		user.CreatedAt, user.UpdatedAt,
	).Scan(&user.Email)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) &&
		(pgErr.ConstraintName == "users_email_key" || pgErr.ConstraintName == "users_email_lower_key") {
		return ErrEmailTaken
	}
	return err
}

// accessLock is the key of the advisory lock that lockAccess takes.
const accessLock = 0x6172677573 // "argus"

// lockAccess makes transactions take turns if they change who is an admin or
// depend on it. It must be the first statement: the later ones then see all that
// the transaction before has done, and locks on rows cannot cause a deadlock.
func lockAccess(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(accessLock))
	return err
}

// lockAsAdmin is lockAccess for something that only an admin may do. It returns
// ErrNotAdmin if actorID is not one. The role in an access token does not settle
// this, because it can be out of date.
func lockAsAdmin(ctx context.Context, tx pgx.Tx, actorID uuid.UUID) error {
	if err := lockAccess(ctx, tx); err != nil {
		return err
	}
	var admin bool
	err := tx.QueryRow(ctx, `
        SELECT EXISTS (SELECT 1 FROM users WHERE id = $1 AND role = 'admin' AND status = 'active')`, actorID).Scan(&admin)
	if err == nil && !admin {
		return ErrNotAdmin
	}
	return err
}

func (s *PgUserStore) GetUserByID(ctx context.Context, id uuid.UUID) (*User, error) {
	if s.db == nil {
		return nil, ErrAuthUnavailable
	}
	row := s.db.QueryRow(ctx, `SELECT `+userColumns+`
        FROM users WHERE id = $1
    `, id)
	user, err := scanUser(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	return user, err
}

func (s *PgUserStore) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	if s.db == nil {
		return nil, ErrAuthUnavailable
	}
	row := s.db.QueryRow(ctx, `SELECT `+userColumns+`
        FROM users WHERE lower(email) = lower($1)
    `, email)
	u, err := scanUser(row)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil // not found → nil, nil (caller checks nil)
		}
		return nil, err
	}
	return u, nil
}

func (s *PgUserStore) ListUsers(ctx context.Context, filters map[string]interface{}) ([]*User, error) {
	if s.db == nil {
		return nil, ErrAuthUnavailable
	}
	rows, err := s.db.Query(ctx, `SELECT `+userColumns+`
        FROM users ORDER BY created_at DESC LIMIT 1000
    `)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

// updateOne runs an update of one user's row. Such updates name the columns they
// change and take nothing from an earlier read, so they cannot undo each other.
func (s *PgUserStore) updateOne(ctx context.Context, sql string, args ...any) error {
	if s.db == nil {
		return ErrAuthUnavailable
	}
	tag, err := s.db.Exec(ctx, sql, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrUserNotFound
	}
	return nil
}

// RecordLoginFailure implements UserStore.
func (s *PgUserStore) RecordLoginFailure(ctx context.Context, userID uuid.UUID, maxFailures int, lockFor time.Duration) error {
	return s.updateOne(ctx, `
        UPDATE users SET failed_login_count = failed_login_count + 1,
            locked_until = CASE WHEN failed_login_count + 1 >= $2
                THEN now() + make_interval(secs => $3) ELSE locked_until END,
            updated_at = now()
        WHERE id = $1`, userID, maxFailures, lockFor.Seconds())
}

// RecordLoginSuccess implements UserStore.
func (s *PgUserStore) RecordLoginSuccess(ctx context.Context, userID uuid.UUID, passwordHash, ip string) (*User, error) {
	if s.db == nil {
		return nil, ErrAuthUnavailable
	}
	user, err := scanUser(s.db.QueryRow(ctx, `
        UPDATE users SET failed_login_count = 0, locked_until = NULL,
            last_login_at = now(), last_login_ip = $3, updated_at = now()
        WHERE id = $1 AND password_hash = $2 AND status = 'active'
            AND (locked_until IS NULL OR locked_until <= now())
        RETURNING `+userColumns, userID, passwordHash, ip))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInvalidCredentials
	}
	return user, err
}

// revokeSessions ends the sessions of a user but the one called keep.
const revokeSessions = `
        UPDATE sessions SET revoked_at = now() WHERE user_id = $1 AND id <> $2 AND revoked_at IS NULL`

// SetPasswordHash implements UserStore.
func (s *PgUserStore) SetPasswordHash(ctx context.Context, userID uuid.UUID, passwordHash string) error {
	return s.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
            UPDATE users SET password_hash = $2, password_changed_at = now(), failed_login_count = 0, updated_at = now()
            WHERE id = $1`, userID, passwordHash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrUserNotFound
		}
		_, err = tx.Exec(ctx, revokeSessions, userID, "")
		return err
	})
}

// ChangePassword implements UserStore.
func (s *PgUserStore) ChangePassword(ctx context.Context, userID uuid.UUID, oldHash, newHash, keep string) error {
	return s.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
            UPDATE users SET password_hash = $3, password_changed_at = now(), failed_login_count = 0, updated_at = now()
            WHERE id = $1 AND password_hash = $2 AND status = 'active'
                AND (locked_until IS NULL OR locked_until <= now())`, userID, oldHash, newHash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrInvalidCredentials
		}
		_, err = tx.Exec(ctx, revokeSessions, userID, keep)
		return err
	})
}

// SetAccess implements UserStore.
func (s *PgUserStore) SetAccess(ctx context.Context, actorID, userID uuid.UUID, role, status string) (*User, error) {
	return s.setAccess(ctx, userID, role, status, func(ctx context.Context, tx pgx.Tx) error {
		return lockAsAdmin(ctx, tx, actorID)
	})
}

// SetAccessByOperator implements UserStore.
func (s *PgUserStore) SetAccessByOperator(ctx context.Context, userID uuid.UUID, role, status string) (*User, error) {
	return s.setAccess(ctx, userID, role, status, lockAccess)
}

func (s *PgUserStore) setAccess(ctx context.Context, userID uuid.UUID, role, status string,
	lock func(ctx context.Context, tx pgx.Tx) error) (*User, error) {
	var user *User
	err := s.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		err := lock(ctx, tx)
		if err != nil {
			return err
		}
		// See CreateSession for the lock on the row
		user, err = scanUser(tx.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1 FOR NO KEY UPDATE`, userID))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUserNotFound
		}
		if err != nil {
			return err
		}

		before := *user
		if role != "" {
			user.Role = role
		}
		if status != "" {
			user.Status = status
		}
		if user.Role == before.Role && user.Status == before.Status {
			return nil
		}
		if before.activeAdmin() && !user.activeAdmin() {
			var others bool
			if err = tx.QueryRow(ctx, `
                SELECT EXISTS (SELECT 1 FROM users WHERE id <> $1 AND role = 'admin' AND status = 'active')`,
				userID).Scan(&others); err != nil {
				return err
			}
			if !others {
				return ErrLastAdmin
			}
			// Or their invites would count again if they become an admin again
			if _, err = tx.Exec(ctx, `
                UPDATE invites SET expires_at = now()
                WHERE invited_by = $1 AND accepted_at IS NULL AND expires_at > now()`, userID); err != nil {
				return err
			}
		}
		if _, err = tx.Exec(ctx, `UPDATE users SET role = $2, status = $3, updated_at = now() WHERE id = $1`,
			userID, user.Role, user.Status); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, revokeSessions, userID, "")
		return err
	})
	if err != nil {
		return nil, err
	}
	return user, nil
}

func (u *User) activeAdmin() bool { return u.Role == RoleAdmin && u.Status == StatusActive }

func (s *PgUserStore) UnlockUser(ctx context.Context, userID uuid.UUID) error {
	if s.db == nil {
		return ErrAuthUnavailable
	}
	_, err := s.db.Exec(ctx, `
        UPDATE users SET locked_until=NULL, failed_login_count=0, updated_at=now()
        WHERE id=$1
    `, userID)
	return err
}

// scanUser scans a single user row (shared by Query and QueryRow).
type scannable interface {
	Scan(dest ...any) error
}

func scanUser(row scannable) (*User, error) {
	u := &User{}
	err := row.Scan(
		&u.ID, &u.Email, &u.DisplayName, &u.Role, &u.PasswordHash, &u.Status,
		&u.PasswordChangedAt, &u.LastLoginAt, &u.LastLoginIP,
		&u.FailedLoginCount, &u.LockedUntil, &u.CreatedBy,
		&u.InvitedAt, &u.MFAEnabled, &u.ExternalProvider, &u.ExternalID,
		&u.CreatedAt, &u.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return u, nil
}

// ---------- PgSessionStore ----------

// PgSessionStore implements SessionStore against the sessions table.
type PgSessionStore struct {
	db   *LimitedPool
	idle time.Duration
}

// NewPgSessionStore creates a new PgSessionStore. An idle limit of 0 means
// DefaultSessionIdle.
func NewPgSessionStore(db *pgxpool.Pool, idle time.Duration) *PgSessionStore {
	if idle == 0 {
		idle = DefaultSessionIdle
	}
	return &PgSessionStore{db: Limited(db), idle: idle}
}

// sessionColumns are the columns scanSession reads.
const sessionColumns = `id, user_id, refresh_token_hash, COALESCE(user_agent, ''), COALESCE(host(ip_address), ''),
        EXTRACT(EPOCH FROM created_at)::bigint, EXTRACT(EPOCH FROM expires_at)::bigint,
        EXTRACT(EPOCH FROM revoked_at)::bigint, EXTRACT(EPOCH FROM last_used_at)::bigint`

func (s *PgSessionStore) scanSession(row scannable) (*Session, error) {
	sess := &Session{}
	err := row.Scan(
		&sess.ID, &sess.UserID, &sess.RefreshTokenHash, &sess.UserAgent, &sess.IPAddress,
		&sess.CreatedAt, &sess.ExpiresAt, &sess.RevokedAt, &sess.LastUsedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrSessionInvalid
	}
	if err != nil {
		return nil, err
	}
	sess.IdleExpiresAt = sess.LastUsedAt + int64(s.idle.Seconds())
	return sess, nil
}

// GetSessionByID implements SessionStore.
func (s *PgSessionStore) GetSessionByID(ctx context.Context, id string) (*Session, error) {
	return s.scanSession(s.db.QueryRow(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id = $1`, id))
}

// GetSessionByUserID implements SessionStore.
func (s *PgSessionStore) GetSessionByUserID(ctx context.Context, userID string) ([]Session, error) {
	rows, err := s.db.Query(ctx, `
        SELECT `+sessionColumns+` FROM sessions WHERE user_id = $1 ORDER BY created_at ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sessions []Session
	for rows.Next() {
		sess, err := s.scanSession(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, *sess)
	}
	return sessions, rows.Err()
}

// TouchSession implements SessionStore.
func (s *PgSessionStore) TouchSession(ctx context.Context, sessionID string) error {
	_, err := s.db.Exec(ctx, `UPDATE sessions SET last_used_at = now() WHERE id = $1 AND revoked_at IS NULL`, sessionID)
	return err
}

// CreateSession implements SessionStore.
func (s *PgSessionStore) CreateSession(ctx context.Context, sess *Session, authenticated *User) (*User, error) {
	var user *User
	err := s.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// The lock waits for a change in progress and holds off later ones. So a
		// change that revokes sessions is seen here, or sees this session. It
		// also makes logins of one user take turns, or they could pass the limit.
		var err error
		user, err = scanUser(tx.QueryRow(ctx, `SELECT `+userColumns+`
            FROM users
            WHERE id = $1 AND status = 'active' AND password_hash = $2 AND mfa_enabled = $3
            FOR NO KEY UPDATE`, sess.UserID, authenticated.PasswordHash, authenticated.MFAEnabled))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidCredentials
		}
		if err != nil {
			return err
		}
		// Their tokens are refused with or without the row
		if _, err = tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1 AND expires_at <= now()`, sess.UserID); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `
            UPDATE sessions SET revoked_at = now() WHERE id IN (
                SELECT id FROM sessions
                WHERE user_id = $1 AND revoked_at IS NULL AND last_used_at > now() - make_interval(secs => $2)
                ORDER BY created_at DESC, id OFFSET $3)`,
			sess.UserID, s.idle.Seconds(), maxLiveSessions-1); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
            INSERT INTO sessions (id, user_id, refresh_token_hash, user_agent, ip_address,
                expires_at, created_at, last_used_at)
            VALUES ($1, $2, $3, NULLIF($4, ''), $5, to_timestamp($6), clock_timestamp(), clock_timestamp())`,
			sess.ID, sess.UserID, sess.RefreshTokenHash, strings.ToValidUTF8(sess.UserAgent, "?"),
			inetOrNull(sess.IPAddress), sess.ExpiresAt)
		return err
	})
	if err != nil {
		return nil, err
	}
	return user, nil
}

// inetOrNull returns ip for an INET column, or nil if it is not an address. It
// can come from a header, so anything is possible.
func inetOrNull(ip string) *netip.Addr {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return nil
	}
	addr = addr.WithZone("") // INET has no zones
	return &addr
}

// lockSessionByToken locks the session of a refresh token and returns it. used is
// how long ago the token was exchanged, or nil if it is the current one.
func (s *PgSessionStore) lockSessionByToken(ctx context.Context, tx pgx.Tx, refreshToken string) (sess *Session, used *float64, err error) {
	hash := hashToken(refreshToken)
	// If another request is exchanging the token, this waits and then finds none
	sess, err = s.scanSession(tx.QueryRow(ctx, `
        SELECT `+sessionColumns+` FROM sessions WHERE refresh_token_hash = $1 FOR UPDATE`, hash))
	if !errors.Is(err, ErrSessionInvalid) {
		return sess, nil, err
	}
	var id string
	err = tx.QueryRow(ctx, `
        SELECT session_id, EXTRACT(EPOCH FROM now() - used_at)::float8
        FROM session_used_tokens WHERE token_hash = $1`, hash).Scan(&id, &used)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrSessionInvalid
	}
	if err != nil {
		return nil, nil, err
	}
	sess, err = s.scanSession(tx.QueryRow(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id = $1 FOR UPDATE`, id))
	return sess, used, err
}

// RefreshSession implements SessionStore.
func (s *PgSessionStore) RefreshSession(ctx context.Context, refreshToken string) (next string, sess *Session, user *User, err error) {
	reused := false
	err = s.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var used *float64
		var err error
		if sess, used, err = s.lockSessionByToken(ctx, tx, refreshToken); err != nil {
			return err
		}
		if !sess.Live(time.Now()) {
			return ErrSessionInvalid
		}
		if used != nil && *used > refreshGrace.Seconds() {
			reused = true
			_, err = tx.Exec(ctx, `UPDATE sessions SET revoked_at = now() WHERE id = $1`, sess.ID)
			return err
		}
		user, err = scanUser(tx.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1`, sess.UserID))
		if err != nil {
			return err
		}
		if user.Status != "active" {
			return ErrSessionInvalid
		}

		if used == nil {
			nonce := make([]byte, 32)
			if _, err := rand.Read(nonce); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
                INSERT INTO session_used_tokens (token_hash, session_id, next_nonce) VALUES ($1, $2, $3)`,
				sess.RefreshTokenHash, sess.ID, nonce); err != nil {
				return err
			}
			next = nextRefreshToken(refreshToken, nonce)
			sess.RefreshTokenHash = hashToken(next)
			_, err = tx.Exec(ctx, `
                UPDATE sessions SET refresh_token_hash = $2, last_used_at = now() WHERE id = $1`,
				sess.ID, sess.RefreshTokenHash)
			return err
		}
		// Every request with the old token gets the current one. The answers can
		// reach a browser in any order, or not at all, and its tabs share one
		// cookie, so the last answer has to be as good as the first.
		next = refreshToken
		for hashToken(next) != sess.RefreshTokenHash {
			var nonce []byte
			if err := tx.QueryRow(ctx, `
                SELECT next_nonce FROM session_used_tokens WHERE token_hash = $1 AND session_id = $2`,
				hashToken(next), sess.ID).Scan(&nonce); err != nil {
				return fmt.Errorf("follow used refresh token: %w", err)
			}
			next = nextRefreshToken(next, nonce)
		}
		return nil
	})
	if err != nil {
		return "", nil, nil, err
	}
	if reused {
		return "", nil, nil, &RefreshTokenReusedError{SessionID: sess.ID, UserID: sess.UserID}
	}
	return next, sess, user, nil
}

// RevokeUserSession implements SessionStore.
func (s *PgSessionStore) RevokeUserSession(ctx context.Context, userID, sessionID string) error {
	tag, err := s.db.Exec(ctx, `
        UPDATE sessions SET revoked_at = COALESCE(revoked_at, now()) WHERE id = $1 AND user_id = $2`, sessionID, userID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrSessionInvalid
	}
	return err
}

// RevokeUserSessions implements SessionStore.
func (s *PgSessionStore) RevokeUserSessions(ctx context.Context, userID, keep string) (int, error) {
	tag, err := s.db.Exec(ctx, revokeSessions, userID, keep)
	return int(tag.RowsAffected()), err
}

// RevokeSessionByToken implements SessionStore.
func (s *PgSessionStore) RevokeSessionByToken(ctx context.Context, refreshToken string) (string, error) {
	var userID string
	err := s.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		sess, _, err := s.lockSessionByToken(ctx, tx, refreshToken)
		if err != nil {
			return err
		}
		userID = sess.UserID
		_, err = tx.Exec(ctx, `UPDATE sessions SET revoked_at = COALESCE(revoked_at, now()) WHERE id = $1`, sess.ID)
		return err
	})
	if errors.Is(err, ErrSessionInvalid) {
		return "", nil
	}
	return userID, err
}

// ---------- PgAuditStore ----------

// PgAuditStore implements AuditStore against the audit_log table (migration 007).
type PgAuditStore struct {
	db *LimitedPool
}

// NewPgAuditStore creates a new PgAuditStore.
func NewPgAuditStore(db *pgxpool.Pool) *PgAuditStore {
	return &PgAuditStore{db: Limited(db)}
}

func (s *PgAuditStore) LogEntry(ctx context.Context, entry *AuditLogEntry) error {
	if s.db == nil {
		return nil // non-fatal: degrade gracefully
	}
	detailJSON, err := json.Marshal(entry.Detail)
	if err != nil {
		detailJSON = []byte("{}")
	}

	// Convert empty user agent to NULL
	var userAgent interface{} = entry.UserAgent
	if entry.UserAgent == "" {
		userAgent = nil
	}

	_, err = s.db.Exec(ctx, `
        INSERT INTO audit_log (id, user_id, action, resource, detail, ip_address, user_agent, timestamp)
        VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
    `,
		entry.ID, entry.UserID, entry.Action, entry.Resource,
		detailJSON, inetOrNull(entry.IPAddress), userAgent, entry.Timestamp,
	)
	return err
}

func (s *PgAuditStore) GetEntries(ctx context.Context, filters map[string]interface{}, limit, offset int) ([]*AuditLogEntry, error) {
	if s.db == nil {
		return nil, ErrAuthUnavailable
	}
	rows, err := s.db.Query(ctx, `
        SELECT id, user_id, action, resource, COALESCE(detail, '{}'), COALESCE(host(ip_address), ''), COALESCE(user_agent, ''), timestamp
        FROM audit_log ORDER BY timestamp DESC LIMIT $1 OFFSET $2
    `, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAuditEntries(rows)
}

func (s *PgAuditStore) GetEntriesByUser(ctx context.Context, userID uuid.UUID, limit, offset int) ([]*AuditLogEntry, error) {
	if s.db == nil {
		return nil, ErrAuthUnavailable
	}
	rows, err := s.db.Query(ctx, `
        SELECT id, user_id, action, resource, COALESCE(detail, '{}'), COALESCE(host(ip_address), ''), COALESCE(user_agent, ''), timestamp
        FROM audit_log WHERE user_id=$1 ORDER BY timestamp DESC LIMIT $2 OFFSET $3
    `, userID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAuditEntries(rows)
}

func (s *PgAuditStore) GetEntriesByAction(ctx context.Context, action string, limit, offset int) ([]*AuditLogEntry, error) {
	if s.db == nil {
		return nil, ErrAuthUnavailable
	}
	rows, err := s.db.Query(ctx, `
        SELECT id, user_id, action, resource, COALESCE(detail, '{}'), COALESCE(host(ip_address), ''), COALESCE(user_agent, ''), timestamp
        FROM audit_log WHERE action=$1 ORDER BY timestamp DESC LIMIT $2 OFFSET $3
    `, action, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAuditEntries(rows)
}

func (s *PgAuditStore) Count(ctx context.Context, filters map[string]interface{}) (int64, error) {
	if s.db == nil {
		return 0, ErrAuthUnavailable
	}
	var count int64
	err := s.db.QueryRow(ctx, `SELECT COUNT(*) FROM audit_log`).Scan(&count)
	return count, err
}

func scanAuditEntries(rows pgx.Rows) ([]*AuditLogEntry, error) {
	var entries []*AuditLogEntry
	for rows.Next() {
		e := &AuditLogEntry{}
		var detailJSON []byte
		err := rows.Scan(
			&e.ID, &e.UserID, &e.Action, &e.Resource,
			&detailJSON, &e.IPAddress, &e.UserAgent, &e.Timestamp,
		)
		if err != nil {
			return nil, err
		}
		if len(detailJSON) > 0 {
			json.Unmarshal(detailJSON, &e.Detail)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}
