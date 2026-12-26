# Argus XDR — Architecture

This document describes how Argus XDR is structured internally: the processing model, storage layout, API surface, auth stack, and how the pieces connect.

---

## System Overview

```
┌──────────────────────────────────────────────────────────────────────┐
│                        SDK / Instrumented Apps                        │
│   Python SDK  ·  TypeScript SDK  ·  gRPC  ·  HTTP  ·  OTLP Bridge   │
└───────────────────────────┬──────────────────────────────────────────┘
                            │ ArgusSignal (proto)
                            ▼
┌──────────────────────────────────────────────────────────────────────┐
│                         Ingest Subsystem                              │
│  gRPC Receiver  ·  HTTP Receiver  ·  OTLP Receiver  →  Queue(100K)  │
└───────────────────────────┬──────────────────────────────────────────┘
                            │ buffered channel
                            ▼
┌──────────────────────────────────────────────────────────────────────┐
│                       Processing Pipeline                             │
│  SchemaValidator → Normalizer → CorrelationTagger → BaselineScorer  │
│                  → Enricher → DetectionProcessor → BatchWriter       │
└───────────┬───────────────────────────────┬──────────────────────────┘
            │ signals                       │ alerts / decisions
            ▼                               ▼
┌─────────────────────┐       ┌────────────────────────────────────────┐
│     ClickHouse      │       │          PostgreSQL                     │
│  signals (primary)  │       │  auth · rules · alerts · incidents      │
│  skip indexes       │       │  baseline_profiles · api_keys           │
│  monthly partitions │       └────────────────────────────────────────┘
└─────────────────────┘
            │                              │
            └──────────────┬───────────────┘
                           │
                    ┌──────▼──────┐
                    │    Redis    │
                    │  ephemeral  │
                    │  trace corr │
                    │  baselines  │
                    └──────┬──────┘
                           │
┌──────────────────────────▼──────────────────────────────────────────┐
│                          Query API                                    │
│  /v1/signals  ·  /api/v1/traces  ·  /api/v1/conversations           │
│  /api/v1/traces/recent  ·  /api/v1/traces/{id}/graph                │
│  /api/v1/conversations/{id}/behaviour                                │
└──────────────┬───────────────────────────────────────────────────────┘
               │
    ┌──────────┴──────────┐
    │                     │
┌───▼────┐          ┌─────▼──────────────────────────────┐
│  TUI   │          │         React Dashboard              │
│ (term) │          │  Signals · Traces · Alerts · Rules  │
└────────┘          │  Incidents · Users · Audit · IAM    │
                    └────────────────────────────────────┘
```

---

## Ingest Subsystem

### Receivers

Three receiver types accept signals at the boundary:

**gRPC Receiver** (`internal/ingest/receiver_grpc.go`)
- Implements `IngestService/StreamSignals` — client-streaming RPC
- Uses `Authorization: Bearer <API_KEY>` gRPC metadata
- Best for high-throughput SDK integrations (streaming, binary framing)

**HTTP Receiver** (`internal/ingest/receiver_http.go`)
- `POST /v1/signals` — accepts single signal or array
- Uses `X-Argus-API-Key: <key>` header (not Bearer — this is the ingest auth scheme)
- protojson encoding: field names are camelCase, enum values are proto value names (e.g., `"INTERNAL"` not `"DATA_CLASSIFICATION_INTERNAL"`)

**OTLP Bridge** (`internal/ingest/receiver_otlp.go`)
- `POST /v1/traces`, `POST /v1/metrics` — OTLP JSON or protobuf
- Translates OpenTelemetry spans/metrics into ArgusSignals
- Uses the same API key as the HTTP receiver

### Queue

All receivers write into a single `chan ArgusSignal` with capacity 100,000. This is the backpressure point. If the queue is full, receivers return HTTP 429 / gRPC ResourceExhausted until space opens up.

Monitor: `argus_ingest_queue_depth` Prometheus gauge.

### API Key Authentication

API keys are validated on every ingest request:
1. Key prefix extracted (`argus_sk_` prefix)
2. Hash (SHA-256) compared against `api_keys` table in PostgreSQL
3. Scopes verified (`signals:write` required)
4. Result cached in Redis for 5 minutes (TTL)

