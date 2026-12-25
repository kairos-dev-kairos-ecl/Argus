# Configuration Reference — Argus XDR

Argus is configured through a YAML file (`argus.yaml` by default) with full environment-variable override support. This document covers every configuration option, its default, and its effect.

---

## Config File Location

By default, Argus looks for `argus.yaml` in the current working directory. Override with the `--config` flag:

```bash
./argus server --config /etc/argus/argus.yaml
```

---

## Full Config Reference

```yaml
# argus.yaml

server:
  # gRPC server listen address
  grpc_addr: "localhost:5001"
  # HTTP server listen address (REST API + dashboard)
  http_addr: "localhost:8080"
  # The address that users open: scheme and host, no path. Set it if that is https.
  # See "Behind a proxy"
  public_url: ""   # such as "https://argus.example.com"
  # Addresses and ranges of the proxies in front of Argus, and of nothing else
  trusted_proxies: []   # such as ["10.0.0.5", "fd00:1::/64"]
  # HTTP read/write timeout
  read_timeout:  "30s"
  write_timeout: "60s"
  # Enable development mode: in-memory storage, hardcoded auth key "dev-key-argus"
  # NEVER use dev mode in production
  dev: false

storage:
  clickhouse:
    # Native protocol address (not HTTP)
    addr:     "localhost:9000"
    database: "default"
    username: "default"
    password: ""
    # Connection pool
    max_open_conns:  10
    max_idle_conns:  5
    conn_max_lifetime: "10m"
    # Query/dial timeouts
    dial_timeout:  "5s"
    read_timeout:  "60s"
    write_timeout: "10s"
    # Compression (lz4 or zstd recommended for production)
    compression: "lz4"

  postgres:
    dsn: "postgres://argus:argus@localhost:5432/argus?sslmode=disable"
    max_conns:  20
    min_conns:   5
    max_conn_lifetime: "30m"
    max_conn_idle_time: "5m"

  redis:
    addr:     "localhost:6379"
    password: ""
    db:       0
    # Connection pool
    pool_size:    10
    min_idle_conns: 2
    # Timeouts
    dial_timeout:  "5s"
    read_timeout:  "3s"
    write_timeout: "3s"

ingest:
  # Internal signal queue capacity
  queue_capacity: 100000
  # ClickHouse batch writer settings
  batch_size:     500
  flush_interval: "2s"
  # Max message sizes
  max_grpc_message_bytes: 10485760   # 10MB
  max_http_body_bytes:    4194304    # 4MB
  # API key cache TTL in Redis
  auth_cache_ttl: "5m"
  # Worker pool size (0 = GOMAXPROCS × 2)
  worker_count: 0

detection:
  # Directory containing YAML rule files
  rules_dir: "internal/rules/built-in"
  # How often to reload rules from disk
  reload_interval: "60s"
  # Enable/disable detection engine entirely
  enabled: true

baseline:
  # Async computation interval
  compute_interval: "10m"
  # Minimum samples before a baseline is computed
  min_samples: 100
  # Redis TTL for cached profiles
  cache_ttl: "5m"
  # PostgreSQL retention for stored profiles
  profile_retention: "30d"

auth:
  session:
    # A login ends when it was not used for this long (at least 5m) ...
    idle_timeout: "12h"
    # ... and in any case after this long
    max_lifetime: "168h"
  # MFA
  mfa_issuer: "ArgusXDR"
  # New passwords need 15 characters, at most 72 bytes, and must not be known from
  # a breach. This service is asked with the first 5 characters of the SHA-1 hash.
  # If it does not answer, the password is accepted and a warning logged. It can be
  # a mirror with the same API; https:// is required except on this machine.
  # The host is logged at startup if it is not this one.
  # Environment: ARGUS_AUTH_BREACH_CHECK_URL
  breach_check:
    url: "https://api.pwnedpasswords.com/range/"

notify:
  # Notification dispatcher settings
  slack:
    webhook_url:  ""
    channel:      "#argus-alerts"
    enabled:      false
  pagerduty:
    routing_key:  ""
    enabled:      false
  email:
    smtp_host:    "localhost"
    smtp_port:    25
    from_address: "argus@example.com"
    enabled:      false
  webhook:
    url:          ""
    timeout:      "10s"
    enabled:      false

logging:
  # Log level: debug, info, warn, error
  level:  "info"
  # Output format: json (production) or console (development)
  format: "json"
  # Destination: stdout or a file path
  output: "stdout"

metrics:
  # Prometheus metrics endpoint
  enabled: true
  path:    "/metrics"
```

