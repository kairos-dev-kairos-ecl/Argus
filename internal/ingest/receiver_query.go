package ingest

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	v1 "github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/detection/engine"
	"github.com/argusxdr/argus/internal/httpx"
	"github.com/argusxdr/argus/internal/metrics"
	"github.com/argusxdr/argus/internal/resilience"
	"github.com/argusxdr/argus/internal/server"
	"github.com/argusxdr/argus/internal/storage"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// SDK authentication contract:
//
// Clients MUST send their API key via the X-Argus-API-Key header (not Authorization: Bearer).
// Bearer tokens are reserved for user JWTs issued by /api/v1/auth/login.
//
// Scope Requirements:
//   - POST /v1/signals requires scope "signals:write"
//   - GET /v1/signals and /v1/schema/signals require scope "signals:read", or a
//     user's access token
//
// A key is for one app. Signals that name another are refused with 403, and signals
// that name none get the app of the key. A key that may read sees its app only.
//
// Rate Limiting:
//   - POST /v1/signals is rate-limited per API key
//   - Token bucket: burst=100 requests, rate=10,000 requests/second
//   - Excess requests receive HTTP 429 with Retry-After: 1 header
//
// Example:
//   curl -X POST \
//     -H "X-Argus-API-Key: argus_sk_..." \
//     -H "Content-Type: application/json" \
//     http://localhost:8080/v1/signals \
//     -d '{"layer": "L5_OUTPUT_DECODING", ...}'

// QueryHandler implements the query API (GET /v1/signals).
// STORE-06 requirement: cursor-based pagination for ClickHouse signal queries.
type QueryHandler struct {
	ch         *storage.ClickHouse
	querySlots querySlots
	query      queryRunner // may be nil — POST /api/v1/query disabled
	// queryRunning tells whether ClickHouse still runs a query that Argus gave up on
	queryRunning func(ctx context.Context, queryID string) (bool, error)
	metrics      *metrics.HTTP
	log          *zap.Logger
	store        *engine.RuleStore  // may be nil if detection engine not wired
	alertRouter  *AlertRouter       // may be nil — alert pipeline disabled
	authService  *AuthService       // may be nil — auth disabled
	pool         *auth.LimitedPool  // may be nil — PostgreSQL not configured
	rl           resilience.Limiter // never nil
	cookies      httpx.CookiePolicy
}

// NewQueryHandler creates a new QueryHandler.
func NewQueryHandler(ch *storage.ClickHouse, httpMetrics *metrics.HTTP, log *zap.Logger) *QueryHandler {
	if log == nil {
		log = zap.NewNop()
	}
	if httpMetrics == nil {
		httpMetrics = &metrics.HTTP{}
	}
	return &QueryHandler{
		ch:           ch,
		queryRunning: ch.QueryRunning,
		querySlots:   querySlots{all: make(chan struct{}, maxConcurrentQueries)},
		metrics:      httpMetrics,
		log:          log,
		rl:           resilience.NewMemoryLimiter(),
	}
}

// SetRuleStore wires the in-memory rule store for rule management handlers.
func (h *QueryHandler) SetRuleStore(s *engine.RuleStore) {
	h.store = s
}

// SetAlertRouter wires the alert router for alert/incident management.
func (h *QueryHandler) SetAlertRouter(r *AlertRouter) {
	h.alertRouter = r
}

// SetAuthService wires the auth subsystem into the query handler.
func (h *QueryHandler) SetAuthService(svc *AuthService) {
	h.authService = svc
}

// SetPool wires the PostgreSQL pool for rules and apps CRUD handlers.
func (h *QueryHandler) SetPool(p *pgxpool.Pool) { h.pool = auth.Limited(p) }

// SetRateLimiter replaces the limiter that counts in this process only. Like
// SetCookies, call it before RegisterRoutes.
func (h *QueryHandler) SetRateLimiter(rl resilience.Limiter) {
	h.rl = rl
}

// SetCookies sets how cookies are made. Without it they are for plain http.
func (h *QueryHandler) SetCookies(p httpx.CookiePolicy) { h.cookies = p }

// limitClient limits the requests of one client per minute, counting each name
// separately.
func (h *QueryHandler) limitClient(name string, limit int) func(http.Handler) http.Handler {
	return resilience.Limit(h.rl, func(r *http.Request) string {
		return "rl:" + name + ":" + httpx.ClientKey(r)
	}, limit, time.Minute)
}

// authAvailable returns true if the auth service is configured.
func (h *QueryHandler) authAvailable() bool {
	return h.authService != nil
}

