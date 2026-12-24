package auth

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"image/png"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp"
)

const (
	mfaIssuer        = "ArgusXDR"
	mfaEnrollmentTTL = 10 * time.Minute
	mfaMaxFailures   = 5
	mfaLockout       = 15 * time.Minute
	mfaBackupCodes   = 8
)

var (
	// ErrMFAAlreadyEnabled means MFA must be disabled before enrolling again.
	ErrMFAAlreadyEnabled = errors.New("mfa already enabled")
	// ErrMFANotEnabled means the user has no second factor to check.
	ErrMFANotEnabled = errors.New("mfa not enabled")
	// ErrMFACodeInvalid covers wrong codes and codes that were already used.
	ErrMFACodeInvalid = errors.New("mfa code invalid")
	// ErrMFALocked means there were too many wrong codes. The code was not checked.
	ErrMFALocked = errors.New("mfa locked")
	// ErrMFAEnrollmentExpired means there is no pending secret to confirm.
	ErrMFAEnrollmentExpired = errors.New("mfa enrolment expired")
)

// MFAState is a user's second factor as it stands while the row is locked.
type MFAState struct {
	Email           string
	Active          bool // the account, not MFA
	Enabled         bool
	SecretEncrypted string
	LockedUntil     *time.Time
}

// MFAStore persists second factors. It is the only writer of MFA columns.
type MFAStore interface {
	// InTx locks the user's row, so that attempts for one user run one after
	// the other, and commits if fn returns nil. The context that fn is given ends
	// when the transaction has taken too long.
	InTx(ctx context.Context, userID uuid.UUID, fn func(context.Context, MFAState, MFATx) error) error
}

// MFATx changes the second factor of the user that InTx locked.
type MFATx interface {
	SavePending(ctx context.Context, secretEncrypted string, expiresAt time.Time) error
	// Pending returns the encrypted secret awaiting confirmation, or "".
	Pending(ctx context.Context, now time.Time) (string, error)
	// Enable reports false if MFA was already on.
	Enable(ctx context.Context, secretEncrypted string, step int64, backupHashes []string) (bool, error)
	// AcceptStep reports false if this or a later step was already used.
	AcceptStep(ctx context.Context, step int64) (bool, error)
	// UseBackupCode reports false if there is no such unused code.
	UseBackupCode(ctx context.Context, hash string) (bool, error)
	// RecordFailure counts a wrong code and locks at maxFailures.
	RecordFailure(ctx context.Context, maxFailures int, lockUntil time.Time) error
	ClearFailures(ctx context.Context) error
	// Clear removes the second factor, its codes, its lock and any enrolment.
	Clear(ctx context.Context) error
	// RevokeSessions ends every session of the user but the one called keep.
	RevokeSessions(ctx context.Context, keep string) error
}

// MFAService manages TOTP second factors and their backup codes.
//
// Confirm and Disable keep the session named by the claims in their context and
// revoke the user's others. Without one they revoke all.
type MFAService struct {
	store MFAStore
	users *UserService
	key   []byte
	gcm   cipher.AEAD
	now   func() time.Time
}

// NewMFAService creates the service. key is 32 bytes in base64; it encrypts the
// secrets and keys the hashes of the backup codes.
func NewMFAService(store MFAStore, users *UserService, key string) (*MFAService, error) {
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("mfa encryption key must be 32 bytes in base64")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &MFAService{store: store, users: users, key: raw, gcm: gcm, now: time.Now}, nil
}

// Enroll creates a secret that waits 10 minutes for Confirm, replacing any
// earlier one. It returns the secret and a QR code as a PNG data URL.
func (s *MFAService) Enroll(ctx context.Context, userID uuid.UUID, password string) (secret, qrDataURL string, err error) {
	var email string
	err = s.store.InTx(ctx, userID, func(_ context.Context, st MFAState, _ MFATx) error {
		email = st.Email
		if st.Enabled {
			return ErrMFAAlreadyEnabled
		}
		return nil
	})
	if err != nil {
		return "", "", err
	}
	// Outside the transaction, because it is slow
	if err := s.users.CheckPassword(ctx, userID, password); err != nil {
		return "", "", err
	}

	key, err := GenerateTOTPSecret(email, mfaIssuer)
	if err != nil {
		return "", "", fmt.Errorf("generate secret: %w", err)
	}
	if qrDataURL, err = qrCode(key); err != nil {
		return "", "", err
	}
	encrypted, err := s.encrypt(key.Secret())
	if err != nil {
		return "", "", err
	}
	err = s.store.InTx(ctx, userID, func(ctx context.Context, st MFAState, tx MFATx) error {
		if st.Enabled {
			return ErrMFAAlreadyEnabled
		}
		return tx.SavePending(ctx, encrypted, s.now().Add(mfaEnrollmentTTL))
	})
	if err != nil {
		return "", "", err
	}
	return key.Secret(), qrDataURL, nil
}

