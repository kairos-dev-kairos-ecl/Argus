package server

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/argusxdr/argus/internal/auth"
)

// apiKeyHeader carries an API key.
const apiKeyHeader = "X-Argus-API-Key"

type accessRule int

const (
	ruleMissing accessRule = iota // the zero Access, so that it cannot be taken for a rule
	rulePublic
	ruleUser
	rulePermission
	ruleAPIKey
	rulePermissionOrAPIKey
	ruleHandler
)

// Access says who may call a route. The zero value is not valid: a route needs one
// of the rules below. Two values are equal if they are the same rule.
type Access struct {
	rule       accessRule
	permission string
	scope      string
}

// Public lets everybody in. Such a route has to be on the list in the test.
func Public() Access { return Access{rule: rulePublic} }

// HandlerAuthenticates lets everybody through to a handler that asks for the
// credentials itself, because the router cannot, as with a WebSocket. Unlike a
// public route it is not meant to be open, so it needs a test of its own that it
// gives nothing away.
func HandlerAuthenticates() Access { return Access{rule: ruleHandler} }

// User lets every signed-in user in.
func User() Access { return Access{rule: ruleUser} }

// Permission lets signed-in users in whose role has the permission.
func Permission(p string) Access { return Access{rule: rulePermission, permission: p} }

// APIKey lets in whoever has an API key with the scope.
func APIKey(scope string) Access { return Access{rule: ruleAPIKey, scope: scope} }

// PermissionOrAPIKey is APIKey for a request with an API key, and Permission for
// every other. A key that is refused is not made up for by a login.
func PermissionOrAPIKey(p, scope string) Access {
	return Access{rule: rulePermissionOrAPIKey, permission: p, scope: scope}
}

func (a Access) String() string {
	switch a.rule {
	case rulePublic:
		return "public"
	case ruleUser:
		return "user"
	case rulePermission:
		return "user with " + a.permission
	case ruleAPIKey:
		return "API key with " + a.scope
	case rulePermissionOrAPIKey:
		return "user with " + a.permission + " or API key with " + a.scope
	case ruleHandler:
		return "checked by the handler"
	default:
		return "no access rule"
	}
}

func (a Access) needsPermission() bool {
	return a.rule == rulePermission || a.rule == rulePermissionOrAPIKey
}

func (a Access) needsScope() bool {
	return a.rule == ruleAPIKey || a.rule == rulePermissionOrAPIKey
}

func (a Access) validate() error {
	if a.rule == ruleMissing {
		return errors.New("has no access rule")
	}
	if a.needsPermission() && auth.PermissionDescriptions[a.permission] == "" {
		return fmt.Errorf("needs a permission that does not exist: %q", a.permission)
	}
	if a.needsScope() && a.scope == "" {
		return errors.New("needs an API key without naming a scope")
	}
	return nil
}

// guard returns h for those whom the rule lets in.
func (a Access) guard(cfg Config, h http.Handler) http.Handler {
	user := func(h http.Handler) http.Handler {
		return auth.RequireAuth(cfg.Tokens, cfg.Sessions, cfg.Log)(h)
	}
	switch a.rule {
	case rulePublic, ruleHandler:
		return h
	case ruleUser:
		return user(h)
	case rulePermission:
		return user(auth.RequirePermission(a.permission)(h))
	case ruleAPIKey:
		return auth.APIKeyMiddleware(cfg.APIKeys, a.scope)(h)
	case rulePermissionOrAPIKey:
		withKey := APIKey(a.scope).guard(cfg, h)
		withLogin := Permission(a.permission).guard(cfg, h)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(r.Header.Values(apiKeyHeader)) > 0 {
				withKey.ServeHTTP(w, r)
				return
			}
			withLogin.ServeHTTP(w, r)
		})
	default: // validate has refused it
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusForbidden, "forbidden")
		})
	}
}