// RegisterRoutes adds the routes of the query API, each with who may call it.
func (h *QueryHandler) RegisterRoutes(rt *server.Router) {
	type middleware = func(http.Handler) http.Handler
	// What is named first runs first, and all of it after the access check
	handle := func(method, pattern string, access server.Access, handler http.HandlerFunc, before ...middleware) {
		var next http.Handler = handler
		for _, m := range slices.Backward(before) {
			next = m(next)
		}
		if hasSmallBody(pattern) {
			next = limitBody(next)
		}
		rt.Handle(method, pattern, access, next)
	}
	// limitUser is limitClient for users
	limitUser := func(name string, limit int) middleware {
		return resilience.Limit(h.rl, func(r *http.Request) string {
			if uid, ok := auth.UserIDFromContext(r.Context()); ok {
				return "rl:" + name + ":" + uid.String()
			}
			return ""
		}, limit, time.Minute)
	}
	public, user, permission := server.Public(), server.User(), server.Permission

	// Signals
	signalsRead := server.PermissionOrAPIKey(auth.PermSignalsRead, "signals:read")
	handle("GET", "/v1/signals", signalsRead, h.handleGetSignals)
	handle("GET", "/v1/schema/signals", signalsRead, h.HandleGetSignalSchema)
	handle("GET", "/api/v1/layers/status", permission(auth.PermSignalsRead), h.handleGetLayerStatus)
	handle("GET", "/api/v1/traces/{traceId}", permission(auth.PermSignalsRead), h.handleGetTrace)

	// Fixed queries for the topology view, and SQL written by users
	handle("GET", "/api/v1/overview", permission(auth.PermSignalsRead), h.handleGetOverview, limitUser("overview", 60))
	handle("POST", "/api/v1/query", permission(auth.PermQueryExecute), h.handlePostQuery, limitUser("query", 60))

	// First run and invites
	handle("GET", "/api/v1/setup/status", public, h.handleSetupStatus)
	handle("GET", "/api/v1/invite/{token}", public, h.handleInviteGet)
	handle("POST", "/api/v1/invite/{token}/accept", public, h.handleInviteAccept, h.limitClient("invite", 5))

	// Rules
	handle("GET", "/api/v1/rules", permission(auth.PermRulesRead), h.handleListRules)
	handle("POST", "/api/v1/rules", permission(auth.PermRulesCreate), h.handleCreateRule)
	handle("GET", "/api/v1/rules/{id}", permission(auth.PermRulesRead), h.handleGetRule)
	handle("PUT", "/api/v1/rules/{id}", permission(auth.PermRulesUpdate), h.handleUpdateRule)
	handle("DELETE", "/api/v1/rules/{id}", permission(auth.PermRulesDelete), h.handleDeleteRule)
	handle("POST", "/api/v1/rules/validate", permission(auth.PermRulesRead), h.handleValidateRule)
	handle("POST", "/api/v1/rules/test", permission(auth.PermRulesRead), h.handleTestRule)

	// Alerts and incidents
	handle("GET", "/api/v1/alerts", permission(auth.PermAlertsRead), h.handleListAlerts)
	handle("GET", "/api/v1/alerts/{id}", permission(auth.PermAlertsRead), h.handleGetAlert)
	handle("POST", "/api/v1/alerts/{id}/acknowledge", permission(auth.PermAlertsAcknowledge), h.handleAcknowledgeAlert)
	handle("GET", "/api/v1/incidents", permission(auth.PermAlertsRead), h.handleListIncidents)
	handle("GET", "/api/v1/incidents/{id}", permission(auth.PermAlertsRead), h.handleGetIncident)
	handle("POST", "/api/v1/incidents/{id}/acknowledge", permission(auth.PermAlertsAcknowledge), h.handleAcknowledgeIncident)
	handle("POST", "/api/v1/incidents/{id}/resolve", permission(auth.PermAlertsAcknowledge), h.handleResolveIncident)

	// Logins. All but refresh repeat the CSRF cookie in a header
	csrf := auth.CSRFMiddleware(h.cookies)
	handle("GET", "/api/v1/auth/csrf-token", public, h.handleCSRFToken, csrf)
	handle("POST", "/api/v1/auth/login", public, h.handleLogin, csrf, h.limitClient("login", 5))
	handle("POST", "/api/v1/auth/mfa/challenge", public, h.handleMFAChallenge, csrf, h.limitClient("challenge", 5))
	handle("POST", "/api/v1/auth/setup", public, h.handleSetup, csrf, h.limitClient("setup", 5))
	// Limited by address, not by cookie: a client can send another cookie each time
	handle("POST", "/api/v1/auth/refresh", public, h.handleRefreshToken, h.limitClient("refresh", 30))
	// The refresh cookie is enough, as the access token may have expired
	handle("POST", "/api/v1/auth/logout", public, h.handleLogout, csrf, h.limitClient("logout", 60))

	// One's own account
	handle("POST", "/api/v1/auth/password", user, h.handleChangePassword, csrf)
	handle("POST", "/api/v1/auth/mfa/enroll", user, h.handleMFAEnroll, csrf)
	handle("POST", "/api/v1/auth/mfa/verify", user, h.handleMFAVerify, csrf)
	handle("POST", "/api/v1/auth/mfa/disable", user, h.handleMFADisable, csrf)
	handle("GET", "/api/v1/auth/sessions", user, h.handleListSessions, csrf)
	handle("DELETE", "/api/v1/auth/sessions", user, h.handleRevokeOtherSessions, csrf)
	handle("DELETE", "/api/v1/auth/sessions/{id}", user, h.handleRevokeSession, csrf)

	// API keys. The handlers look at whose key it is
	handle("GET", "/api/v1/api-keys", user, h.handleListAPIKeys)
	handle("POST", "/api/v1/api-keys", permission(auth.PermAPIKeysCreate), h.handleCreateAPIKey)
	handle("DELETE", "/api/v1/api-keys/{id}", user, h.handleRevokeAPIKey)

	// Administration
	handle("GET", "/api/v1/users", permission(auth.PermUsersRead), h.handleListUsers)
	handle("POST", "/api/v1/users", permission(auth.PermUsersCreate), h.handleCreateUser)
	handle("POST", "/api/v1/users/invite", permission(auth.PermUsersCreate), h.handleInviteCreate)
	handle("PATCH", "/api/v1/users/{id}", permission(auth.PermUsersUpdate), h.handleUpdateUser)
	handle("DELETE", "/api/v1/users/{id}", permission(auth.PermUsersDelete), h.handleDeleteUser)
	handle("GET", "/api/v1/apps", permission(auth.PermAppsManage), h.handleListApps)
	handle("POST", "/api/v1/apps", permission(auth.PermAppsManage), h.handleCreateApp)
	handle("GET", "/api/v1/apps/{id}/key", permission(auth.PermAppsManage), h.handleGetAppKey)
	handle("POST", "/api/v1/apps/{id}/key/rotate", permission(auth.PermAppsManage), h.handleRotateAppKey)
	handle("GET", "/api/v1/audit", permission(auth.PermAuditRead), h.handleListAuditLog)
}

