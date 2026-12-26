// Package server puts the HTTP server together: who may call each route, what goes
// before all of them, health checks and metrics.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"go.uber.org/zap"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/httpx"
)

// Config is what a Router needs. The first three are required.
type Config struct {
	Tokens   *auth.TokenManager
	Sessions auth.SessionValidator
	APIKeys  auth.ApiKeyStore

	TrustedProxies []string // as httpx.ParseTrustedProxies returns them
	PublicURL      string   // as httpx.ParsePublicURL returns it
	Dev            bool     // allows requests from the Vite development server
	Log            *zap.Logger
}

// Route is a route and who may call it.
type Route struct {
	Method  string
	Pattern string // as chi has them, such as /api/v1/rules/{id}
	Access  Access
	handler http.Handler
}

// Router collects the routes of the server. Every route has an Access, and the only
// way to the handlers is through it.
type Router struct {
	cfg    Config
	routes []Route
}

// New returns a Router without routes.
func New(cfg Config) *Router {
	if cfg.Log == nil {
		cfg.Log = zap.NewNop()
	}
	return &Router{cfg: cfg}
}

// Fallback is the pattern for every path that has no route and is not meant for
// programs: see isPage. A route with it does not hide that a path has other methods.
const Fallback = "/*"

// notPages are the first parts of paths that programs use. A wrong path there gets
// an error that a program understands, even if there is a Fallback.
var notPages = []string{"api", "v1", "health", "metrics", "debug"}

// isPage reports whether somebody with a browser may have asked for the path.
func isPage(path string) bool {
	parts := strings.Split(strings.TrimLeft(path, "/"), "/")
	return !slices.Contains(notPages, strings.ToLower(parts[0])) &&
		!slices.Contains(parts, ".") && !slices.Contains(parts, "..") // browsers resolve these
}

// Handle adds a route. Build reports what is wrong with it.
func (rt *Router) Handle(method, pattern string, a Access, h http.Handler) {
	rt.routes = append(rt.routes, Route{Method: method, Pattern: pattern, Access: a, handler: h})
}

// Routes returns the routes in the order they were added.
func (rt *Router) Routes() []Route { return slices.Clone(rt.routes) }

var (
	methods = []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
	param   = regexp.MustCompile(`\{[^}]*\}`)
)

func (r Route) validate() error {
	if err := r.Access.validate(); err != nil {
		return err
	}
	if !slices.Contains(methods, r.Method) {
		return errors.New("has an unknown method")
	}
	if !strings.HasPrefix(r.Pattern, "/") {
		return errors.New("does not begin with a slash")
	}
	if r.handler == nil {
		return errors.New("has no handler")
	}
	return nil
}

// Build returns the handler of the server, or an error if a route lacks something or
// there is nothing to check logins and keys with.
func (rt *Router) Build() (http.Handler, error) {
	if rt.cfg.Tokens == nil || rt.cfg.Sessions == nil || rt.cfg.APIKeys == nil {
		return nil, errors.New("router: Tokens, Sessions and APIKeys are required")
	}
	crossOrigin, err := rt.cfg.crossOriginProtection()
	if err != nil {
		return nil, fmt.Errorf("router: %w", err)
	}

	mux := chi.NewRouter()
	mux.Use(rt.cfg.headers)
	mux.Use(middleware.RequestID)
	mux.Use(httpx.ClientIP(rt.cfg.TrustedProxies))
	mux.Use(httpx.WarnProxies(rt.cfg.TrustedProxies, rt.cfg.Log))
	mux.Use(middleware.Recoverer)
	if rt.cfg.Dev {
		mux.Use(viteCORS)
	}
	// Before everything that belongs to a route, such as rate limits: another site
	// must not use up what its visitors are allowed
	mux.Use(crossOrigin)
	fallback := map[string]http.Handler{} // by method
	mux.NotFound(func(w http.ResponseWriter, r *http.Request) {
		if h := fallback[r.Method]; h != nil && isPage(r.URL.Path) {
			h.ServeHTTP(w, r)
			return
		}
		writeError(w, http.StatusNotFound, "not found")
	})
	mux.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if r.URL.RawPath != "" { // as chi does
			path = r.URL.RawPath
		}
		for _, method := range methods {
			if mux.Match(chi.NewRouteContext(), method, path) {
				w.Header().Add("Allow", method)
			}
		}
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	})

	var problems []error
	seen := map[string]bool{}
	for _, r := range rt.routes {
		// chi would let the later of two equal routes win
		key := r.Method + " " + param.ReplaceAllString(r.Pattern, "{}")
		err := r.validate()
		if err == nil && seen[key] {
			err = errors.New("is there twice")
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("route %s %s %w", r.Method, r.Pattern, err))
			continue
		}
		seen[key] = true
		h := r.Access.guard(rt.cfg, r.handler)
		if r.Pattern == Fallback {
			// For chi, /* would also match paths that only have another method
			fallback[r.Method] = h
			continue
		}
		mux.Method(r.Method, r.Pattern, h)
	}
	if err := errors.Join(problems...); err != nil {
		return nil, err
	}
	return mux, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
