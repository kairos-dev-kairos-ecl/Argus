package server

import (
	"net/http"
	"slices"
	"strings"

	"go.uber.org/zap"
)

// viteOrigins are where the Vite development server serves the dashboard.
var viteOrigins = []string{"http://localhost:5173", "http://127.0.0.1:5173"}

// TrustedOrigins returns the origins, besides the address of the request itself,
// whose pages may use the server: that of PublicURL, and with Dev those of the Vite
// development server.
func (cfg Config) TrustedOrigins() []string {
	var origins []string
	if cfg.PublicURL != "" { // a proxy may pass on another Host
		origins = append(origins, cfg.PublicURL)
	}
	if cfg.Dev {
		origins = append(origins, viteOrigins...)
	}
	return origins
}

// headers sets the headers that every answer has. A handler can replace them.
func (cfg Config) headers(next http.Handler) http.Handler {
	https := strings.HasPrefix(cfg.PublicURL, "https://")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'")
		if https {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// crossOriginProtection refuses what a page of another site sends, except for GET
// and HEAD, which change nothing. Programs other than browsers do not name a site
// and are not affected.
func (cfg Config) crossOriginProtection() (func(http.Handler) http.Handler, error) {
	protection := http.NewCrossOriginProtection()
	for _, origin := range cfg.TrustedOrigins() {
		if err := protection.AddTrustedOrigin(origin); err != nil {
			return nil, err
		}
	}
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg.Log.Debug("refused a request from another site",
			zap.String("origin", r.Header.Get("Origin")), zap.String("path", r.URL.Path))
		writeError(w, http.StatusForbidden, "cross-origin request refused")
	}))
	return protection.Handler, nil
}

// viteCORS lets pages from the Vite development server call this one directly.
func viteCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		w.Header().Add("Vary", "Origin")
		if !slices.Contains(viteOrigins, origin) {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS, PATCH")
		h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Requested-With, X-CSRF-Token")
		h.Set("Access-Control-Allow-Credentials", "true")
		h.Set("Access-Control-Max-Age", "3600")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