// QueryResponse is the JSON response for GET /v1/signals.
type QueryResponse struct {
	Signals    []*v1.ArgusSignal `json:"signals"`
	NextCursor string            `json:"next_cursor,omitempty"`
	TotalHint  int64             `json:"total_hint"`
}

// ErrorResponse is a JSON error response.
type ErrorResponse struct {
	Error string `json:"error"`
}

// signalCursor is the place of a signal in the order of GET /v1/signals. Signals can
// share a time, and even an ID. The table keeps one signal for each app, layer and
// time, so that these together tell all of them apart.
type signalCursor struct {
	Time  *int64 `json:"time"` // in nanoseconds since 1970, as in the table
	ID    string `json:"id"`
	App   string `json:"app"`
	Layer int32  `json:"layer"`
}

func cursorAfter(sig *v1.ArgusSignal) string {
	nanos := unixNano(sig.GetTimestamp().AsTime())
	data, _ := json.Marshal(signalCursor{&nanos, sig.GetSignalId(), sig.GetSource().GetAppId(), int32(sig.GetLayer())})
	return base64.StdEncoding.EncodeToString(data)
}

func parseSignalCursor(s string) (*signalCursor, error) {
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	var c signalCursor
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, err
	}
	if c.Time == nil {
		return nil, errors.New("cursor without a time")
	}
	return &c, nil
}

// handleGetSignals handles GET /v1/signals with cursor pagination.
//
// Query parameters:
//
//	app_id      string    optional  Filter by app_id. Ignored with an API key, which
//	                                sees the signals of its own app and no others
//	layer       int       optional  Layer enum (1-10)
//	category    string    optional  Exact category match
//	severity    int       optional  Minimum severity (1-5)
//	start       RFC3339   optional  Timestamp >= start
//	end         RFC3339   optional  Timestamp <= end
//	cursor      string    optional  Pagination cursor (base64-encoded)
//	limit       int       optional  Page size (default 100, max 1000)
//
// The cursor is opaque to the client: it says after which signal the next page
// starts. See signalCursor.
func (h *QueryHandler) handleGetSignals(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	startTime := time.Now()

	// P3: Graceful degradation — return 503 if ClickHouse is unavailable
	if h.ch == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "storage unavailable"})
		return
	}

	// Parse query parameters
	// app_id is optional; without it users get the signals of all apps
	appID := r.URL.Query().Get("app_id")
	if key, ok := auth.APIKeyFromContext(ctx); ok {
		// A key is for one app, whatever the request asks for
		if appID = key.AppID; appID == "" {
			jsonError(w, "forbidden", http.StatusForbidden)
			return
		}
	}

	// Layer: optional, 0 means no filter
	var layer int32 = 0
	if layerStr := r.URL.Query().Get("layer"); layerStr != "" {
		l, err := strconv.ParseInt(layerStr, 10, 32)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(ErrorResponse{Error: "invalid layer"})
			return
		}
		layer = int32(l)
	}

	// Category: optional
	category := r.URL.Query().Get("category")

	// Severity: optional, 0 means no minimum
	var severity int32 = 0
	if sevStr := r.URL.Query().Get("severity"); sevStr != "" {
		s, err := strconv.ParseInt(sevStr, 10, 32)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(ErrorResponse{Error: "invalid severity"})
			return
		}
		severity = int32(s)
	}

	// Timestamp range: optional
	var startTs, endTs *time.Time
	if startStr := r.URL.Query().Get("start"); startStr != "" {
		st, err := time.Parse(time.RFC3339Nano, startStr)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(ErrorResponse{Error: "invalid start timestamp"})
			return
		}
		startTs = &st
	}

	if endStr := r.URL.Query().Get("end"); endStr != "" {
		et, err := time.Parse(time.RFC3339Nano, endStr)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(ErrorResponse{Error: "invalid end timestamp"})
			return
		}
		endTs = &et
	}

	// Limit: optional, default 100, max 1000
	limit := int64(100)
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		l, err := strconv.ParseInt(limitStr, 10, 64)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(ErrorResponse{Error: "invalid limit"})
			return
		}
		if l < 1 {
			l = 1
		}
		if l > 1000 {
			l = 1000
		}
		limit = l
	}

	// Cursor: optional
	var after *signalCursor
	if cursorStr := r.URL.Query().Get("cursor"); cursorStr != "" {
		var err error
		if after, err = parseSignalCursor(cursorStr); err != nil {
			jsonError(w, "invalid cursor", http.StatusBadRequest)
			return
		}
	}

	// Build ClickHouse query with named parameters to prevent SQL injection
	query, queryArgs := buildSignalQuery(appID, layer, category, severity, startTs, endTs, after, limit+1)
	h.log.Debug("executing query", zap.String("query", query))

	// Execute query
	rows, err := h.ch.Conn().Query(ctx, query, queryArgs...)
	if err != nil {
		h.log.Error("query failed", zap.Error(err))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "query failed"})
		return
	}
	defer rows.Close()

	// Unmarshal rows into ArgusSignal structs
	signals := []*v1.ArgusSignal{}
	found := int64(0)
	for rows.Next() {
		found++
		sig, err := scanSignalRow(rows)
		if err != nil {
			h.log.Error("failed to scan signal row", zap.Error(err))
			continue
		}
		signals = append(signals, sig)
	}

	if err := rows.Err(); err != nil {
		h.log.Error("row iteration failed", zap.Error(err))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "query failed"})
		return
	}

	// One more than the limit was asked for, to see if there is a next page
	var nextCursor string
	if found > limit && len(signals) > 0 {
		signals = signals[:min(int64(len(signals)), limit)]
		nextCursor = cursorAfter(signals[len(signals)-1])
	}

	h.writeJSON(w, http.StatusOK, QueryResponse{
		Signals:    signals,
		NextCursor: nextCursor,
		TotalHint:  int64(len(signals)),
	})

	duration := time.Since(startTime).Seconds()
	h.log.Debug("query completed", zap.Float64("duration_seconds", duration), zap.Int("signals", len(signals)))
}

