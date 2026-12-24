package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// SetupRequest represents the first-run setup request payload
type SetupRequest struct {
	Email        string `json:"email"`
	DisplayName  string `json:"display_name"`
	Password     string `json:"password"`
	InstanceName string `json:"instance_name"`
	Timezone     string `json:"timezone"`
	AppName      string `json:"app_name"`
}

// SetupResponse represents the setup completion response
type SetupResponse struct {
	User    *User                  `json:"user"`
	App     map[string]interface{} `json:"app"`
	APIKey  string                 `json:"api_key"`
	Message string                 `json:"message"`
}

// SetupManager handles first-run setup
type SetupManager struct {
	userService *UserService
	userStore   UserStore
	appStore    interface{} // Would be AppStore
	logger      interface{} // zap.Logger
}

// NewSetupManager creates a new setup manager
func NewSetupManager(userService *UserService, userStore UserStore) *SetupManager {
	return &SetupManager{
		userService: userService,
		userStore:   userStore,
	}
}

// IsSetupRequired checks if setup is needed (no users exist yet)
func (sm *SetupManager) IsSetupRequired(ctx context.Context) (bool, error) {
	// Try to get any user
	users, err := sm.userStore.ListUsers(ctx, map[string]interface{}{})
	if err != nil {
		return false, fmt.Errorf("failed to check users: %w", err)
	}

	return len(users) == 0, nil
}

// PerformSetup creates the initial admin user and app
func (sm *SetupManager) PerformSetup(ctx context.Context, req *SetupRequest) (*SetupResponse, error) {
	// Verify setup is still required
	required, err := sm.IsSetupRequired(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to check setup status: %w", err)
	}
	if !required {
		return nil, &InputError{"setup already completed"}
	}

	// Validate input
	if err := sm.ValidateSetupRequest(req); err != nil {
		return nil, err
	}

	// Create admin user
	adminUser, err := sm.userService.CreateUser(ctx, req.Email, req.DisplayName, req.Password, RoleAdmin, nil)
	if err != nil {
		return nil, err
	}

	// Generate API key for first app
	apiKey := sm.GenerateAPIKey()
	apiKeyHash := sm.HashAPIKey(apiKey)

	// Create first app (simplified - actual app creation would involve app store)
	app := map[string]interface{}{
		"id":           uuid.New().String(),
		"name":         req.AppName,
		"api_key_hash": apiKeyHash,
		"created_at":   time.Now().Format(time.RFC3339),
	}

	// Log setup completion
	// sm.logger.Info("setup completed", zap.String("email", req.Email))

	return &SetupResponse{
		User:    adminUser,
		App:     app,
		APIKey:  apiKey,
		Message: "Setup completed. Welcome to Argus XDR!",
	}, nil
}

// ValidateSetupRequest validates the setup request but for the password, which is
// checked when the user is created.
func (sm *SetupManager) ValidateSetupRequest(req *SetupRequest) error {
	if req == nil {
		return &InputError{"request cannot be nil"}
	}

	if req.Email == "" {
		return &InputError{"email is required"}
	}

	if req.DisplayName == "" {
		return &InputError{"display name is required"}
	}

	if req.InstanceName == "" {
		return &InputError{"instance name is required"}
	}

	if req.AppName == "" {
		return &InputError{"app name is required"}
	}

	return nil
}

// GenerateAPIKey creates a new API key
func (sm *SetupManager) GenerateAPIKey() string {
	return uuid.New().String()
}

// HashAPIKey creates a hash of an API key for storage
func (sm *SetupManager) HashAPIKey(apiKey string) string {
	hash := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(hash[:])
}

// SetupMiddleware redirects to setup if required
func SetupMiddleware(setupManager *SetupManager) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Check if path is exempted
			exemptedPaths := map[string]bool{
				"/":                    true,
				"/setup":               true,
				"/api/v1/setup":        true,
				"/api/v1/setup/status": true,
				"/login":               true,
			}

			if exemptedPaths[r.URL.Path] {
				next.ServeHTTP(w, r)
				return
			}

			// Check if setup is required
			required, err := setupManager.IsSetupRequired(r.Context())
			if err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}

			if required {
				// Redirect to setup
				http.Redirect(w, r, "/setup", http.StatusSeeOther)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