Invalid keys return HTTP 401 immediately — they never reach the queue.

---

## Processing Pipeline

The pipeline is a 7-stage serial chain. Each stage receives a signal and passes it to the next. Stages can annotate, enrich, or reject signals; they cannot reorder them.

```
[SchemaValidator] → [Normalizer] → [CorrelationTagger] → [BaselineScorer]
                 → [Enricher] → [DetectionProcessor] → [BatchWriter]
```

### 1. SchemaValidator

Rejects signals missing required fields:
- `signal_id` (non-empty)
- `trace_id` (non-empty)
- `layer` (1–10 or 99 for LDecision)
- `category` (non-empty)
- `timestamp` (non-zero)

Rejected signals are counted in `argus_signals_dropped_total{reason="schema_invalid"}` and never reach storage.

### 2. Normalizer

Canonicalises field values:
- Trims whitespace from string fields
- Normalises `category` to lowercase dotted form
- Ensures `severity` has a valid enum value (defaults to INFO if unset)
- Validates and re-formats timestamps to UTC

### 3. CorrelationTagger

Links signals into traces using Redis sorted sets:
- Key: `trace:<trace_id>` — sorted set of signal timestamps
- Adds the current signal's timestamp/ID to the set
- TTL: 30 seconds (traces are ephemeral — only active windows are tracked in Redis)
- Used downstream by the trace reconstruction layer to build span trees

### 4. BaselineScorer

Computes a z-score deviation for the signal relative to the historical baseline:

```
z = (current_value - baseline_mean) / baseline_stddev
```

Baseline profiles are loaded from Redis (5-minute TTL) and computed by the async `BaselineEngine`. When no baseline exists (insufficient history), `deviation_score` is set to 0.0 and the signal passes through.

**Guard against NaN:** If `baseline_stddev == 0`, the deviation is clamped to 0.0.

### 5. Enricher

Adds derived context that doesn't come from the SDK:
- GeoIP enrichment for `source.remote_ip` fields (database cached in Redis, 24h TTL)
- Cloud provider / region detection from IP ranges
- Internal enrichment tags from rule metadata

### 6. DetectionProcessor

Evaluates configured detection rules against the signal. Rules are YAML data loaded at startup and hot-reloaded. Each rule specifies:
- Layer and category filters
- Threshold conditions on signal fields
- Severity mapping for produced alerts

When a rule fires, it writes an `LDecisionContext` signal to the queue (a separate signal, not a mutation of the original).

### 7. BatchWriter