// SchemaColumn represents a single column in the schema
type SchemaColumn struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Nullable bool   `json:"nullable"`
}

// SchemaResponse is the JSON response for GET /api/v1/schema/signals
type SchemaResponse struct {
	Columns []SchemaColumn `json:"columns"`
}

// HandleGetSignalSchema handles GET /v1/schema/signals and returns the signal table schema.
func (h *QueryHandler) HandleGetSignalSchema(w http.ResponseWriter, r *http.Request) {
	schema := SchemaResponse{
		Columns: []SchemaColumn{
			// Identity
			{Name: "signal_id", Type: "String", Nullable: false},
			{Name: "trace_id", Type: "String", Nullable: false},
			{Name: "span_id", Type: "String", Nullable: false},
			{Name: "parent_span_id", Type: "String", Nullable: true},

			// Classification
			{Name: "layer", Type: "UInt8", Nullable: false},
			{Name: "category", Type: "String", Nullable: false},
			{Name: "severity", Type: "UInt8", Nullable: false},

			// Temporal
			{Name: "timestamp", Type: "DateTime64(9)", Nullable: false},
			{Name: "duration_ms", Type: "Float64", Nullable: true},
			{Name: "ingested_at", Type: "DateTime64(3)", Nullable: false},

			// Source/App
			{Name: "app_id", Type: "String", Nullable: false},
			{Name: "app_version", Type: "String", Nullable: false},
			{Name: "sdk_version", Type: "String", Nullable: false},
			{Name: "environment", Type: "String", Nullable: true},
			{Name: "host_id", Type: "String", Nullable: true},

			// Provider
			{Name: "provider_name", Type: "String", Nullable: true},
			{Name: "provider_model", Type: "String", Nullable: true},

			// Relationships
			{Name: "related_signals", Type: "Array(String)", Nullable: true},
			{Name: "incident_id", Type: "String", Nullable: true},
			{Name: "session_id", Type: "String", Nullable: true},
			{Name: "conversation_id", Type: "String", Nullable: true},
			{Name: "user_id", Type: "String", Nullable: true},

			// Data governance
			{Name: "data_classification", Type: "UInt8", Nullable: false},
			{Name: "retention_policy", Type: "String", Nullable: false},
			{Name: "pii_detected", Type: "UInt8", Nullable: false},

			// Layer contexts (L1-L10)
			{Name: "ctx_l1_cpu_percent", Type: "Float32", Nullable: true},
			{Name: "ctx_l1_memory_used_mb", Type: "Float32", Nullable: true},
			{Name: "ctx_l1_gpu_utilization_pct", Type: "Float32", Nullable: true},
			{Name: "ctx_l2_model_id", Type: "String", Nullable: true},
			{Name: "ctx_l2_model_hash", Type: "String", Nullable: true},
			{Name: "ctx_l2_quantization", Type: "String", Nullable: true},
			{Name: "ctx_l3_input_token_count", Type: "Int64", Nullable: true},
			{Name: "ctx_l3_output_token_count", Type: "Int64", Nullable: true},
			{Name: "ctx_l3_truncated", Type: "UInt8", Nullable: true},
			{Name: "ctx_l4_attention_entropy", Type: "Float32", Nullable: true},
			{Name: "ctx_l4_kv_cache_hit_rate", Type: "Float32", Nullable: true},
			{Name: "ctx_l5_mean_logprob", Type: "Float32", Nullable: true},
			{Name: "ctx_l5_top_logprob", Type: "Float32", Nullable: true},
			{Name: "ctx_l5_finish_reason", Type: "String", Nullable: true},
			{Name: "ctx_l6_safety_score", Type: "Float32", Nullable: true},
			{Name: "ctx_l6_policy_violated", Type: "String", Nullable: true},
			{Name: "ctx_l6_action_taken", Type: "String", Nullable: true},
			{Name: "ctx_l7_query_text", Type: "String", Nullable: true},
			{Name: "ctx_l7_retrieved_count", Type: "Int64", Nullable: true},
			{Name: "ctx_l7_top_score", Type: "Float32", Nullable: true},
			{Name: "ctx_l7_collection_name", Type: "String", Nullable: true},
			{Name: "ctx_l8_tool_name", Type: "String", Nullable: true},
			{Name: "ctx_l8_tool_input_hash", Type: "String", Nullable: true},
			{Name: "ctx_l8_agent_step", Type: "Int64", Nullable: true},
			{Name: "ctx_l9_method", Type: "String", Nullable: true},
			{Name: "ctx_l9_path", Type: "String", Nullable: true},
			{Name: "ctx_l9_status_code", Type: "String", Nullable: true},
			{Name: "ctx_l9_latency_ms", Type: "Float32", Nullable: true},
			{Name: "ctx_l10_event_type", Type: "String", Nullable: true},
			{Name: "ctx_l10_component", Type: "String", Nullable: true},

			// Enrichment
			{Name: "enrich_baseline_deviation", Type: "Float32", Nullable: true},
			{Name: "enrich_geoip_country", Type: "String", Nullable: true},
			{Name: "enrich_geoip_city", Type: "String", Nullable: true},
			{Name: "enrich_threat_intel_hit", Type: "Int64", Nullable: true},
		},
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(schema)
}

// LayerStatusResponse is the JSON response for GET /api/v1/layers/status.
type LayerStatusResponse struct {
	Layers []LayerStatus `json:"layers"`
}

// LayerStatus represents the health/activity status of one L1-L10 layer.
type LayerStatus struct {
	Layer          string  `json:"layer"`
	Status         string  `json:"status"`
	LastSignalTime *string `json:"last_signal_time"`
	SignalCount5m  int64   `json:"signal_count_5min"`
	ErrorMessage   string  `json:"error_message,omitempty"`
}

var layerEnumStrings = map[int32]string{
	1: "L1_HARDWARE", 2: "L2_MODEL_WEIGHTS", 3: "L3_TOKENIZER",
	4: "L4_TRANSFORMER", 5: "L5_OUTPUT_DECODING", 6: "L6_SAFETY",
	7: "L7_RAG_RETRIEVAL", 8: "L8_AGENTS", 9: "L9_API_GATEWAY",
	10: "L10_APPLICATION",
}

// handleGetLayerStatus handles GET /api/v1/layers/status.
// Returns signal activity per layer for the past 5 minutes.
func (h *QueryHandler) handleGetLayerStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// P3: degraded mode
	if h.ch == nil {
		resp := LayerStatusResponse{Layers: make([]LayerStatus, 0, 10)}
		for i := int32(1); i <= 10; i++ {
			resp.Layers = append(resp.Layers, LayerStatus{Layer: layerEnumStrings[i], Status: "gray"})
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(resp)
		return
	}

	ctx := r.Context()
	query := `
		SELECT layer, count() AS cnt, max(timestamp) AS last_seen
		FROM signals
		WHERE timestamp >= now() - INTERVAL 5 MINUTE
		GROUP BY layer
		ORDER BY layer`

	rows, err := h.ch.Conn().Query(ctx, query)
	if err != nil {
		h.log.Warn("layer status query failed", zap.Error(err))
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "storage query failed"})
		return
	}
	defer rows.Close()

	counts := map[int32]int64{}
	lastSeen := map[int32]string{}
	for rows.Next() {
		var layer uint8
		var cnt int64
		var ls time.Time
		if err := rows.Scan(&layer, &cnt, &ls); err == nil {
			counts[int32(layer)] = cnt
			lastSeen[int32(layer)] = ls.UTC().Format(time.RFC3339)
		}
	}
	if err := rows.Err(); err != nil {
		h.log.Warn("layer status row iteration failed", zap.Error(err))
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "storage query failed"})
		return
	}

	resp := LayerStatusResponse{Layers: make([]LayerStatus, 0, 10)}
	for i := int32(1); i <= 10; i++ {
		var status string
		var lastSignalTime *string
		if ls, ok := lastSeen[i]; ok {
			lastSignalTime = &ls
		}
		if counts[i] > 0 {
			status = "green"
		} else if lastSignalTime != nil {
			status = "yellow"
		} else {
			status = "gray"
		}
		resp.Layers = append(resp.Layers, LayerStatus{
			Layer:          layerEnumStrings[i],
			Status:         status,
			LastSignalTime: lastSignalTime,
			SignalCount5m:  counts[i],
		})
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(resp)
}

