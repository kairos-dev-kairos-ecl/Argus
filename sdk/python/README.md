# Argus SDK for Python

Production-grade signal emission SDK for Python applications.

## Features

- **Minimal Overhead**: <5ms p99 overhead per signal
- **Fail-Open**: Never waits for Argus. Signals are kept in a bounded buffer and sent again
- **Decorator Pattern**: Simple `@observe()` for automatic instrumentation
- **Async-First**: Built on asyncio
- **Trace Correlation**: Automatic trace ID propagation
- **10-Layer Coverage**: Full LLM system taxonomy support

## Installation

The SDK is the directory `sdk/` of this repository. Put the repository on `PYTHONPATH` and install what it needs:

```bash
pip install httpx "protobuf>=6.31.1"
```

## API Key

Argus refuses signals without an API key. The first-run setup shows the first key, and each new app gets one. A key is for one app and needs the scope `signals:write`. Keep it out of the code, for example in an environment variable.

## Quick Start

```python
import asyncio
import os
from sdk import ArgusClient, Layer, observe, Severity

# Initialize client
client = ArgusClient(
    base_url="http://localhost:8080",
    api_key=os.environ["ARGUS_API_KEY"],
    app_version="1.0.0",
)

# Use decorator for automatic instrumentation
@observe(
    layer=Layer.L5_OUTPUT_DECODING,
    category="inference.completion",
    client=client,
)
async def generate_response(prompt: str) -> str:
    return "Generated response"

# Or emit signals manually
async def main():
    async with client:
        await generate_response("Hello")
        success = await client.emit_signal(
            layer=Layer.L5_OUTPUT_DECODING,
            category="inference.completion",
            severity=Severity.HIGH,
            context={
                "output_tokens": 150,
                "input_tokens": 50,
                "finish_reason": "stop",
            }
        )
        print(f"Signal will be sent: {success}")

asyncio.run(main())
```

## Usage Patterns

### Async Function with Decorator

```python
from sdk import observe, Layer, Severity

@observe(
    layer=Layer.L7_RAG_RETRIEVAL,
    category="retrieval.search",
    severity=Severity.INFO,
    client=argus_client,
)
async def search_documents(query: str) -> List[str]:
    # Duration is measured automatically
    # Exceptions are caught and emitted as HIGH severity
    results = await db.search(query)
    return results
```

### Manual Signal Emission

```python
async with ArgusClient("https://argus.example.com", api_key=api_key) as client:
    await client.emit_signal(
        layer=Layer.L8_AGENTS,
        category="tool_call.execution",
        severity=Severity.INFO,
        context={
            "tool_name": "web_search",
            "tool_result": "...",
            "tool_latency_ms": 250,
        },
        duration_ms=125,
    )
```

### With Trace Correlation

```python
# Set trace ID from upstream
client.set_trace_id(request.headers.get("x-trace-id"))

# All subsequent signals use this trace ID
await client.emit_signal(layer=Layer.L5_OUTPUT_DECODING, ...)
```

## Configuration

```python
client = ArgusClient(
    base_url="http://localhost:8080",  # Argus endpoint
    api_key=api_key,                   # X-Argus-API-Key
    app_id="my-app",                   # The app of the key. Leave it out and Argus fills it in
    app_version="1.0.0",               # Semantic version
    sdk_version="0.1.0",               # (auto-detected)
    environment="production",          # dev/staging/prod
    timeout=30.0,                      # Seconds to wait for an answer
    buffer_size=1000,                  # Signals that can wait. More are dropped
    batch_size=100,                    # Signals in one request, at most
    flush_interval=0.0,                # Seconds to wait for a batch to fill up
    close_timeout=5.0,                 # Seconds to send the rest when the client closes
)
```

If `app_id` is not the app of the key, Argus refuses the signals with 403. Over plain `http` to another machine the key can be read on the way: the SDK warns about that. Use `https`.

Context fields that the layer does not have are left out, and logged once. For `L10_APPLICATION` they go into the custom attributes.

## Buffering

The client has a buffer of its own. `await client.flush()` waits until Argus has answered for all signals so far, and `client.get_stats()` counts what was taken and dropped. In code that is not async, use `client.emit_nowait(...)`, from any thread.

Signals that are built already go to `client.send_signals(signals)`. With a buffer of your own:

```python
from sdk import SignalBuffer

buffer = SignalBuffer(
    max_size=1000,              # Max signals before drop
    flush_interval_seconds=1.0, # Auto-flush interval
)

# Signals are buffered and flushed periodically
await buffer.start_auto_flush(client.send_signals)
await buffer.add(signal)

# Monitor drops
drops = buffer.get_drop_counter()
```

## Fail-Open Behavior

