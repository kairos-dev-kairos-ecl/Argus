# Configuration Reference — Argus XDR

Settings come from flags, environment variables and a file, in this order: a flag wins over a variable, and a variable over the file. With Docker Compose, set them in `.env`: see [Docker Compose](#docker-compose).

The file is `argus.yaml` in `/etc/argus`, the current folder or `./config`, or the one that `--config` names. Argus runs without a file.

---

## All settings

`argus api` is the server with the API and the dashboard. `argus server start` and `argus web` are the same. `argus ingest` receives signals over gRPC, HTTP and OTLP, and nothing else.

| In `argus.yaml` | Environment variable | Default | What it is |
|---|---|---|---|
| `server.http.addr` | `ARGUS_SERVER_HTTP_ADDR` | `localhost:8080` | Address of the API and the dashboard |
| `server.grpc.addr` | only the flag `--grpc-addr` | `localhost:5001` | gRPC, only `argus ingest` |
| `server.metrics.addr` | `ARGUS_SERVER_METRICS_ADDR` | `127.0.0.1:9091`, `argus ingest`: `127.0.0.1:9092` | [Metrics](#metrics), without a login |
| `server.public_url` | `ARGUS_SERVER_PUBLIC_URL` | | The address that users open. See [Behind a proxy](#behind-a-proxy) |
| `server.trusted_proxies` | `ARGUS_SERVER_TRUSTED_PROXIES` (separated by commas) | | Addresses of the proxies in front of Argus |
| `server.data_dir` | `ARGUS_SERVER_DATA_DIR` | `~/.argus/data` | Where the server keeps the [keys](#production) that it creates |
| `database.postgres.dsn` | `ARGUS_DATABASE_POSTGRES_DSN` | | Required. `postgres://user:password@host:5432/argus?sslmode=disable` |
| `database.postgres.retry_for` | `ARGUS_DATABASE_POSTGRES_RETRY_FOR` | `60s` | How long to try to connect at the start |
| `database.clickhouse.dsn` | `ARGUS_DATABASE_CLICKHOUSE_DSN` | `localhost:9000` | `clickhouse://user:password@host:9000/default`, native protocol |
| `database.clickhouse.query_dsn` | `ARGUS_DATABASE_CLICKHOUSE_QUERY_DSN` | | The same for the user `argus_query`. Without it there is no [SQL page](#the-sql-page) |
| `redis.addr` | `ARGUS_REDIS_ADDR` | `localhost:6379` | |
| `redis.password` | `ARGUS_REDIS_PASSWORD` | | |
| `detection.rules_dir` | `ARGUS_DETECTION_RULES_DIR` | `internal/rules/built-in` | Folder with the built-in rules |
| `auth.session.idle_timeout` | `ARGUS_AUTH_SESSION_IDLE_TIMEOUT` | `12h` | A login ends when it was not used for this long, at least `5m` |
| `auth.session.max_lifetime` | `ARGUS_AUTH_SESSION_MAX_LIFETIME` | `168h` | It ends after this long in any case |
| `auth.breach_check.url` | `ARGUS_AUTH_BREACH_CHECK_URL` | `https://api.pwnedpasswords.com/range/` | See [Passwords](#passwords) |
| `kairos.endpoint`, `kairos.timeout` | `ARGUS_KAIROS_ENDPOINT`, `ARGUS_KAIROS_TIMEOUT` | off, `500ms` | An external policy engine |
| `ingest.queue.capacity` | only the flag `--queue-capacity` | `100000` | Signals that can wait, only `argus ingest` |
| `storage.batch.size` | only the flag `--batch-size` | `500` | Signals per insert into ClickHouse, only `argus ingest` |
| `storage.batch.interval` | only the flag `--batch-interval` | `2s` | How long to wait for that many, only `argus ingest` |
| `logging.dev` | only the flag `--dev` | `false` | More verbose logs. `argus api` then also allows requests from the Vite server |
| | `ARGUS_JWT_PRIVATE_KEY_PEM`, `ARGUS_MFA_ENCRYPTION_KEY` | created | See [Secrets](#production) |

`argus api --help` and `argus ingest --help` list the flags. The passwords of Redis and the two keys have none, since other users of a computer can see command lines.

The same as a file:

```yaml
server:
  http:
    addr: "0.0.0.0:8080"
  public_url: "https://argus.example.com"
  trusted_proxies: ["10.0.0.5"]
database:
  postgres:
    dsn: "postgres://argus:PASSWORD@localhost:5432/argus?sslmode=disable"
  clickhouse:
    dsn: "clickhouse://argus:PASSWORD@localhost:9000/default"
redis:
  addr: "localhost:6379"
  password: "PASSWORD"
```

### Passwords

New passwords need 15 characters, at most 72 bytes, and must not be known from a breach. The service at `auth.breach_check.url` is asked with the first 5 characters of the SHA-1 hash. If it does not answer, the password is accepted and a warning logged. It can be a mirror with the same API; `https://` is required except on this machine.

---

## Secrets Management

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

### Requests from other sites

The server refuses with 403 whatever a page of another site sends, except for GET and HEAD, which change nothing. A page belongs to Argus if it comes from the address that the request goes to, or from `server.public_url`: set that if your proxy does not pass on the `Host` header. Programs that are not browsers are not affected. The server never allows other sites to read its answers.

The flag `--dev` makes an exception for the Vite development server at `http://localhost:5173` and `http://127.0.0.1:5173`. Do not use it for a server that others can reach.

### Rate limits

| Requests | Limit | Counted per |
|----------|-------|-------------|
| Login, MFA challenge, setup, accepting an invite | 5 a minute each | Client address |
| Refreshing a login | 30 a minute | Client address |
| Logout | 60 a minute | Client address |
| SQL queries, topology overview | 60 a minute each | User |

All addresses of an IPv6 /64 count as one client. Over the limit the answer is 429 with `Retry-After`. The counts are in Redis, so servers that use the same Redis share them. If it does not answer within half a second, each server counts by itself and tries Redis again every 5 seconds.

---

## Docker Compose

`docker-compose.yml` runs Argus with PostgreSQL, ClickHouse and Redis. It needs Docker Engine 28 or later and 8 GB of memory. The settings and passwords are in `.env` next to it; `.env.example` describes all of them. Without the passwords Compose refuses to start.

- `install.sh` (Linux, macOS) and `install.ps1` (Windows) download a release, write `.env` with random passwords that only you can read, and start Argus. Run them again to update: they never change an existing `.env`. The files are in `~/.argus`.
- In a clone, `./install.sh --local` builds and starts what is in the clone. With `--env-only` it only writes `.env`.

What can be reached by default: the dashboard with the API on port 8080, PostgreSQL and Redis, all from this computer only. ClickHouse has no port at all, since the queries of users can make it open connections. It is on a network of its own, from which it reaches neither the internet nor this computer. To look into it: `docker compose exec clickhouse sh -c 'clickhouse-client -u "$CLICKHOUSE_USER" --password "$CLICKHOUSE_PASSWORD"'`. For development, `docker-compose.dev.yml` opens it to this computer.

Back up the volumes `argus_postgres_data` (users, rules, incidents), `argus_clickhouse_data` (signals) and `argus_argus_data` (keys: without them users with MFA cannot log in), and `.env`.

**Changing passwords.** For ClickHouse, Redis and the SQL page, change `.env` and run `docker compose up -d`. PostgreSQL keeps the password with which its volume was created, so tell it the new one first. This command asks for it:

```bash
docker compose exec postgres psql -U argus -c '\password'
```

**Memory.** The costliest queries that the SQL page allows can take up to 5 GB in ClickHouse, together with what it stores at that time. `CLICKHOUSE_MEMORY` (default `6g`) is the most it can have. If it needs more, the kernel stops it, Docker starts it again, and signals of that moment can be lost. To give it much less, also turn the SQL page off, in `docker-compose.override.yml`:

```yaml
services:
  argus-server:
    environment:
      ARGUS_DATABASE_CLICKHOUSE_QUERY_DSN: ""
```

### Opening Argus to a network

Do not just change `ARGUS_BIND`: passwords and keys would cross the network unencrypted. Put a proxy with https on the same computer, and leave `ARGUS_BIND` at `127.0.0.1`.

1. Give the network of Argus a fixed address in `docker-compose.override.yml`. Take a range that you do not use elsewhere:

   ```yaml
   networks:
     default:
       ipam:
         config:
           - subnet: 172.31.250.0/24
             gateway: 172.31.250.1
   ```

2. Set in `.env`:

   ```bash
   ARGUS_PUBLIC_URL=https://argus.example.com
   ARGUS_TRUSTED_PROXIES=172.31.250.1
   ```

3. Run `docker compose down`, then `docker compose up -d --wait`.
4. Point the proxy to `http://127.0.0.1:8080`. It must pass on WebSockets and append the address of the client to `X-Forwarded-For`. With Caddy this is all:

   ```
   argus.example.com {
       reverse_proxy 127.0.0.1:8080
   }
   ```

Why the gateway: whatever connects to a published port from the same computer reaches Argus with the address of the Docker gateway. So Argus has to believe `X-Forwarded-For` from there, or all users share one allowance of 5 logins a minute, and one of them can lock out the others.

This is safe only as long as the port is bound to `127.0.0.1`. **Never trust the gateway with another `ARGUS_BIND`.** Docker Desktop gives the gateway address to clients from the network too, and Linux to some of them, so anybody could forge their address.

If you must open the port itself, in a network that you trust: `ARGUS_BIND=0.0.0.0`, `ARGUS_PUBLIC_URL=http://` and the address that users type, and no trusted proxies. On Linux Argus then sees the addresses of other computers. With Docker Desktop they all count as one client. Docker opens published ports past the rules of `ufw` and `firewalld`.

Until the first admin exists, the setup page asks for a code that is only in the log of the server, also when others can reach it.

---

## Health Check Endpoints

| Endpoint | Auth | Returns |
|----------|------|---------|
| `GET /health` | None | `{"status":"healthy"}` or `{"status":"degraded"}` |
| `GET /api/v1/health/details` | Any signed-in user | The status of each component |

Both return HTTP 200 as long as the server runs, also if a component is down, and answer within about 2 seconds. A result is used again for a second. Use `/health` as your load balancer health check.

The details look like this. The causes are in the server log.

```json
{
  "status": "degraded",
  "components": {
    "clickhouse": {"status": "healthy", "latency_ms": 54},
    "postgres":   {"status": "healthy", "latency_ms": 1},
    "redis":      {"status": "unhealthy", "error": "no answer in time"}
  }
}
```

The error is `unavailable`, `no answer in time`, or `not connected` if ClickHouse or Redis could not be reached when the server started. Restart the server in that case.

Redis degradation is non-fatal — ingest continues. ClickHouse degradation means signals cannot be persisted. If PostgreSQL goes away while the server runs, requests that need a login get 503 until it is back, those with a recently checked login after up to 30 seconds.

---

## API keys

Programs send signals with an API key in the `X-Argus-API-Key` header. Over gRPC, which only `argus ingest` offers, it is `authorization: Bearer <key>` in the metadata.

- A key is for one app, and has one or both of the scopes `signals:write` and `signals:read`. Creating an app gives you a first key that may send. Argus shows a key once and stores only its hash.
- Signals that name no app get the app of the key. If one signal in a request names another app, even if only letter case or spaces differ, Argus refuses the request with 403 and accepts none of it. Over gRPC the stream ends, and the error says how many signals had been accepted.
- A signal in a batch that is not valid JSON for a signal is rejected by itself, whatever app it may name. It is not stored.
- Numbers that are NaN or infinite are removed from signals before they are stored. The rest of the signal is kept. The metric `argus_signal_numbers_dropped_total` counts these numbers.
- A signal without a `timestamp` gets the time at which Argus received it. Signals are deleted 90 days after their timestamp.
- A signal whose `timestamp` is more than 90 days before or more than 24 hours after the time of the server is not valid and is not stored. The metric `argus_signals_dropped_total{reason="timestamp"}` counts these signals. If many are refused, check the clock of the sender.
- A signal may have at most 8 MB, with 16 bytes more counted for each element of a list or map. A larger one is not valid and is not stored. The metric `argus_signals_dropped_total{reason="too_large"}` counts these signals. The limits for a whole request still apply: 4 MB for `POST /v1/signals`, 10 MB for gRPC and OTLP.
- With OTLP the key decides the app too. The `service.name` of each trace is kept as the custom attribute `service.name`.
- A key with `signals:read` sees the signals of its own app, whatever `app_id` the request asks for.
- A key works only while the user it belongs to is active. After that user is deactivated or suspended, or the key is revoked, requests get 401 at once. A gRPC stream that is already open ends at the first signal more than 30 seconds after the last check of the key. If the user is reactivated, keys that were not revoked work again. A change of role does not end keys.
- The first key of an app belongs to the admin who created the app. To take a key over, rotate it. `GET /api/v1/apps/{id}/key` lists the keys of an app; those with `active: false` do not work because their owner is gone or not active. The new key belongs to whoever rotates it, and only the old one stops working.
- New apps have IDs of 2 to 63 characters: `a-z`, `0-9` and hyphens, but no hyphen at the start. Apps with other IDs from before this rule go on working.

| Status | gRPC | Meaning | What a sender should do |
|--------|------|---------|-------------------------|
| 207 | | Part of a batch was accepted; `errors` has the index and the reason for the others | Send again only those with `queue full`, and fix the rest |
| 400 | | The request, or every signal of the batch, is not valid | Fix the signals |
| 401 | `Unauthenticated` | No key, or one that does not work | Stop, and get a new key |
| 403 | `PermissionDenied` | The key lacks the scope, or a signal names another app | Stop, and fix the setup |
| 413 | `ResourceExhausted` | Over 4 MB or 10,000 signals for `/v1/signals`, or 10 MB for OTLP and gRPC | Send less at once |
| 429 | `ResourceExhausted` | Too many signals. Over HTTP nothing was accepted | Send all of it again later |
| 503 | `Unavailable` | Argus cannot reach its database to check the key | Try again later |

---

## Metrics

Prometheus metrics are at `/metrics` and `/metrics/ingest` on an address of their own, `server.metrics.addr`, and not on the port of the API. They need no login. By default only programs on the same machine can read them. To let Prometheus in from elsewhere, for example in a container, set an address such as `0.0.0.0:9091` and make sure that only Prometheus can reach the port. The same setting applies to `argus ingest`, whose default is `127.0.0.1:9092`.

The server does not start if the address is invalid or in use.

---

## The SQL page

Users with the role admin or analyst can query signals with SQL. The queries run as the ClickHouse user `argus_query`, which can only read the signal table. `deployments/clickhouse/users.d/argus.xml` creates that user; Docker Compose does so by itself. The page is off if `database.clickhouse.query_dsn` is not set.

- One `SELECT` at a time. Refused are `FORMAT`, `INTO OUTFILE`, `SETTINGS`, `WITH TOTALS` (use `ROLLUP`), query parameters, two columns of the same name, and functions that read from files, other servers or other tables.
- A query gets 200 MB of memory, all queries of the user together 600 MB, and at most 5000 rows are returned. `SELECT *` with `ORDER BY` can need more than that: name the columns, or add a small `LIMIT`. To sort a `UNION`, put it into a subquery.
- NaN and infinity are returned as null, decimals as text, and whole numbers above 2^53 are rounded.

Before you change the version of ClickHouse, run the test `TestQueryFunctions_MatchTheServer`: a new version can bring functions that reach the network or files.