// TraceResponse is the JSON response for GET /api/v1/traces/{traceId}.
type TraceResponse struct {
	TraceID    string      `json:"trace_id"`
	Spans      []SpanView  `json:"spans"`
	Detections []Detection `json:"detections"`
	DurationMs int64       `json:"duration_ms"`
}

// SpanView is a frontend-compatible view of a signal as a trace span.
type SpanView struct {
	SignalID       string  `json:"signal_id"`
	Layer          string  `json:"layer"`
	StartTime      string  `json:"start_time"`
	DurationMs     float64 `json:"duration_ms"`
	ParentSignalID string  `json:"parent_signal_id,omitempty"`
	Status         string  `json:"status"`
	Message        string  `json:"message"`
}

// Detection is a detection event associated with a trace.
type Detection struct {
	DetectionID string  `json:"detection_id"`
	RuleID      string  `json:"rule_id"`
	RuleName    string  `json:"rule_name"`
	SignalID    string  `json:"signal_id"`
	Confidence  float64 `json:"confidence"`
	Severity    int     `json:"severity"`
	MatchedAt   string  `json:"matched_at"`
}

// handleGetTrace handles GET /api/v1/traces/{traceId}.
// Returns all signals for a trace ordered by timestamp.
func (h *QueryHandler) handleGetTrace(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if h.ch == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "storage unavailable"})
		return
	}

	traceID := chi.URLParam(r, "traceId")
	if traceID == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "traceId is required"})
		return
	}

	ctx := r.Context()
	const traceQuery = `
SELECT
    signal_id, trace_id, span_id, parent_span_id,
    layer, category, severity,
    timestamp, duration_ms, ingested_at,
    app_id, app_version, sdk_version, environment, host_id,
    provider_name, provider_model,
    related_signals, incident_id, session_id, conversation_id, user_id,
    data_classification, retention_policy, pii_detected,
    ctx_l1_cpu_usage_pct, ctx_l1_memory_used_mb, ctx_l1_gpu_utilization_pct,
    ctx_l2_model_id, ctx_l2_model_hash, ctx_l2_quantization,
    ctx_l3_input_tokens, ctx_l3_output_tokens, ctx_l3_truncated,
    ctx_l4_attention_entropy_mean, ctx_l4_kv_cache_hit_rate,
    ctx_l5_mean_logprob, ctx_l5_min_logprob, ctx_l5_finish_reason,
    ctx_l6_safety_score, ctx_l6_policy_violated, ctx_l6_action_taken,
    ctx_l7_query_text, ctx_l7_results_count, ctx_l7_reranker_score, ctx_l7_index_name,
    ctx_l8_tool_name, toNullable(NULL) AS ctx_l8_tool_input_hash, ctx_l8_step_number,
    ctx_l9_method, ctx_l9_path, toString(ctx_l9_status_code), ctx_l9_latency_ms,
    ctx_l10_event_type, ctx_l10_component,
    enrich_baseline_deviation, enrich_geoip_country, enrich_geoip_city, enrich_threat_intel_hit
FROM signals FINAL
WHERE trace_id = {trace_id:String}
ORDER BY timestamp ASC
LIMIT 1000`

	rows, err := h.ch.Conn().Query(ctx, traceQuery, clickhouse.Named("trace_id", traceID))
	if err != nil {
		h.log.Error("trace query failed", zap.String("trace_id", traceID), zap.Error(err))
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "query failed"})
		return
	}
	defer rows.Close()

	signals := make([]*v1.ArgusSignal, 0)
	for rows.Next() {
		sig, err := scanSignalRow(rows)
		if err != nil {
			h.log.Warn("failed to scan trace signal row", zap.Error(err))
			continue
		}
		signals = append(signals, sig)
	}
	if err := rows.Err(); err != nil {
		h.log.Error("trace row iteration failed", zap.Error(err))
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "query iteration failed"})
		return
	}

	spans := make([]SpanView, 0, len(signals))
	var minTs, maxTs time.Time
	for _, sig := range signals {
		ts := sig.Timestamp.AsTime()
		if minTs.IsZero() || ts.Before(minTs) {
			minTs = ts
		}
		if maxTs.IsZero() || ts.After(maxTs) {
			maxTs = ts
		}

		status := "ok"
		if sig.Severity >= 4 {
			status = "error"
		}

		layer := layerEnumStrings[int32(sig.Layer)]
		if layer == "" {
			layer = "L10_APPLICATION"
		}

		var durMs float64
		if sig.DurationMs != nil {
			durMs = float64(*sig.DurationMs)
		}

		span := SpanView{
			SignalID:   sig.SignalId,
			Layer:      layer,
			StartTime:  ts.UTC().Format(time.RFC3339Nano),
			DurationMs: durMs,
			Status:     status,
			Message:    sig.Category,
		}
		if sig.ParentSpanId != nil && *sig.ParentSpanId != "" {
			span.ParentSignalID = *sig.ParentSpanId
		}
		spans = append(spans, span)
	}
	durationMs := int64(0)
	if !minTs.IsZero() && !maxTs.IsZero() {
		durationMs = maxTs.Sub(minTs).Milliseconds()
	}

	h.writeJSON(w, http.StatusOK, TraceResponse{
		TraceID:    traceID,
		Spans:      spans,
		Detections: []Detection{},
		DurationMs: durationMs,
	})
}

