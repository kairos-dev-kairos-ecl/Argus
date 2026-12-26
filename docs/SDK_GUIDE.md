# Argus SDK Guide

Comprehensive guide for instrumenting applications with the Argus SDK.

## Overview

The Argus SDK provides signal emission capabilities for Python and TypeScript/Node.js applications. Signals are lightweight, asynchronous events that capture operational data across all 10 layers of an LLM system.

**Key Features:**
- Minimal overhead (<5ms p99 overhead)
- Fail-open behavior (drops signals, doesn't crash)
- Automatic trace correlation
- Layer and category-based organization
- Protobuf wire format for efficiency

## Installation

Neither SDK is published yet. For Python, run your program with a clone of this repository in `PYTHONPATH`, and install `protobuf>=6.31.1` and `httpx>=0.27`. For TypeScript, see [sdk/typescript/README.md](../sdk/typescript/README.md).

## API key

Argus refuses signals without an API key. A key is for one app and needs the scope `signals:write`: see [getting-started.md](getting-started.md). Keep it out of the code.

## Python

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

In code that is not async, use `with` in place of `async with`, and `emit_nowait`, `flush_sync` and `close_sync`.

| Argument | Default | |
|---|---|---|
| `base_url` | `http://localhost:8080` | |
| `api_key` | | Required by the server |
| `app_id` | that of the key | If given, it must be the one of the key |
| `environment` | `test` | |
| `timeout` | 30 s | For an answer of the server |
| `buffer_size` | 1000 | Signals that can wait. More are dropped |
| `batch_size` | 100 | Signals in one request |
| `flush_interval` | 0 s | How long to wait for a batch to fill up |
| `close_timeout` | 5 s | How long closing may take to send the rest |

## TypeScript

[sdk/typescript/README.md](../sdk/typescript/README.md) describes it.

## Layers and Categories

### 10-Layer LLM System Taxonomy

| Layer | Name | Purpose | Example Categories |
|-------|------|---------|-------------------|
| L1 | Hardware | GPU/TPU operations | memory.allocation, power.usage |
| L2 | Model Weights | Model loading/caching | weights.loading, cache.hit |
| L3 | Tokenizer | Tokenization | tokenization.encode, tokenization.decode |
| L4 | Transformer | Core neural computation | attention.forward, mha.compute |
| L5 | Output Decoding | Token generation | inference.completion, streaming.chunk |
| L6 | Safety | Safety filters | safety.check, jailbreak.detected |
| L7 | RAG Retrieval | Document retrieval | retrieval.search, reranking.applied |
| L8 | Agents | Agentic behavior | agent.planning, tool.call |
| L9 | API Gateway | API/network layer | http.request, grpc.call |
| L10 | Application | User-facing logic | business.logic, user.action |

### Common Categories

**Retrieval (L7):**
- `retrieval.search` - Vector/keyword search
- `retrieval.rerank` - Re-ranking results
- `retrieval.chunk_inject` - Injecting chunks

**Inference (L5, L8):**
- `inference.completion` - LLM completion
- `inference.streaming` - Streaming tokens
- `inference.chat_response` - Chat response

**Agent Actions (L8):**
- `agent.planning` - Creating a plan
- `agent.tool_selection` - Selecting tools
- `agent.tool_call` - Invoking tools

**Safety (L6):**
- `safety.check` - Safety evaluation
- `safety.violation` - Policy violation
- `safety.moderation` - Content moderation

## Decorator Pattern (Python)

The `@observe()` decorator automatically emits signals for function execution:

```python
from sdk import observe, Layer

# Async function
@observe(
    layer=Layer.L7_RAG_RETRIEVAL,
    category="retrieval.search",
    client=argus_client,
)
async def search_documents(query: str) -> List[str]:
    # Function automatically emits signal on entry/exit
    # Duration is measured automatically
    # Exceptions are caught and logged
    return results

# Sync function
@observe(
    layer=Layer.L10_APPLICATION,
    category="business.logic",
    client=argus_client,
)
def process_data(data: dict) -> dict:
    # Sync functions emit signals fire-and-forget
    return processed_data
```

**Features:**
- Duration measurement in milliseconds
- Automatic exception handling
- Fail-open (continues on error)
- Trace ID propagation
- Custom severity levels

## Middleware Pattern (TypeScript)

Express middleware automatically instruments HTTP requests:

```typescript
import { argusMiddleware, Layer } from '@argusxdr/sdk';

app.use(argusMiddleware({
  client: argusClient,
  layer: Layer.L9_API_GATEWAY,
  category: 'http.request',
  includeRequestBody: true,   // Include request body in signal
  includeResponseBody: true, // Include response body in signal
  excludePaths: ['/health', '/metrics'],
}));
```

**Captured Metrics:**
- HTTP method and path
- Response status code
- Request/response latency
- Request/response bodies (optional)

## When Argus is down

Emitting puts a signal into a buffer in memory and returns at once. A thread sends it, and tries again while the server cannot be reached or has no room. When the buffer is full, new signals are dropped. Your program does not wait and gets no exception.

`client.get_stats()` tells how many signals were sent and dropped. A key that does not work is logged, and the signals are lost.

## Trace Correlation

Trace IDs link signals across your system:

```python
# Auto-generate trace ID
trace_id = client.get_trace_id()

# Set custom trace ID (e.g., from upstream service)
client.set_trace_id("external-trace-123")

# Emit signal with trace ID
await client.emit_signal(
    layer=Layer.L5_OUTPUT_DECODING,
    category="inference.completion",
    trace_id=trace_id,  # Optional, auto-generated if not provided
)
```

## Layer-Specific Context

Each layer supports layer-specific context fields:

```python
# L5 (Output Decoding) context
await client.emit_signal(
    layer=Layer.L5_OUTPUT_DECODING,
    category="inference.completion",
    context={
        "operation": 1,  # GENERATION
        "input_tokens": 50,
        "output_tokens": 150,
        "finish_reason": "stop",
        "temperature": 0.7,
        "top_p": 1.0,
    }
)

# L7 (RAG Retrieval) context
await client.emit_signal(
    layer=Layer.L7_RAG_RETRIEVAL,
    category="retrieval.search",
    context={
        "operation": 1,  # VECTOR_SEARCH
        "query_text": "What is Argus?",
        "results_count": 10,
        "embedding_model": "sentence-transformers/all-MiniLM-L6-v2",
        "vector_index": "production-index",
        "context_window_pct": 85.0,
    }
)

# L8 (Agents) context
await client.emit_signal(
    layer=Layer.L8_AGENTS,
    category="tool_call.execution",
    context={
        "operation": 1,  # TOOL_CALL
        "tool_name": "web_search",
        "tool_provider": "google",
        "tool_arguments": {
            "query": "search term",
            "max_results": 10,
        },
        "tool_result": "Result JSON",
        "tool_latency_ms": 123.4,
        "step_number": 1,
        "total_steps": 3,
    }
)
```

## Performance Tuning

### Reduce Overhead

1. **Larger batches:**
   ```python
   client = ArgusClient(url, api_key=key, batch_size=500, flush_interval=1.0)
   ```

2. **Use sampling:**
   ```python
   import random
   if random.random() < 0.1:  # 10% sampling
       await client.emit_signal(...)
   ```

3. **Disable context capture:**
   ```python
   await client.emit_signal(
       layer=Layer.L5_OUTPUT_DECODING,
       category="inference.completion",
       # No context = faster
   )
   ```

### Monitor Overhead

```python
import time

# Measure overhead
start = time.time()
await client.emit_signal(layer=Layer.L5_OUTPUT_DECODING, category="test")
overhead_ms = (time.time() - start) * 1000
print(f"Signal overhead: {overhead_ms:.2f}ms")
```

## Troubleshooting

### Signals not appearing in Argus

1. **Check connection:**
   ```bash
   curl http://localhost:8080/health
   ```

2. **Check app_id:**
   - If you give the client an `app_id`, it must be the one of the key
   
3. **Check category spelling:**
   - Category must be lowercase with dots (e.g., `inference.completion`)

4. **Verify Argus is running:**
   - Open dashboard: http://localhost:8080

### High overhead

1. Check network latency to Argus
2. Increase flush interval
3. Reduce batch frequency or use sampling
4. Check CPU/memory usage

### Signals being dropped

1. Look at `client.get_stats()`
2. Increase buffer size
3. Reduce signal emission rate
4. Check Argus ingestion capacity

## Next Steps

- [Reference Applications](./REFERENCE_APPS.md) - See example apps
- [OpenTelemetry Integration](./OTEL_INTEGRATION.md) - OTEL bridge
- [Performance Baseline](./PERFORMANCE_BASELINE.md) - Benchmark results
- [Argus Dashboard](http://localhost:8080) - View signals

## Support

For issues, bugs, or feature requests:
- GitHub Issues: https://github.com/kairos-dev-kairos-ecl/Argus
