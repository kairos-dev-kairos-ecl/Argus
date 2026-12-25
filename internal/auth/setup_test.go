package auth

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSetupCode = "ABCDEFGHIJKLMNOPQRSTUVWX23"

// fakeSetupStore is a database with or without users.
type fakeSetupStore struct {
	users bool
	err   error // of Save
	saved int
}

func (s *fakeSetupStore) HasUsers(context.Context) (bool, error) { return s.users, nil }
func (s *fakeSetupStore) Save(context.Context, *User, *FirstApp, *APIKey) error {
	s.saved++
	return s.err
}

func TestNewSetupCode(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		code, err := NewSetupCode()
		require.NoError(t, err)
		// 5 bits a character
		assert.Regexp(t, regexp.MustCompile(`^[A-Z2-7]{26,}$`), code)
		assert.False(t, seen[code])
		seen[code] = true
	}
}

// There is no UserService here, so whatever looks up a user, asks the breach
// service or hashes a password panics.
func TestSetup_WrongCodeStopsEverythingElse(t *testing.T) {
	for _, code := range []string{"", " ", "wrong", testSetupCode[:25], testSetupCode + "A", "A" + testSetupCode[:25],
		"ABCDEFGHIJKLMNOPQRSTUVWX22", testSetupCode + "\x00", strings.Repeat("A", 1<<20)} {
		for _, req := range []SetupRequest{{}, {Email: "a@example.com", DisplayName: "A", Password: "correct horse battery",
			InstanceName: "i", AppName: "a", AppID: "my-app"}} {
			req.SetupCode = code
			store := &fakeSetupStore{}
			_, err := NewSetupManager(nil, store, testSetupCode).PerformSetup(context.Background(), &req)
			assert.ErrorIs(t, err, ErrSetupCode, "%.40q", code)
			assert.Zero(t, store.saved)
		}
	}
}

func TestSetup_CodeCopiedByHand(t *testing.T) {
	for _, code := range []string{testSetupCode, " " + testSetupCode + "\r\n", strings.ToLower(testSetupCode),
		"ABCDEFGHIJKLM\n  NOPQRSTUVWX23", "\u00a0" + testSetupCode} {
		_, err := NewSetupManager(nil, &fakeSetupStore{}, testSetupCode).PerformSetup(context.Background(), &SetupRequest{SetupCode: code})
		var input *InputError
		assert.ErrorAs(t, err, &input, "%q", code) // of the next check
	}
}

func TestSetup_DoneWhateverTheRequest(t *testing.T) {
	ctx := context.Background()
	used := &fakeSetupStore{users: true}
	seen := NewSetupManager(nil, used, testSetupCode)
	for name, sm := range map[string]*SetupManager{
		"users since the start": seen, "users at the start": NewSetupManager(nil, &fakeSetupStore{}, "")} {
		for _, code := range []string{"", "wrong", testSetupCode} {
			_, err := sm.PerformSetup(ctx, &SetupRequest{SetupCode: code})
			assert.Equal(t, ErrSetupDone, err, "%s, %q", name, code)
		}
		required, err := sm.IsSetupRequired(ctx)
		assert.NoError(t, err)
		assert.False(t, required, name)
	}
	// An old code in a log does not come back to life with an emptied table
	used.users = false
	_, err := seen.PerformSetup(ctx, &SetupRequest{SetupCode: testSetupCode})
	assert.Equal(t, ErrSetupDone, err)
}

// oneUser finds this user with any address. Nothing else is called.
type oneUser struct {
	UserStore
	user *User
}

func (s oneUser) GetUserByEmail(context.Context, string) (*User, error) { return s.user, nil }

type notBreached struct{}

func (notBreached) Breached(context.Context, string) bool { return false }

// Another request finished after the first look. The code is then over for good, even
// if the store has no users again.
func TestSetup_FinishedByAnotherMeanwhile(t *testing.T) {
	for name, tc := range map[string]struct {
		user *User
		save error
	}{
		"the address is taken": {user: &User{ID: uuid.New()}},
		"seen when saving":     {save: ErrSetupDone},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := &fakeSetupStore{err: tc.save}
			sm := NewSetupManager(NewUserService(oneUser{user: tc.user}, notBreached{}), store, testSetupCode)
			_, err := sm.PerformSetup(ctx, &SetupRequest{SetupCode: testSetupCode, Email: "a@example.com",
				DisplayName: "A", Password: "correct horse battery", InstanceName: "i", AppName: "a", AppID: "my-app"})
			assert.ErrorIs(t, err, ErrSetupDone)

			required, err := sm.IsSetupRequired(ctx)
			assert.NoError(t, err)
			assert.False(t, required)
			_, err = sm.PerformSetup(ctx, &SetupRequest{SetupCode: "wrong"})
			assert.Equal(t, ErrSetupDone, err)
		})
	}
}
