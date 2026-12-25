package auth

// Permission constants
const (
	// User management permissions
	PermUsersCreate = "users:create"
	PermUsersRead   = "users:read"
	PermUsersUpdate = "users:update"
	PermUsersDelete = "users:delete"

	// Rule management permissions
	PermRulesCreate = "rules:create"
	PermRulesRead   = "rules:read"
	PermRulesUpdate = "rules:update"
	PermRulesDelete = "rules:delete"

	// Alert permissions
	PermAlertsRead        = "alerts:read"
	PermAlertsAcknowledge = "alerts:acknowledge"

	// Configuration permissions
	PermConfigRead   = "config:read"
	PermConfigUpdate = "config:update"

	// Audit log permissions
	PermAuditRead = "audit:read"

	// Signal permissions
	PermSignalsRead  = "signals:read"
	PermQueryExecute = "query:execute"

	// PermAPIKeysCreate is for creating keys. Everybody can list and revoke their own
	PermAPIKeysCreate = "api_keys:create"

	// PermAppsManage is for apps and their keys
	PermAppsManage = "apps:manage"
)

// Role constants
const (
	RoleAdmin   = "admin"
	RoleAnalyst = "analyst"
	RoleViewer  = "viewer"
)

var errInvalidRole = &InputError{"invalid role; must be admin, analyst, or viewer"}

// ValidRole reports whether there is such a role.
func ValidRole(role string) bool {
	_, ok := PermissionMatrix[role]
	return ok
}

// PermissionMatrix defines which roles have which permissions
var PermissionMatrix = map[string][]string{
	RoleAdmin: {
		PermUsersCreate,
		PermUsersRead,
		PermUsersUpdate,
		PermUsersDelete,
		PermRulesCreate,
		PermRulesRead,
		PermRulesUpdate,
		PermRulesDelete,
		PermAlertsRead,
		PermAlertsAcknowledge,
		PermConfigRead,
		PermConfigUpdate,
		PermAuditRead,
		PermSignalsRead,
		PermQueryExecute,
		PermAPIKeysCreate,
		PermAppsManage,
	},
	// Users and the audit log are for admins only
	RoleAnalyst: {
		PermRulesRead,
		PermAlertsRead,
		PermAlertsAcknowledge,
		PermConfigRead,
		PermSignalsRead,
		PermQueryExecute,
		PermAPIKeysCreate,
	},
	RoleViewer: {
		PermRulesRead,
		PermAlertsRead,
		PermConfigRead,
		PermSignalsRead,
	},
}

// PermissionChecker provides permission checking logic
type PermissionChecker struct {
	matrix map[string][]string
}

// NewPermissionChecker creates a new permission checker
func NewPermissionChecker() *PermissionChecker {
	return &PermissionChecker{
		matrix: PermissionMatrix,
	}
}

// HasPermission checks if a role has a specific permission
func (pc *PermissionChecker) HasPermission(role, permission string) bool {
	permissions, exists := pc.matrix[role]
	if !exists {
		return false
	}

	for _, p := range permissions {
		if p == permission {
			return true
		}
	}

	return false
}

// GetPermissionsForRole returns all permissions for a role
func (pc *PermissionChecker) GetPermissionsForRole(role string) []string {
	if permissions, exists := pc.matrix[role]; exists {
		return append([]string{}, permissions...) // Return copy
	}
	return []string{}
}

// PermissionDescriptions provides human-readable descriptions of permissions
var PermissionDescriptions = map[string]string{
	PermUsersCreate: "Create new users",
	PermUsersRead:   "View user information",
	PermUsersUpdate: "Update user roles and settings",
	PermUsersDelete: "Delete or suspend users",

	PermRulesCreate: "Create detection rules",
	PermRulesRead:   "View detection rules",
	PermRulesUpdate: "Update detection rules",
	PermRulesDelete: "Delete detection rules",

	PermAlertsRead:        "View alerts and detections",
	PermAlertsAcknowledge: "Acknowledge and suppress alerts",

	PermConfigRead:   "View system configuration",
	PermConfigUpdate: "Modify system configuration",

	PermAuditRead: "View audit logs",

	PermSignalsRead:  "View signals",
	PermQueryExecute: "Run SQL queries on signals",

	PermAPIKeysCreate: "Create API keys",
	PermAppsManage:    "Manage apps and their API keys",
}

// GetPermissionDescription returns a human-readable description for a permission
func GetPermissionDescription(permission string) string {
	if desc, exists := PermissionDescriptions[permission]; exists {
		return desc
	}
	return "Unknown permission"
}

// RoleHierarchy defines role inheritance (higher level includes lower level capabilities)
// In some systems, admin > analyst > viewer
// For Argus, roles are orthogonal (admin != analyst + viewer)
// But we can still define which roles can manage which roles
var RoleManagementMatrix = map[string][]string{
	RoleAdmin:   {RoleAdmin, RoleAnalyst, RoleViewer},
	RoleAnalyst: {},
	RoleViewer:  {},
}

// CanManageRole checks if one role can manage another role
func CanManageRole(managerRole, targetRole string) bool {
	manageable, exists := RoleManagementMatrix[managerRole]
	if !exists {
		return false
	}

	for _, role := range manageable {
		if role == targetRole {
			return true
		}
	}

	return false
}
