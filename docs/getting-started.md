# Getting Started with Argus XDR

This guide gets you from zero to a running Argus instance with real signals flowing through it in under 15 minutes.

---

## Step 1 — Install

**Linux / macOS:**
```bash
curl -fsSL https://raw.githubusercontent.com/kairos-dev-kairos-ecl/Argus/main/install.sh | sh
```

**Windows (PowerShell):**
```powershell
irm https://raw.githubusercontent.com/kairos-dev-kairos-ecl/Argus/main/install.ps1 | iex
```

Both need Docker Engine 28 or later with Compose, and 8 GB of memory. They start Argus with its databases and write random passwords to `~/.argus/.env`. Run them again to update.

**From a clone,** this builds and starts what is in it:
```bash
git clone https://github.com/kairos-dev-kairos-ecl/Argus.git
cd Argus
./install.sh --local      # Windows: .\install.ps1 -Local
```

The installer waits until everything runs, and says where. To check later:

```bash
curl http://localhost:8080/health
# → {"status":"healthy"}
```

`degraded` means that one of the databases does not answer. `docker compose logs argus-server` says which, and why.

---

## Step 2 — Create the admin and the first API key

Open `http://localhost:8080/setup`. It asks for a code, so that a stranger who finds the server first cannot become its admin. The code is in the log. In the folder with `docker-compose.yml` (`~/.argus`, or your clone):

```bash
docker compose logs argus-server | grep setup_code | tail -n 1
```

- Every start makes a new code, and only the latest one works.
- Each server has its own code. If several share a database, start one, finish setup there, and then start the others.
- Setup ends as soon as there is a user, also if you create the first admin with `docker compose exec argus-server argus users create <email> <name> --role admin`.

Setup also creates your first app and an API key that may send its signals. The key is shown once:

```bash
export ARGUS_API_KEY=argus_sk_...
```

For another app, add it on the page Apps. It gets a key of its own. A key that may read signals comes from `POST /api/v1/api-keys`: see the route table in [CLAUDE.md](../CLAUDE.md#route-prefix-map).

---

## Step 3 — Send a signal

```bash
curl -X POST http://localhost:8080/v1/signals \
  -H "X-Argus-API-Key: $ARGUS_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "signal_id": "sig-001",
    "trace_id":  "trace-test-001",
    "layer":     "L5_OUTPUT_DECODING",
    "category":  "inference.completion",
    "severity":  "INFO"
  }'
# → {"accepted":1,"rejected":0}
```

The server takes the app from the key. If you name an app in `source.app_id`, it must be the one of the key.

### Python

```python
import asyncio
import os

from sdk import ArgusClient, Layer, Severity

async def main():
    async with ArgusClient("http://localhost:8080", api_key=os.environ["ARGUS_API_KEY"]) as client:
        await client.emit_signal(
            layer=Layer.L5_OUTPUT_DECODING,
            category="inference.completion",
            severity=Severity.INFO,
            context={"input_tokens": 128, "output_tokens": 64, "finish_reason": "stop"},
            duration_ms=320,
        )

asyncio.run(main())
```

There is no package on PyPI yet. Run this in a clone, after `pip install "protobuf>=6.31.1" "httpx>=0.27"`. Signals are sent in the background, and closing the client sends the rest. If Argus is down, your program goes on.

More about both SDKs is in [SDK_GUIDE.md](SDK_GUIDE.md).

---

## Step 4 — Look at it

Log in at `http://localhost:8080`. The page Telemetry shows new signals as they arrive, and Traces those that belong together. It can take 2 seconds until a signal is stored.

In a program, read signals with a key that has the scope `signals:read`:

```bash
curl -H "X-Argus-API-Key: $ARGUS_READ_KEY" "http://localhost:8080/v1/signals"
```

For the terminal there is `argus tui`, which the installer has put on your computer. Press `?` in it for the keys.

---

## Common Issues

### `{"accepted":0,"rejected":N}` on ingest

Check the server logs:
```bash
docker compose logs argus-server | grep WARN
```

Common causes:
- Missing required fields (`signal_id`, `trace_id`, `layer`, `category`)
- `timestamp` format must be RFC3339 (`2026-05-18T10:00:00Z`), and at most 90 days old
- Enum fields use proto value names: `"INTERNAL"` not `"DATA_CLASSIFICATION_INTERNAL"`

### 403 on `/v1/signals`

The key lacks the scope `signals:write`, or the signal names another app than that of the key.

### 403 on `/api/v1/auth/login`

CSRF protection requires a double-submit cookie. Fetch the CSRF token first:

```bash
# Step 1 — get CSRF token (sets cookie, returns header)
curl -c cookies.txt -v http://localhost:8080/api/v1/auth/csrf-token 2>&1 | grep X-CSRF-Token
# X-CSRF-Token: <token>

# Step 2 — login with both cookie and header
curl -b cookies.txt -X POST http://localhost:8080/api/v1/auth/login \
  -H "X-CSRF-Token: <token>" \
  -H "Content-Type: application/json" \
  -d '{"email":"admin@example.com","password":"yourpassword"}'
```

### Signals not appearing in the dashboard

- Signals flush to ClickHouse every 2 seconds — wait briefly after ingesting
- Check `app_id` filter in the dashboard matches `source.app_id` in your signals
- Verify the time range filter includes your signal's timestamp

---

## Next Steps

- **Architecture:** How Argus processes signals end to end → `docs/architecture.md`
- **Signal taxonomy:** Full reference for all 11 layers → `docs/signal-taxonomy.md`
- **Configuration:** All config options, environment variables, secrets → `docs/configuration.md`
- **Security:** Roles, upgrades, known gaps → `docs/security.md`
- **Contributing:** How to submit changes → `docs/contributing.md`