// scanSignalRow scans a single ClickHouse row (from the signals SELECT query) into an ArgusSignal.
// The SELECT column order must match the order used in buildSignalQuery and traceQuery.
func scanSignalRow(rows driver.Rows) (*v1.ArgusSignal, error) {
	var (
		// Identity
		signalID, traceID, spanID string
		parentSpanID              sql.NullString

		// Classification
		layer, severity uint8
		category        string

		// Temporal
		timestamp  time.Time
		durationMs sql.NullFloat64
		ingestedAt time.Time

		// Source/App info
		appID, appVersion               string
		sdkVersion, environment, hostID sql.NullString

		// Provider
		providerName, providerModel sql.NullString

		// Related signals
		relatedSignalsStr []string

		// Relationships
		incidentID, sessionID, conversationID, userID sql.NullString

		// Data classification
		dataClassification uint8
		retentionPolicy    string
		piiDetected        uint8

		// Layer contexts (not yet fully implemented in proto, scan and ignore)
		ctxL1CPU, ctxL1Memory, ctxL1GPU                     sql.NullFloat64
		ctxL2ModelID, ctxL2ModelHash, ctxL2Quantization     sql.NullString
		ctxL3InputTokens, ctxL3OutputTokens, ctxL3Truncated sql.NullInt64
		ctxL4AttentionEntropy, ctxL4KVCacheHitRate          sql.NullFloat64
		ctxL5MeanLogprob, ctxL5TopLogprob                   sql.NullFloat64
		ctxL5FinishReason                                   sql.NullString
		ctxL6SafetyScore                                    sql.NullFloat64
		ctxL6PolicyViolated, ctxL6ActionTaken               sql.NullString
		ctxL7QueryText                                      sql.NullString
		ctxL7RetrievedCount                                 sql.NullInt64
		ctxL7TopScore                                       sql.NullFloat64
		ctxL7CollectionName                                 sql.NullString
		ctxL8ToolName, ctxL8ToolInputHash                   sql.NullString
		ctxL8AgentStep                                      sql.NullInt64
		ctxL9Method, ctxL9Path, ctxL9StatusCode             sql.NullString
		ctxL9LatencyMs                                      sql.NullFloat64
		ctxL10EventType, ctxL10Component                    sql.NullString

		// Enrichment
		enrichBaselineDeviation             sql.NullFloat64
		enrichGeoipCountry, enrichGeoipCity sql.NullString
		enrichThreatIntelHit                sql.NullInt64
	)

	err := rows.Scan(
		&signalID, &traceID, &spanID, &parentSpanID,
		&layer, &category, &severity,
		&timestamp, &durationMs, &ingestedAt,
		&appID, &appVersion, &sdkVersion, &environment, &hostID,
		&providerName, &providerModel,
		&relatedSignalsStr, &incidentID, &sessionID, &conversationID, &userID,
		&dataClassification, &retentionPolicy, &piiDetected,
		&ctxL1CPU, &ctxL1Memory, &ctxL1GPU,
		&ctxL2ModelID, &ctxL2ModelHash, &ctxL2Quantization,
		&ctxL3InputTokens, &ctxL3OutputTokens, &ctxL3Truncated,
		&ctxL4AttentionEntropy, &ctxL4KVCacheHitRate,
		&ctxL5MeanLogprob, &ctxL5TopLogprob, &ctxL5FinishReason,
		&ctxL6SafetyScore, &ctxL6PolicyViolated, &ctxL6ActionTaken,
		&ctxL7QueryText, &ctxL7RetrievedCount, &ctxL7TopScore, &ctxL7CollectionName,
		&ctxL8ToolName, &ctxL8ToolInputHash, &ctxL8AgentStep,
		&ctxL9Method, &ctxL9Path, &ctxL9StatusCode, &ctxL9LatencyMs,
		&ctxL10EventType, &ctxL10Component,
		&enrichBaselineDeviation, &enrichGeoipCountry, &enrichGeoipCity, &enrichThreatIntelHit,
	)
	if err != nil {
		return nil, err
	}
	// Signals stored earlier can have numbers that JSON cannot hold
	for _, number := range []*sql.NullFloat64{&durationMs, &enrichBaselineDeviation} {
		number.Valid = number.Valid && isFinite(number.Float64)
	}

	// Build ArgusSignal from scanned values.
	// Note: Some schema columns don't map to proto fields yet (layer contexts, detailed enrichment).
	// This basic implementation returns core signal data; enrichment mapping requires proto updates.

	src := &v1.Source{
		AppId:       appID,
		AppVersion:  appVersion,
		SdkVersion:  sdkVersion.String,
		Environment: environment.String,
		InstanceId:  hostID.String,
	}

	var prov *v1.Provider
	if providerName.Valid || providerModel.Valid {
		prov = &v1.Provider{
			Name:  providerName.String,
			Model: providerModel.String,
		}
	}

	var enrich *v1.Enrichment
	if enrichBaselineDeviation.Valid || enrichGeoipCountry.Valid || enrichGeoipCity.Valid || enrichThreatIntelHit.Valid {
		enrich = &v1.Enrichment{
			BaselineDeviation: func() *float32 {
				if enrichBaselineDeviation.Valid {
					v := float32(enrichBaselineDeviation.Float64)
					return &v
				}
				return nil
			}(),
			RiskScore:   nil, // Not available in schema yet
			ThreatIntel: nil, // Would require separate query/parsing
		}
		if enrichGeoipCountry.Valid || enrichGeoipCity.Valid {
			enrich.Geo = &v1.GeoData{
				Country: func() *string {
					if enrichGeoipCountry.Valid {
						return &enrichGeoipCountry.String
					}
					return nil
				}(),
				City: func() *string {
					if enrichGeoipCity.Valid {
						return &enrichGeoipCity.String
					}
					return nil
				}(),
			}
		}
	}

	signal := &v1.ArgusSignal{
		SignalId: signalID,
		TraceId:  traceID,
		SpanId:   spanID,
		ParentSpanId: func() *string {
			if parentSpanID.Valid {
				return &parentSpanID.String
			}
			return nil
		}(),
		Source:         src,
		Layer:          v1.Layer(layer),
		Category:       category,
		Severity:       v1.Severity(severity),
		Timestamp:      timestamppb.New(timestamp),
		IngestedAt:     timestamppb.New(ingestedAt),
		RelatedSignals: relatedSignalsStr,
		IncidentId: func() *string {
			if incidentID.Valid {
				return &incidentID.String
			}
			return nil
		}(),
		SessionId: func() *string {
			if sessionID.Valid {
				return &sessionID.String
			}
			return nil
		}(),
		ConversationId: func() *string {
			if conversationID.Valid {
				return &conversationID.String
			}
			return nil
		}(),
		UserId: func() *string {
			if userID.Valid {
				return &userID.String
			}
			return nil
		}(),
		Provider:           prov,
		Enrichment:         enrich,
		DataClassification: v1.DataClassification(dataClassification),
		RetentionPolicy:    retentionPolicy,
		PiiDetected:        piiDetected != 0,
	}

	// Set optional duration
	if durationMs.Valid {
		v := float32(durationMs.Float64)
		signal.DurationMs = &v
	}

	// TODO: Layer contexts (L1-L10) are defined in schema but not yet implemented in proto.
	// Once proto context messages are fully defined, add mapping logic here.
	// Scanned values: ctxL1-L10 fields above

	return signal, nil
}

