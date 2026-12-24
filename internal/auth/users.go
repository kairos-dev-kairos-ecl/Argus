package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

var (
	// ErrInvalidCredentials means the password was not accepted, whatever the reason.
	ErrInvalidCredentials = errors.New("invalid credentials")
	// ErrUserNotFound means no user has the given ID.
	ErrUserNotFound = errors.New("user not found")
	// ErrUserNotActive means the account is suspended or otherwise not in use.
	ErrUserNotActive = errors.New("user is not active")
	// ErrEmailTaken means that a user has the address, perhaps a deactivated one.
	ErrEmailTaken = errors.New("a user with this email already exists")
	// ErrNotAdmin means that the acting user is not an active admin, whatever
	// their token says.
	ErrNotAdmin = errors.New("only an active admin can do this")
	// ErrLastAdmin means that the change would leave nobody to manage users.
	ErrLastAdmin = errors.New("the last active admin cannot be demoted, suspended or removed")
)

// Values of User.Status. Only active users can log in.
const (
	StatusActive    = "active"
	StatusSuspended = "suspended"
	// StatusDeactivated is what is left of a removed user. The row stays, for the
	// audit log and so that nobody else gets the address.
	StatusDeactivated = "deactivated"
)

const (
	bcryptCost = 12
	// dummyHash has this cost too. It is compared with the password when there is
	// no user, so that this takes as long. Nobody knows its password.
	dummyHash = "$2a$12$GQMA0OS7xEPAQoN2PVS37OTlbZmfHSiN8pGUXsyvog44WSgfVF5Se"
)