`emit_signal` puts the signal into the buffer and returns at once. It returns `False` only if the signal is dropped, not if Argus is down.

| What happens | What the SDK does |
|---|---|
| Argus cannot be reached, or answers 429, 502, 503 or 504 | Keeps the signals and sends them again. The waits grow from about 1 second to 1 minute and are random. `Retry-After` is honoured, up to an hour |
| Argus refuses the signals (400, 401, 403, 413 and others) | Drops them and logs the reason once |
| Argus refuses some signals (207) | Drops only those and logs them. Those for which it had no room are sent again |
| The buffer is full (1000 signals or 32 MB) | Drops new signals and logs that at most once a minute |

A thread of the client does the sending, so `emit_signal` works from any thread and any event loop. When the program ends, waiting signals are sent for `close_timeout` at most (5 seconds), and the log says how many were lost. That does not happen if the program is killed or ends with `os._exit()`. In a serverless function, call `await client.flush()` before you return. After a fork, the child sends only its own signals.

The decorators send the first 1000 characters of an exception's text. Do not put secrets into exceptions.

Messages go to the `sdk` logger and never have the key in them. For a test that needs the answer of the server, `emit_signal_json` waits for it and returns whether the signal was accepted. It does not try again.

## Supported Layers

| Layer | Name | Example Categories |
|-------|------|-------------------|
| L1 | Hardware | memory, power |
| L2 | Model Weights | loading, caching |
| L3 | Tokenizer | encode, decode |
| L4 | Transformer | attention, mha |
| L5 | Output Decoding | completion, streaming |
| L6 | Safety | check, violation |
| L7 | RAG Retrieval | search, rerank |
| L8 | Agents | planning, tool_call |
| L9 | API Gateway | http, grpc |
| L10 | Application | business_logic, user_action |

## Performance

Benchmark your application:

```python
import time

start = time.time()
await client.emit_signal(layer=Layer.L5_OUTPUT_DECODING, category="test")
overhead_ms = (time.time() - start) * 1000
print(f"Overhead: {overhead_ms:.2f}ms")
```

**Target: <5ms p99 overhead**

## Testing

Run tests:

```bash
pip install pytest pytest-asyncio httpx protobuf
python -m pytest sdk/tests
```

Tests in `sdk/tests/test_server.py` need a real server and are skipped without one. This builds and starts one, with databases of its own on the servers in `ARGUS_TEST_POSTGRES_DSN` and `ARGUS_TEST_CLICKHOUSE_DSN`:

```bash
uv run --no-project sdk/tests/with_server.py python -m pytest sdk/tests/test_server.py
```

## API Reference

### ArgusClient

```python
class ArgusClient:
    def __init__(
        self,
        base_url: str = "http://localhost:8080",
        app_id: Optional[str] = None,
        app_version: str = "0.1.0",
        sdk_version: str = "0.1.0",
        environment: str = "test",
        timeout: float = 30.0,
        api_key: Optional[str] = None,
        buffer_size: int = 1000,
        batch_size: int = 100,
        flush_interval: float = 0.0,
        close_timeout: float = 5.0,
    ) -> None

    async def emit_signal(
        self,
        layer: Layer,
        category: str,
        severity: Severity = Severity.INFO,
        context: Optional[Dict[str, Any]] = None,
        duration_ms: Optional[float] = None,
        trace_id: Optional[str] = None,
        parent_span_id: Optional[str] = None,
    ) -> bool

    def emit_nowait(self, ...) -> bool       # as emit_signal, for code that is not async
    async def emit_signal_json(self, ...) -> bool  # waits for the answer
    async def send_signals(self, signals: Iterable[ArgusSignal]) -> int
    async def flush(self, timeout: float = 5.0) -> bool
    def get_stats(self) -> BufferStats

    def set_trace_id(self, trace_id: str) -> None
    def get_trace_id(self) -> str
```

### @observe Decorator

```python
@observe(
    layer: Layer,
    category: str,
    severity: Severity = Severity.INFO,
    client: Optional[ArgusClient] = None,
)
```

## Examples

See `apps/` directory for complete examples:

- `rag-app/`: RAG pipeline (retrieval + inference)
- `agent-app/`: Agentic decision-making with tools
- `chatbot-app/`: Multi-turn conversation

## Documentation

- [SDK Guide](../../docs/SDK_GUIDE.md) - Comprehensive guide
- [Reference Apps](../../docs/REFERENCE_APPS.md) - Example implementations
- [OTEL Integration](../../docs/OTEL_INTEGRATION.md) - OpenTelemetry bridge

## Support

- Issues: https://github.com/argusxdr/argus/issues
- Chat: https://discord.gg/argusxdr (community)

## License

Apache 2.0