---

## Environment Variable Overrides

Every config key can be overridden with an environment variable prefixed `ARGUS_`. Key separators become underscores:

| Config key | Environment variable |
|------------|---------------------|
| `server.http_addr` | `ARGUS_SERVER_HTTP_ADDR` |
| `server.grpc_addr` | `ARGUS_SERVER_GRPC_ADDR` |
| `storage.clickhouse.addr` | `ARGUS_STORAGE_CLICKHOUSE_ADDR` |
| `storage.clickhouse.password` | `ARGUS_STORAGE_CLICKHOUSE_PASSWORD` |
| `storage.postgres.dsn` | `ARGUS_STORAGE_POSTGRES_DSN` |
| `storage.redis.addr` | `ARGUS_STORAGE_REDIS_ADDR` |
| `storage.redis.password` | `ARGUS_STORAGE_REDIS_PASSWORD` |
| `ingest.queue_capacity` | `ARGUS_INGEST_QUEUE_CAPACITY` |
| `ingest.batch_size` | `ARGUS_INGEST_BATCH_SIZE` |
| `server.public_url` | `ARGUS_SERVER_PUBLIC_URL` |
| `server.trusted_proxies` | `ARGUS_SERVER_TRUSTED_PROXIES` (separated by commas) |
| `server.data_dir` | `ARGUS_SERVER_DATA_DIR` |
| `database.postgres.dsn` | `ARGUS_DATABASE_POSTGRES_DSN` |
| `database.postgres.retry_for` | `ARGUS_DATABASE_POSTGRES_RETRY_FOR` |
| `auth.session.idle_timeout` | `ARGUS_AUTH_SESSION_IDLE_TIMEOUT` |
| `auth.session.max_lifetime` | `ARGUS_AUTH_SESSION_MAX_LIFETIME` |
| `logging.level` | `ARGUS_LOGGING_LEVEL` |

Environment variables take precedence over the config file.

---

## Secrets Management

### Development

For local development, put credentials in `argus.yaml.local` (gitignored):

```yaml
# argus.yaml.local — NOT committed to git
storage:
  postgres:
    dsn: "postgres://argus:dev-password@localhost:5432/argus?sslmode=disable"
  redis:
    password: "dev-redis-password"
```

### Production

Use environment variables injected by your secrets manager (Vault, AWS Secrets Manager, Kubernetes Secrets). Never put production credentials in a committed config file.

The server needs two keys: one signs access tokens, the other encrypts the MFA secrets of users. Set them with `ARGUS_JWT_PRIVATE_KEY_PEM` (an RSA key of at least 2048 bits, PEM) and `ARGUS_MFA_ENCRYPTION_KEY` (32 bytes in base64):

```bash
openssl genrsa 2048
openssl rand -base64 32
```

A key that is not set is created at the first start and kept in the data directory, `server.data_dir` (default `~/.argus/data`), as `jwt_private_key.pem` and `mfa_encryption.key`. Only the user that runs the server can read these files; on Windows that depends on the permissions of the directory. The directory must outlast the server, so in a container it has to be on a volume. Its filesystem must support hard links. Include it in backups: without the MFA key no user with MFA can log in, and with another signing key everybody has to log in again.

The server does not start if a key is invalid or cannot be saved. It never replaces a key that is there. When it creates one it logs the warning `created a new key`: after the first start, that means that the data directory was lost.

It does not start without PostgreSQL either. It tries to connect for `database.postgres.retry_for` (default `60s`, at least `1s`), then exits with an error, as it does when a migration fails. The DSN must be a `postgres://` URL.

---

## Behind a proxy

Set both of these if a reverse proxy or load balancer is in front of Argus. Neither has a flag. The server does not start if one is invalid.

**`server.public_url`** is the address that users open, such as `https://argus.example.com`. When it is https, cookies are sent over https only, and the refresh cookie is named `__Host-refresh_token` instead of `refresh_token`. Argus cannot see that by itself, because the proxy handles TLS. Links to accept an invite start with this address too.

- Without it login works, also through a TLS proxy, but the cookies are not marked `Secure`. The server warns at startup.
- Changing it from http or nothing to https signs everybody out once.
- With https, open Argus at that address, also from the terminal UI on the same machine. Over plain http the cookies are not sent back, and login fails with 403.