Buffers signals into ClickHouse batches:
- Batch size: 500 signals (configurable)
- Flush interval: 2 seconds (configurable)
- Uses `clickhouse-go/v2` native protocol (`AsyncInsert` disabled; client-side batching is preferred for predictable latency)
- An insert holds at most one batch and 8 MB. Sizes here count 16 bytes more for each element of a list or map. A single signal may not be larger than this either: see "API keys" in [configuration.md](configuration.md#api-keys). Each insert is counted in `argus_storage_batch_flush_total` with its `status`
- If ClickHouse refuses an insert, its signals are set aside and tried again in smaller parts, down to single signals, while new signals go on. If there are thousands of bad signals, it can take minutes until the last good one among them is stored
- A signal is given up only after ClickHouse has refused it by itself in 5 flushes that stored others, over at least 30 seconds. It is logged without its content and counted in `argus_storage_signals_lost_total`, as are signals left when the server stops
- If ClickHouse cannot be reached, or refuses everything, the signals stay in memory. The next try comes after 1 second, then later each time that nothing could be stored, up to 30 seconds. A flush makes at most 41 inserts
- The writer holds at most 20,000 signals (or 40 batches, if that is more) and 256 MB, new and refused ones together. When it is full, signals stay in the queue, and senders of all apps get 429 once that is full too
- If the writer is full and ClickHouse still refuses everything in it, no other signal can show whether the signals or the server are at fault. The writer then stores a trace of one refused signal: its app, layer, time and, if short, IDs, with the category `argus.signal_refused`. If ClickHouse takes the trace, the refused signals count as refused while others were stored, and are given up after 5 times. This goes on without a restart but is slow: a writer with 20,000 such signals needs more than 10 minutes until it has room, and about an hour or more to give up all. If ClickHouse refuses the trace too, nothing is given up
- When the server stops, the writer has 5 seconds to store what it holds. What is left then is lost, logged and counted

---

## Storage Layer

### ClickHouse — Signal Time-Series

Primary signal store. Table: `signals` using `ReplacingMergeTree`.

Two settings of the table keep the memory low that ClickHouse needs for its many columns. The server sets them each time it starts, for which its ClickHouse user needs the right `ALTER SETTINGS` on the table. Without it the server logs a warning and goes on, and large inserts may need far more memory:

- `min_bytes_for_wide_part` = 64 MiB: smaller parts keep all columns in one file. By default an insert of 10 MiB makes a part with files and buffers for each column, which took about 1 GB. Queries of a few columns read small parts a little less efficiently
- `max_compress_block_size` = 64 KiB: smaller buffers for each column when a merge makes a larger part. Long texts compress a little less well

Key design decisions:
- **Partition key:** `toYYYYMM(timestamp)` — monthly partitions balance query performance against partition overhead
- **Primary key:** `(app_id, layer, timestamp)` — supports the most common query patterns
- **Skip indexes:** `bloom_filter(0.01)` on `session_id` and `conversation_id` (GRANULARITY 4) — reduces I/O for session/conversation lookups at 1% false positive rate
- **FINAL modifier:** All SELECT queries use `FINAL` to force deduplication (ReplacingMergeTree merges are lazy)
- **DateTime64(9):** Nanosecond timestamps — pass `time.Time` from Go, never `int64` (the Go client treats `int64` as milliseconds)

### PostgreSQL — Configuration and Auth

Stores everything that isn't time-series signal data:

| Table | Purpose |
|-------|---------|
| `users` | User accounts, RBAC roles |
| `sessions` | JWT session tracking, refresh token rotation |
| `api_keys` | API key hashes and scopes |
| `user_backup_codes` | MFA backup codes (hashed) |
| `audit_log` | Immutable audit trail |
| `session_used_tokens` | Hashes of rotated refresh tokens, to notice their reuse |
| `token_revocations` | No longer used: a token ends with its session |
| `apps` | Registered applications |
| `detection_rules` | YAML rule configs |
| `alerts` | Produced alerts |
| `incidents` | Grouped incidents (MITRE ATLAS taxonomy) |
| `routing_rules` | Notification routing |
| `baseline_profiles` | Durable baseline computation results |
| `session_baseline_profiles` | Conversation-scoped session baselines |

Migrations: `golang-migrate/migrate/v4` with embedded SQL files in `migrations/`.

### Redis — Ephemeral State

| Key pattern | TTL | Purpose |
|-------------|-----|---------|
| `trace:<id>` | 30s | Active trace correlation sorted set |
| `baseline:<app>:<layer>:<cat>` | 5m | Cached baseline profile |
| `geoip:<ip>` | 24h | Cached GeoIP lookup result |
| `apikey:<hash>` | 5m | Cached API key validation result |
| `rl:<route>:<client>` | 2m | Requests counted for a rate limit |

Redis is non-critical. If Redis is unavailable, the server degrades gracefully: trace correlation is skipped, baseline scores default to 0.0, GeoIP is skipped, and each server process counts rate limits by itself. Ingest continues.

---

## Behavioural Traceability (Phase 7)

Phase 7 adds three subsystems that operate on top of the stored signal data:

### Trace Reconstruction (`internal/trace/`)

`RunReconstructor` queries ClickHouse for all signals sharing a `trace_id` and builds a typed `Trace` struct with `[]Span` children. `TimelineBuilder` further organises spans into a time-ordered event timeline keyed by `conversation_id`.

### Session Baseline Engine (`internal/baseline/session/`)

Computes per-conversation sequence baselines using 10-minute sliding windows. Produces a `drift_score` measuring how much the current conversation's layer sequence deviates from the historical pattern.

`drift_score = null` means fewer than 10 minutes of data — "not yet computable" rather than "no drift."

### Behaviour Endpoints (`internal/api/behaviour/`)

| Endpoint | Returns |
|----------|---------|
| `GET /api/v1/traces/recent?app_id=X` | Recent run list (trace_id, layers, peak_deviation, duration_ms) |
| `GET /api/v1/traces/{id}/graph` | Nodes + edges + meta for the span tree |
| `GET /api/v1/conversations/{id}/behaviour` | Timeline + session baseline + drift_score |

Route ordering: these routes register **before** the wildcard `{traceID}` route in `api.go` so `traces/recent` resolves as a literal, not a trace ID parameter.

---

## Auth Stack

Full auth reference: `migrations/007_auth.up.sql`, `migrations/010_mfa.up.sql`, `internal/auth/`

### JWT (RS256)

Access tokens expire after 15 minutes. Each belongs to a row in the `sessions` table, and counts only while that session is live and its user is active: `SessionChecker` looks it up and trusts a valid answer for 30 seconds. An ended session gets 401, a database that does not answer 503. A change made through `SessionManager` takes effect at once in the same process. A session ends after 12 hours without use, 7 days after the login, or when the user has 5 newer ones.

Refresh tokens are HttpOnly cookies, rotated on each use. A used one works for 10 more seconds, and gives the current token, because browser tabs share the cookie. Used after that, it ends the session, since somebody may have copied it (`session_used_tokens`).

`AuthMiddleware` validates the Bearer token on every protected route. The claims context key is `claimsKey` (defined once in `internal/auth/context.go`).

### RBAC

Roles: `admin`, `analyst`, `viewer`. Permissions are checked at the handler level using `RequireRole(...)` middleware. The `admin` role has every permission; `analyst` has read+write for signals and traces; `viewer` is read-only.

### Passwords and accounts

`auth.ValidatePassword` holds the rules, and `UserService` makes no hash without it. A password set under older rules goes on working. Every refused login gets the same answer after one bcrypt comparison; the log has the reason.

`POST /api/v1/auth/password` needs the current password and ends the user's other sessions. `PATCH /api/v1/users/{id}` (role, status) and `DELETE` end all of them, because the role is in the access token. The change and the end of the sessions are one transaction. `UserStore.SetAccess` is the only code that changes a role or status.

The role in an access token can be out of date: a request may have been under way when its admin was removed, and another server trusts a session for up to 30 seconds. So whatever an admin does to accounts (`SetAccess`, creating a user, creating an invite) is one transaction that first takes an advisory lock and then checks that the acting user is still an active admin (403 if not). The lock also keeps two requests from removing the last admin. `SetAccessByOperator` skips the check and is for the command line only.

`DELETE` sets the status `deactivated`. The email stays taken; an admin can make the user active again with `PATCH`. When an admin is demoted, suspended or removed, their open invites are revoked for good. Accepting an invite creates the user and marks the invite in one transaction.

Letter case does not count in email addresses: new ones are saved in lower case, and lookups and a unique index use `lower(email)`. Migration 024 stops with instructions if two accounts differ only by case.

Errors that are not the fault of the client are 503 if PostgreSQL does not answer, and otherwise 500.

### TOTP / MFA

TOTP is HMAC-SHA1, 6-digit, 30-second steps (RFC 6238). Only the current and the previous step are accepted, and each code works once. Secrets are encrypted with AES-256-GCM. The eight backup codes work once each; `user_backup_codes` holds them as HMAC-SHA256, keyed with the MFA encryption key.

Enrolment: `/mfa/enroll` needs the current password and returns a secret that waits 10 minutes; `/mfa/verify` takes a code for it and returns the backup codes. Turning MFA on or off revokes the user's other sessions.

Login:
1. Credentials check → if MFA disabled, issue token
2. If MFA enabled → return `mfa_required: true` + `mfa_token`
3. Client submits a TOTP or backup code to `/mfa/challenge` → verify + issue full token

Five wrong codes, on any of these routes, lock MFA for 15 minutes (status 429). A right password does not lift the lock.

### CSRF Protection

Double-submit cookie pattern:
1. `GET /api/v1/auth/csrf-token` → middleware sets `csrf_token` cookie (SameSite=Strict, HttpOnly=false) and returns the same value in `X-CSRF-Token` response header
2. Mutating requests must send both the cookie (automatic) and `X-CSRF-Token` header (explicit)
3. `CSRFMiddleware` constant-time compares them

**Implementation note:** `handleCSRFToken` reads `w.Header().Get("X-CSRF-Token")` — the value the middleware already set on the outgoing response — not `r.Cookie(...)` on the incoming request. Reading the incoming cookie on first visit would fail because the middleware's `Set-Cookie` hasn't reached the client yet.

---

## Dashboard (React + TypeScript)

Entry point: `web/src/main.tsx`

State management:
- `useAuthStore` (Zustand) — JWT, user profile, login/logout
- `useSignalFilters` (Zustand) — filter state persisted across page navigations
- TanStack Query — server state with auto-refetch

Requests: `web/src/services/http.ts` adds the access token and the CSRF token, refreshes an expired access token once for all requests that wait for it, and signs the user out only if the server refuses the refresh cookie.

WebSocket: `web/src/services/websocket.ts` connects to `/v1/signals/stream` for the live signal feed and sends the access token as the first message. After a failure it waits longer each time before it connects again.

Browser test: `npm run test:e2e` in `web/` starts a server of its own. It needs Go, Chrome or Edge, and the databases of the Go integration tests; see `web/tests/e2e/argus.ts`.

Styling: Tailwind v4 with CSS variable tokens defined in `web/src/globals.css`. The design system uses a brutalist dark theme (`#0A0A0B` background, `#FFFFFF` primary text).

---

## Terminal UI (bubbletea)

Entry point: `cmd/argus/tui/cmd.go`, started with `argus tui`. It uses the same API as the dashboard and the same login, with MFA. `cmd/argus/tui/auth` has the login and the session, `api` the requests and the live stream, and `screens` one file for each screen. Text from signals goes through `safetext`, so that it cannot send control codes to the terminal.

---

## Key Metric Definitions

| Metric | Type | Labels | Meaning |
|--------|------|--------|---------|
| `argus_signals_received_total` | Counter | `receiver` | Signals accepted at the receiver |
| `argus_signals_dropped_total` | Counter | `reason` | Signals rejected (`queue_full`, `timestamp` outside the allowed window, or `too_large`) |
| `argus_signal_numbers_dropped_total` | Counter | — | NaN and infinite numbers removed from accepted signals |
| `argus_ingest_queue_depth` | Gauge | — | Current buffered signal count |
| `argus_storage_batch_flush_total` | Counter | `status` | Inserts into ClickHouse |
| `argus_storage_signals_lost_total` | Counter | — | Accepted signals that could not be stored |
| `argus_storage_batch_flush_duration_seconds` | Histogram | — | Flush latency |
| `argus_baseline_profiles_computed_total` | Counter | — | Async baseline computations |
| `argus_stream_log_lines_dropped_total` | Counter | — | Log lines about live streams that were left out (more than 10 of a kind in a minute) |
| `argus_http_requests_total` | Counter | `method`, `path`, `status` | API request counts |

---

## Future Considerations

### ClickHouse native PromQL / TimeSeries engine (2026-09-16)

ClickHouse [announced](https://clickhouse.com/blog/introducing-promql) native PromQL query support and a `TimeSeries` table engine, currently in private preview for ClickHouse Cloud only. Metrics are ingested via the Prometheus remote-write protocol and PromQL is transpiled to SQL (~85% dialect coverage today, with a roadmap toward 100%).

Argus currently runs two separate systems for metrics vs. signals: Prometheus (`prometheus/client_golang`) scrapes and serves operator-facing metrics (see Key Metric Definitions above), while ClickHouse 24.x stores detection signals. If this feature reaches GA for self-hosted ClickHouse (Argus is spec-locked to self-hosted, not Cloud), it could let Argus collapse both onto a single query surface — one store, one query language for operators — removing the dual-system maintenance burden. Not actionable today given the Cloud-only private preview status; revisit when self-hosted GA lands.
