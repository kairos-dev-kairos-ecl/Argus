package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"unicode"

	"github.com/google/uuid"
)

var (
	// ErrSetupDone means that there is a user, so that nobody can set up any more.
	ErrSetupDone = errors.New("setup already completed")
	// ErrSetupCode means that the setup code is missing or wrong.
	ErrSetupCode = errors.New("the setup code is missing or wrong")
)

// NewSetupCode returns a code for NewSetupManager. It has at least 128 random bits.
func NewSetupCode() (string, error) {
	return rand.Text(), nil // capital letters and the digits 2 to 7
}

// sameSetupCode compares in constant time. White space and letter case do not
// count, because people copy the code by hand.
func sameSetupCode(given, code string) bool {
	given = strings.ToUpper(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, given))
	return subtle.ConstantTimeCompare([]byte(given), []byte(code)) == 1
}

// SetupRequest is what the first-run setup needs to know.
type SetupRequest struct {
	SetupCode    string `json:"setup_code"`
	Email        string `json:"email"`
	DisplayName  string `json:"display_name"`
	Password     string `json:"password"`
	InstanceName string `json:"instance_name"`
	AppName      string `json:"app_name"`
	AppID        string `json:"app_id"`
}

// FirstApp is the app that setup creates.
type FirstApp struct {
	ID    uuid.UUID
	AppID string // what signals carry
	Name  string
}

// SetupResult is what setup has created.
type SetupResult struct {
	User   *User
	App    *FirstApp
	APIKey string // the only copy, only its hash is saved
}

// SetupStore defines the persistence of the first-run setup.
type SetupStore interface {
	// HasUsers reports whether there is any user, active or not.
	HasUsers(ctx context.Context) (bool, error)
	// Save saves all three, or nothing if there is an error. It returns
	// ErrSetupDone if there is a user by now.
	Save(ctx context.Context, admin *User, app *FirstApp, key *APIKey) error
}

// SetupManager does the first-run setup, for whoever can read the log of this
// server.
type SetupManager struct {
	users *UserService
	store SetupStore
	code  string
	done  atomic.Bool // stays, so that the code never counts again
}

// NewSetupManager returns a manager that wants to see code. Without one it takes
// setup for done, which is for a server that has users when it starts.
func NewSetupManager(users *UserService, store SetupStore, code string) *SetupManager {
	sm := &SetupManager{users: users, store: store, code: code}
	sm.done.Store(code == "")
	return sm
}

// IsSetupRequired reports whether there are no users yet. The command line can
// create one at any time, so it asks the database until there is one.
func (sm *SetupManager) IsSetupRequired(ctx context.Context) (bool, error) {
	if sm.done.Load() {
		return false, nil
	}
	exists, err := sm.store.HasUsers(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to check users: %w", err)
	}
	if exists {
		sm.done.Store(true)
	}
	return !exists, nil
}

// PerformSetup creates the first admin, the first app and an API key for it. Once
// there is a user it returns ErrSetupDone, whatever the request. Before that,
// without the code, it returns ErrSetupCode and looks at nothing else.
func (sm *SetupManager) PerformSetup(ctx context.Context, req *SetupRequest) (*SetupResult, error) {
	required, err := sm.IsSetupRequired(ctx)
	if err != nil {
		return nil, err
	}
	if !required {
		return nil, ErrSetupDone
	}
	if !sameSetupCode(req.SetupCode, sm.code) {
		return nil, ErrSetupCode
	}
	if err := req.validate(); err != nil {
		return nil, err
	}

	// Asks the breach service and hashes the password, so not in the transaction
	admin, err := sm.users.newUser(ctx, req.Email, req.DisplayName, req.Password, RoleAdmin, nil)
	if errors.Is(err, ErrEmailTaken) { // so there is a user by now
		sm.done.Store(true)
		return nil, ErrSetupDone
	}
	if err != nil {
		return nil, err
	}
	app := &FirstApp{ID: uuid.New(), AppID: req.AppID, Name: req.AppName}
	key, fullKey, err := NewAPIKey(admin.ID, app.AppID, "Created at setup", []string{ScopeSignalsWrite})
	if err != nil {
		return nil, err
	}
	err = sm.store.Save(ctx, admin, app, key)
	if err == nil || errors.Is(err, ErrSetupDone) {
		sm.done.Store(true)
	}
	if err != nil {
		return nil, fmt.Errorf("save setup: %w", err)
	}
	return &SetupResult{User: admin, App: app, APIKey: fullKey}, nil
}

// validate checks all but the code, the email address and the password.
func (req *SetupRequest) validate() error {
	switch {
	case req.DisplayName == "":
		return &InputError{"display name is required"}
	case req.InstanceName == "":
		return &InputError{"instance name is required"}
	case req.AppName == "":
		return &InputError{"app name is required"}
	case !ValidAppID(req.AppID):
		return &InputError{"app_id must have 2 to 63 characters, only a-z, 0-9 and hyphens, and not begin with a hyphen"}
	}
	return nil
}