// buildSignalQuery constructs a ClickHouse query for signals using named parameters
// to prevent SQL injection for all user-supplied string values.
// Uses FINAL modifier for ReplacingMergeTree deduplication.
// Returns the query string and the slice of clickhouse.Named args to pass to Query().
func buildSignalQuery(appID string, layer int32, category string, severity int32, startTs, endTs *time.Time, after *signalCursor, limit int64) (string, []interface{}) {
	// Base query with FINAL for dedup.
	query := `
SELECT
	signal_id, trace_id, span_id, parent_span_id,
	layer, category, severity,
	timestamp, duration_ms, ingested_at,
	app_id, app_version, sdk_version, environment, host_id,
	provider_name, provider_model,
	related_signals, incident_id, session_id, conversation_id, user_id,
	data_classification, retention_policy, pii_detected,
	ctx_l1_cpu_usage_pct, ctx_l1_memory_used_mb, ctx_l1_gpu_utilization_pct,
	ctx_l2_model_id, ctx_l2_model_hash, ctx_l2_quantization,
	ctx_l3_input_tokens, ctx_l3_output_tokens, ctx_l3_truncated,
	ctx_l4_attention_entropy_mean, ctx_l4_kv_cache_hit_rate,
	ctx_l5_mean_logprob, ctx_l5_min_logprob, ctx_l5_finish_reason,
	ctx_l6_safety_score, ctx_l6_policy_violated, ctx_l6_action_taken,
	ctx_l7_query_text, ctx_l7_results_count, ctx_l7_reranker_score, ctx_l7_index_name,
	ctx_l8_tool_name, toNullable(NULL) AS ctx_l8_tool_input_hash, ctx_l8_step_number,
	ctx_l9_method, ctx_l9_path, toString(ctx_l9_status_code), ctx_l9_latency_ms,
	ctx_l10_event_type, ctx_l10_component,
	enrich_baseline_deviation, enrich_geoip_country, enrich_geoip_city, enrich_threat_intel_hit
FROM signals FINAL
WHERE 1=1`

	args := []interface{}{}

	// app_id filter is optional; omitting returns all apps (admin/dashboard use)
	if appID != "" {
		query += ` AND app_id = {app_id:String}`
		args = append(args, clickhouse.Named("app_id", appID))
	}

	// Numeric params (layer, severity) are safe to interpolate — parsed from integers, no user string injection.
	if layer > 0 {
		query += ` AND layer = ` + strconv.FormatInt(int64(layer), 10)
	}

	if category != "" {
		query += ` AND category = {category:String}`
		args = append(args, clickhouse.Named("category", category))
	}

	if severity > 0 {
		query += ` AND severity >= ` + strconv.FormatInt(int64(severity), 10)
	}

	if startTs != nil {
		query += ` AND timestamp >= ` + dateTime64(unixNano(*startTs))
	}

	if endTs != nil {
		query += ` AND timestamp <= ` + dateTime64(unixNano(*endTs))
	}

	// Keyset pagination, in the order below. The first condition follows from the
	// second, but only it lets ClickHouse use the index
	if after != nil {
		at := dateTime64(*after.Time)
		query += ` AND timestamp >= ` + at + ` AND (timestamp, signal_id, app_id, layer) > (` + at + `, {cursor_id:String}, {cursor_app:String}, ` + strconv.FormatInt(int64(after.Layer), 10) + `)`
		args = append(args, clickhouse.Named("cursor_id", after.ID), clickhouse.Named("cursor_app", after.App))
	}

	// Order and limit — limit is an int64, safe to interpolate.
	query += `
ORDER BY timestamp ASC, signal_id ASC, app_id ASC, layer ASC
LIMIT ` + strconv.FormatInt(limit, 10)

	return query, args
}

// dateTime64 returns a time as an expression of the type of the timestamp column. The
// function takes every value that the column can hold, unlike those that parse text.
func dateTime64(nanos int64) string {
	return `fromUnixTimestamp64Nano(toInt64(` + strconv.FormatInt(nanos, 10) + `))`
}

// unixNano is t.UnixNano, but gives the nearest possible value for times before 1677
// and after 2262, for which that is undefined.
func unixNano(t time.Time) int64 {
	if t.Before(time.Unix(0, math.MinInt64)) {
		return math.MinInt64
	}
	if t.After(time.Unix(0, math.MaxInt64)) {
		return math.MaxInt64
	}
	return t.UnixNano()
}