**`server.trusted_proxies`** lists the addresses that Argus is called from by your proxies, as addresses (`10.0.0.5`) or ranges (`10.0.5.0/28`). Only from these does it believe `X-Forwarded-For`, and it takes the last address there that is not one of them. It reads no other forwarding header.

- Each proxy must append the address it is called from, without a port. In nginx: `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`
- Without this setting, all users behind the proxy count as one client and share the rate limits below. The server warns about it when such a request arrives.
- List only the addresses of the proxies themselves, never a network that has users in it. Anybody in a trusted range can choose the address that Argus sees: they avoid the rate limits, and the forged address is stored with their session and in the audit log. The server warns at startup about an IPv4 range of /16 or larger and an IPv6 range of /48 or larger, and does not start with `0.0.0.0/0` or `::/0`.

### Rate limits

| Requests | Limit | Counted per |
|----------|-------|-------------|
| Login, MFA challenge, setup, accepting an invite | 5 a minute each | Client address |
| Refreshing a login | 30 a minute | Client address |
| Logout | 60 a minute | Client address |
| SQL queries, topology overview | 60 a minute each | User |

All addresses of an IPv6 /64 count as one client. Over the limit the answer is 429 with `Retry-After`. The counts are in Redis, so servers that use the same Redis share them. If it does not answer within half a second, each server counts by itself and tries Redis again every 5 seconds.

---

## Docker Compose Configuration

The included `docker-compose.yml` pre-configures the full stack for development. Key overrides:

```yaml
services:
  argus-server:
    environment:
      - ARGUS_STORAGE_CLICKHOUSE_ADDR=clickhouse:9000
      - ARGUS_STORAGE_POSTGRES_DSN=postgres://argus:argus@postgres:5432/argus
      - ARGUS_STORAGE_REDIS_ADDR=redis:6379
      - ARGUS_LOGGING_LEVEL=debug
```

---

## Health Check Endpoints

| Endpoint | Auth | Returns |
|----------|------|---------|
| `GET /health` | None | `{"status":"healthy", "clickhouse":{...}, "postgres":{...}, "redis":{...}}` |
| `GET /metrics` | None | Prometheus text format |

`/health` returns HTTP 200 if all components are reachable, HTTP 503 if any component is degraded. Use this as your load balancer health check.

A degraded component produces output like:

```json
{
  "status": "degraded",
  "clickhouse": {"status": "ok", "latency_ms": 54},
  "postgres":   {"status": "ok", "latency_ms": 1},
  "redis":      {"status": "error", "error": "dial tcp: connection refused"}
}
```

Redis degradation is non-fatal — ingest continues. ClickHouse degradation means signals cannot be persisted. If PostgreSQL goes away while the server runs, requests that need a login get 503 until it is back, those with a recently checked login after up to 30 seconds.

---

## Performance Tuning

### Ingest throughput

Default settings handle ~10K signals/sec sustained on modern hardware. To increase throughput:

```yaml
ingest:
  queue_capacity: 200000   # Increase buffer for burst traffic
  batch_size: 1000         # Larger batches → fewer ClickHouse round-trips
  flush_interval: "5s"     # Longer interval → larger average batch
  worker_count: 16         # More pipeline workers (watch CPU)
```

### ClickHouse connection pool

For high ingestion rates, increase the connection pool:

```yaml
storage:
  clickhouse:
    max_open_conns: 20
    max_idle_conns: 10
```

### Redis TTL tuning

Shorten TTLs to reduce Redis memory usage on high-cardinality trace workloads:

```yaml
ingest:
  auth_cache_ttl: "2m"   # More frequent auth validation, less cache memory
```

---

## CLI Flags

Most config options can also be passed as CLI flags. Flags override environment variables which override the config file.

```bash
./argus server \
  --config argus.yaml \
  --http-addr 0.0.0.0:8080 \
  --grpc-addr 0.0.0.0:5001 \
  --clickhouse-dsn clickhouse://localhost:9000/default \
  --postgres-dsn "postgres://argus:argus@localhost:5432/argus" \
  --queue-capacity 100000 \
  --batch-size 500 \
  --batch-interval 2s \
  --log-level info \
  --log-format json
```

Run `./argus server --help` for the complete flag list.