// Confirm turns MFA on, given a code for the pending secret. The backup codes
// it returns cannot be read again.
func (s *MFAService) Confirm(ctx context.Context, userID uuid.UUID, code string) ([]string, error) {
	backupCodes, err := GenerateBackupCodes(mfaBackupCodes)
	if err != nil {
		return nil, err
	}
	hashes := make([]string, len(backupCodes))
	for i, c := range backupCodes {
		hashes[i] = hashBackupCode(s.key, userID, c)
	}

	err = s.attempt(ctx, userID, func(ctx context.Context, st MFAState, tx MFATx) (bool, error) {
		if st.Enabled {
			return false, ErrMFAAlreadyEnabled
		}
		pending, err := tx.Pending(ctx, s.now())
		if err != nil {
			return false, err
		}
		if pending == "" {
			return false, ErrMFAEnrollmentExpired
		}
		secret, err := s.decrypt(pending)
		if err != nil {
			return false, err
		}
		step, ok := matchTOTPStep(secret, code, s.now())
		if !ok {
			return false, nil
		}
		// The confirming code is used up too
		enabled, err := tx.Enable(ctx, pending, step, hashes)
		if err != nil {
			return false, err
		}
		if !enabled {
			return false, ErrMFAAlreadyEnabled
		}
		return true, revokeOthers(ctx, tx)
	})
	if err != nil {
		return nil, err
	}
	return backupCodes, nil
}

// Challenge checks the second factor of a login: a TOTP code, or a backup code
// if that is missing or wrong. Either works once.
func (s *MFAService) Challenge(ctx context.Context, userID uuid.UUID, code, backupCode string) error {
	return s.attempt(ctx, userID, func(ctx context.Context, st MFAState, tx MFATx) (bool, error) {
		return s.useCode(ctx, userID, st, tx, code, backupCode)
	})
}

// Disable turns MFA off, given a TOTP code or a backup code.
func (s *MFAService) Disable(ctx context.Context, userID uuid.UUID, code string) error {
	return s.attempt(ctx, userID, func(ctx context.Context, st MFAState, tx MFATx) (bool, error) {
		ok, err := s.useCode(ctx, userID, st, tx, code, code)
		if err != nil || !ok {
			return ok, err
		}
		if err := tx.Clear(ctx); err != nil {
			return false, err
		}
		return true, revokeOthers(ctx, tx)
	})
}

// Reset turns MFA off without a code, removes any lock and revokes all sessions
// of the user. The caller must have authorized it.
func (s *MFAService) Reset(ctx context.Context, userID uuid.UUID) error {
	return s.store.InTx(ctx, userID, func(ctx context.Context, _ MFAState, tx MFATx) error {
		if err := tx.Clear(ctx); err != nil {
			return err
		}
		return tx.RevokeSessions(ctx, "")
	})
}

// attempt runs check with the user's row locked. A locked user is refused
// before check looks at the code. If check reports false, the failure is
// counted, and that is committed.
func (s *MFAService) attempt(ctx context.Context, userID uuid.UUID, check func(context.Context, MFAState, MFATx) (bool, error)) error {
	valid := false
	err := s.store.InTx(ctx, userID, func(ctx context.Context, st MFAState, tx MFATx) error {
		now := s.now()
		if !st.Active {
			return ErrUserNotActive
		}
		if st.LockedUntil != nil && st.LockedUntil.After(now) {
			return ErrMFALocked
		}
		var err error
		if valid, err = check(ctx, st, tx); err != nil {
			return err
		}
		if !valid {
			return tx.RecordFailure(ctx, mfaMaxFailures, now.Add(mfaLockout))
		}
		return tx.ClearFailures(ctx)
	})
	if err != nil {
		return err
	}
	if !valid {
		return ErrMFACodeInvalid
	}
	return nil
}

func (s *MFAService) useCode(ctx context.Context, userID uuid.UUID, st MFAState, tx MFATx, code, backupCode string) (bool, error) {
	if !st.Enabled || st.SecretEncrypted == "" {
		return false, ErrMFANotEnabled
	}
	secret, err := s.decrypt(st.SecretEncrypted)
	if err != nil {
		return false, err
	}
	if step, ok := matchTOTPStep(secret, code, s.now()); ok {
		return tx.AcceptStep(ctx, step)
	}
	if backupCode == "" {
		return false, nil
	}
	return tx.UseBackupCode(ctx, hashBackupCode(s.key, userID, backupCode))
}

func revokeOthers(ctx context.Context, tx MFATx) error {
	current, _ := SessionIDFromContext(ctx)
	return tx.RevokeSessions(ctx, current)
}

// encrypt returns the nonce and the AES-256-GCM ciphertext in base64.
func (s *MFAService) encrypt(plain string) (string, error) {
	nonce := make([]byte, s.gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	return base64.StdEncoding.EncodeToString(s.gcm.Seal(nonce, nonce, []byte(plain), nil)), nil
}

func (s *MFAService) decrypt(encrypted string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(encrypted)
	if err != nil || len(raw) < s.gcm.NonceSize() {
		return "", errors.New("stored mfa secret is malformed")
	}
	n := s.gcm.NonceSize()
	plain, err := s.gcm.Open(nil, raw[:n], raw[n:], nil)
	if err != nil {
		return "", fmt.Errorf("decrypt mfa secret: %w", err)
	}
	return string(plain), nil
}

func qrCode(key *otp.Key) (string, error) {
	img, err := key.Image(256, 256)
	if err != nil {
		return "", fmt.Errorf("draw qr code: %w", err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return "", fmt.Errorf("encode qr code: %w", err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}