// User represents a user in the system. Secrets of the second factor are left
// out: only the MFA store reads and writes them. Handlers do not send a User to
// clients; the tags are for when one does by mistake.
type User struct {
	ID                uuid.UUID
	Email             string
	DisplayName       string
	Role              string
	Status            string
	PasswordHash      string `json:"-"`
	PasswordChangedAt *time.Time
	LastLoginAt       *time.Time
	LastLoginIP       *string
	FailedLoginCount  int
	LockedUntil       *time.Time
	CreatedBy         *uuid.UUID
	InvitedAt         *time.Time
	MFAEnabled        bool `json:"-"`
	ExternalProvider  *string
	ExternalID        *string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// UserStore defines the interface for user persistence
type UserStore interface {
	// CreateUser creates a new user. It returns ErrEmailTaken if there is one
	// with the same address, and ErrNotAdmin if user.CreatedBy is set and not an
	// active admin. Letter case does not count in addresses; they are saved in
	// lower case, and user.Email is set to that.
	CreateUser(ctx context.Context, user *User) error
	// GetUserByID retrieves a user by ID
	GetUserByID(ctx context.Context, id uuid.UUID) (*User, error)
	// GetUserByEmail retrieves a user by email, in any letter case
	GetUserByEmail(ctx context.Context, email string) (*User, error)
	// ListUsers retrieves all users with optional filtering
	ListUsers(ctx context.Context, filters map[string]interface{}) ([]*User, error)
	// RecordLoginFailure counts a wrong password and locks the account for
	// lockFor once there are maxFailures
	RecordLoginFailure(ctx context.Context, userID uuid.UUID, maxFailures int, lockFor time.Duration) error
	// RecordLoginSuccess completes a login and returns the user as it is now.
	// It returns ErrInvalidCredentials if, since the password was checked, the
	// account was locked or deactivated or passwordHash was replaced.
	RecordLoginSuccess(ctx context.Context, userID uuid.UUID, passwordHash, ip string) (*User, error)
	// SetPasswordHash replaces the password, resets the count of wrong ones and
	// revokes every session
	SetPasswordHash(ctx context.Context, userID uuid.UUID, passwordHash string) error
	// ChangePassword replaces oldHash and revokes every session but the one
	// called keep. It returns ErrInvalidCredentials if the account was locked or
	// deactivated, or oldHash replaced, since the old password was checked.
	ChangePassword(ctx context.Context, userID uuid.UUID, oldHash, newHash, keep string) error
	// SetAccess changes the role and the status, where "" means no change, and
	// returns the user as it is now. If either is different from before, it
	// revokes every session, because tokens carry the role, and the open invites
	// of a user who is no longer an active admin. It changes nothing and returns
	// ErrNotAdmin if actorID is not an active admin, or ErrLastAdmin if none
	// would be left.
	SetAccess(ctx context.Context, actorID, userID uuid.UUID, role, status string) (*User, error)
	// SetAccessByOperator is SetAccess for whoever has the database password, on
	// the command line. No request may lead to it.
	SetAccessByOperator(ctx context.Context, userID uuid.UUID, role, status string) (*User, error)
	// UnlockUser removes account lockout
	UnlockUser(ctx context.Context, userID uuid.UUID) error
}

// UserService handles user business logic
type UserService struct {
	store           UserStore
	breached        BreachChecker
	compare         func(hash, password []byte) error
	maxFailedLogins int
	lockoutDuration time.Duration
}

// NewUserService creates a new user service. Without a breach checker it cannot
// set passwords.
func NewUserService(store UserStore, breached BreachChecker) *UserService {
	return &UserService{
		store:           store,
		breached:        breached,
		compare:         bcrypt.CompareHashAndPassword,
		maxFailedLogins: 5,
		lockoutDuration: 15 * time.Minute,
	}
}

// hashPassword is the only way to a new hash, so that every password that is set
// has passed ValidatePassword.
func (us *UserService) hashPassword(ctx context.Context, password string) (string, error) {
	if err := ValidatePassword(ctx, password, us.breached); err != nil {
		return "", err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return "", fmt.Errorf("failed to hash password: %w", err)
	}
	return string(hash), nil
}

// CreateUser creates an active user. createdByID is who asks for it, and must be
// an active admin. Only the first-run setup and the command line, where nobody is
// logged in, may pass nil.
func (us *UserService) CreateUser(ctx context.Context, email, displayName, password, role string, createdByID *uuid.UUID) (*User, error) {
	user, err := us.newUser(ctx, email, displayName, password, role, createdByID)
	if err != nil {
		return nil, err
	}
	if err := us.store.CreateUser(ctx, user); err != nil {
		return nil, fmt.Errorf("failed to create user: %w", err)
	}
	return user, nil
}

// newUser checks the values and returns an active user to be saved.
func (us *UserService) newUser(ctx context.Context, email, displayName, password, role string, createdByID *uuid.UUID) (*User, error) {
	if email == "" {
		return nil, &InputError{"email is required"}
	}
	if !ValidRole(role) {
		return nil, errInvalidRole
	}
	existing, err := us.store.GetUserByEmail(ctx, email)
	if err != nil {
		return nil, fmt.Errorf("failed to check existing user: %w", err)
	}
	if existing != nil {
		return nil, ErrEmailTaken
	}
	hash, err := us.hashPassword(ctx, password)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	return &User{
		ID:           uuid.New(),
		Email:        email,
		DisplayName:  displayName,
		PasswordHash: hash,
		Role:         role,
		Status:       StatusActive,
		CreatedBy:    createdByID,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}

// VerifyPassword checks if the provided password matches the user's hash
func (us *UserService) VerifyPassword(user *User, password string) error {
	return us.compare([]byte(user.PasswordHash), []byte(password))
}

// ResetPassword sets a password without the old one and revokes every session of
// the user. The caller must have authorized it.
//
// In a server, call SessionChecker.Invalidate after this and the methods below.
func (us *UserService) ResetPassword(ctx context.Context, userID uuid.UUID, newPassword string) error {
	hash, err := us.hashPassword(ctx, newPassword)
	if err != nil {
		return err
	}
	return us.store.SetPasswordHash(ctx, userID, hash)
}

// ChangePassword sets a password for a signed-in user, who has to give the
// current one, and revokes the user's sessions but the one called keep. It
// returns ErrInvalidCredentials if the current password is not accepted.
func (us *UserService) ChangePassword(ctx context.Context, userID uuid.UUID, current, newPassword, keep string) error {
	user, err := us.checkPassword(ctx, userID, current)
	if err != nil {
		return err
	}
	hash, err := us.hashPassword(ctx, newPassword)
	if err != nil {
		return err
	}
	return us.store.ChangePassword(ctx, userID, user.PasswordHash, hash, keep)
}

// CheckPassword verifies the password of a signed-in user before a sensitive
// change. Wrong ones count towards the account lock, as at login.
func (us *UserService) CheckPassword(ctx context.Context, userID uuid.UUID, password string) error {
	_, err := us.checkPassword(ctx, userID, password)
	return err
}

// checkPassword is CheckPassword, and returns the user with the hash that matched.
func (us *UserService) checkPassword(ctx context.Context, userID uuid.UUID, password string) (*User, error) {
	user, err := us.usableUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if password == "" {
		return nil, ErrInvalidCredentials
	}
	if us.VerifyPassword(user, password) != nil {
		return nil, us.wrongPassword(ctx, userID)
	}

	// Parallel guesses may have locked the account in the meantime
	current, err := us.usableUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if current.PasswordHash != user.PasswordHash {
		return nil, ErrInvalidCredentials
	}
	return user, nil
}

// usableUser returns the user, or ErrInvalidCredentials if the account is
// locked or not active.
func (us *UserService) usableUser(ctx context.Context, userID uuid.UUID) (*User, error) {
	user, err := us.store.GetUserByID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("load user: %w", err)
	}
	if user.Status != StatusActive || user.locked() {
		return nil, ErrInvalidCredentials
	}
	return user, nil
}

// wrongPassword counts a wrong password, even if the client has gone away. The
// store has its own time limit.
func (us *UserService) wrongPassword(ctx context.Context, userID uuid.UUID) error {
	err := us.store.RecordLoginFailure(context.WithoutCancel(ctx), userID, us.maxFailedLogins, us.lockoutDuration)
	if err != nil {
		return fmt.Errorf("record failed login: %w", err)
	}
	return ErrInvalidCredentials
}

// AuthenticateUser checks an email and a password, and locks the account after too
// many wrong ones. Whatever the reason, a refusal is ErrInvalidCredentials and
// takes one comparison. The text of the error says more, for the log only.
func (us *UserService) AuthenticateUser(ctx context.Context, email, password, ipAddress string) (*User, error) {
	user, err := us.store.GetUserByEmail(ctx, email)
	// Nobody has an address that the database does not take
	if err != nil && !errors.Is(err, ErrInvalidValue) {
		return nil, fmt.Errorf("authentication error: %w", err)
	}
	hash := dummyHash
	if user != nil {
		hash = user.PasswordHash
	}
	wrong := us.compare([]byte(hash), []byte(password)) != nil

	switch {
	case user == nil:
		return nil, fmt.Errorf("%w: no such user", ErrInvalidCredentials)
	case user.Status != StatusActive:
		return nil, fmt.Errorf("%w: user %s is %s", ErrInvalidCredentials, user.ID, user.Status)
	case user.locked():
		return nil, fmt.Errorf("%w: user %s is locked", ErrInvalidCredentials, user.ID)
	case wrong:
		return nil, us.wrongPassword(ctx, user.ID)
	}

	// The user read above may be out of date by now, so return the current one
	return us.store.RecordLoginSuccess(ctx, user.ID, user.PasswordHash, ipAddress)
}

func (u *User) locked() bool {
	return u.LockedUntil != nil && u.LockedUntil.After(time.Now())
}

// SetAccess is UserStore.SetAccess for values that are not checked yet.
func (us *UserService) SetAccess(ctx context.Context, actorID, userID uuid.UUID, role, status string) (*User, error) {
	if err := checkAccess(role, status); err != nil {
		return nil, err
	}
	return us.store.SetAccess(ctx, actorID, userID, role, status)
}

// SetAccessByOperator is UserStore.SetAccessByOperator for values that are not
// checked yet.
func (us *UserService) SetAccessByOperator(ctx context.Context, userID uuid.UUID, role, status string) (*User, error) {
	if err := checkAccess(role, status); err != nil {
		return nil, err
	}
	return us.store.SetAccessByOperator(ctx, userID, role, status)
}

func checkAccess(role, status string) error {
	if role != "" && !ValidRole(role) {
		return errInvalidRole
	}
	switch status {
	case "", StatusActive, StatusSuspended, StatusDeactivated:
		return nil
	}
	return &InputError{"invalid status; must be active, suspended or deactivated"}
}
