# Argus SDK for TypeScript/Node.js

Production-grade signal emission SDK for TypeScript and Node.js applications.

## Features

- **Minimal Overhead**: <5ms p99 overhead per signal
- **Fail-Open**: Never waits for Argus. Signals are kept in a bounded buffer and sent again
- **Middleware Pattern**: Automatic Express instrumentation
- **Async-First**: Promise-based, await-compatible
- **Trace Correlation**: Automatic trace ID propagation
- **10-Layer Coverage**: Full LLM system taxonomy support

## Installation

```bash
npm install @argusxdr/sdk
```

## API Key

Argus refuses signals without an API key. The first-run setup shows the first key, and each new app gets one. A key is for one app and needs the scope `signals:write`. Keep it out of the code, for example in an environment variable.

## Quick Start

```typescript
import { ArgusClient, Layer, Severity, argusMiddleware } from '@argusxdr/sdk';
import express from 'express';

const app = express();
const client = new ArgusClient({
  baseUrl: 'http://localhost:8080',
  apiKey: process.env.ARGUS_API_KEY,
  appVersion: '1.0.0',
});

await client.initialize();

// Use middleware for automatic instrumentation
app.use(argusMiddleware({ client, layer: Layer.L9_API_GATEWAY }));

// Or emit signals manually
app.post('/api/inference', async (req, res) => {
  const success = await client.emitSignal(
    Layer.L5_OUTPUT_DECODING,
    'inference.completion',
    Severity.INFO,
    {
      output_tokens: 150,
      input_tokens: 50,
      finish_reason: 'stop',
    }
  );
  res.json({ success });
});

app.listen(3000);
```

## Usage Patterns

### Express Middleware

```typescript
import { argusMiddleware, Layer } from '@argusxdr/sdk';

app.use(argusMiddleware({
  client: argusClient,
  layer: Layer.L9_API_GATEWAY,
  category: 'http.request',
  excludePaths: ['/health', '/metrics'],
}));
```

`includeRequestBody` and `includeResponseBody` add the first 1000 characters of the bodies. Only the context of layer `L10_APPLICATION` has room for them.

### Manual Signal Emission

```typescript
const success = await client.emitSignal(
  Layer.L8_AGENTS,
  'tool_call.execution',
  Severity.INFO,
  {
    tool_name: 'web_search',
    tool_result: '...',
    tool_latency_ms: 250,
  },
  125  // duration_ms
);

console.log(`Signal will be sent: ${success}`);
```

### With Trace Correlation

```typescript
// Set trace ID from request header
client.setTraceId(req.headers['x-trace-id'] as string);

// All subsequent signals use this trace ID
await client.emitSignal(Layer.L5_OUTPUT_DECODING, ...);
```

## Configuration

```typescript
const client = new ArgusClient({
  baseUrl: 'https://argus.example.com',
  apiKey: process.env.ARGUS_API_KEY, // X-Argus-API-Key
  appId: 'my-app',          // The app of the key. Leave it out and Argus fills it in
  appVersion: '1.0.0',
  environment: 'production',
  timeout: 30000,           // Milliseconds to wait for an answer
  bufferSize: 1000,         // Signals that can wait. More are dropped
  batchSize: 100,           // Signals in one request, at most
  flushInterval: 0,         // SECONDS to wait for a batch to fill up, not milliseconds
  closeTimeout: 5000,       // Milliseconds that close() may take to send the rest
});

await client.initialize();
// ...
await client.close(); // sends what still waits
```

If `appId` is not the app of the key, Argus refuses the signals with 403. Over plain `http` to another machine the key can be read on the way: the SDK warns about that. Use `https`.

Context fields that the layer does not have are left out, and logged once. For `L10_APPLICATION` they go into the custom attributes.

## Buffering

The client has a buffer of its own. `await client.flush()` waits until Argus has answered for all signals so far, and `client.getStats()` counts what was taken and dropped. Signals that are built already go to `client.sendSignals(signals)`. With a buffer of your own:

```typescript
import { SignalBuffer } from '@argusxdr/sdk';

const buffer = new SignalBuffer(
  1000,   // max_size
  1.0     // flush_interval_seconds
);

await buffer.add(signal);
await buffer.startAutoFlush((signals) => client.sendSignals(signals));

// Monitor drops
const drops = buffer.getDropCounter();
```

## Fail-Open Behavior

`emitSignal` puts the signal into the buffer and returns at once. It gives `false` only if the signal is dropped, not if Argus is down.

| What happens | What the SDK does |
|---|---|
| Argus cannot be reached, or answers 429, 502, 503 or 504 | Keeps the signals and sends them again. The waits grow from about 1 second to 1 minute and are random. `Retry-After` is honoured, up to an hour |
| Argus refuses the signals (400, 401, 403, 413 and others) | Drops them and logs the reason once |
| Argus refuses some signals (207) | Drops only those and logs them. Those for which it had no room are sent again |
| The buffer is full (1000 signals or 32 MB) | Drops new signals and logs that at most once a minute |

**At the end of the program, call `await client.close()`.** Waiting signals do not keep Node running. Without `close()` they are lost, without a message, if the program ends while Argus is down or while a batch fills up. `process.exit()` always loses them, so close the client before it. In a serverless function, call `await client.flush()` before you return.

Before `initialize()`, signals are dropped, and the console says so once.

Messages go to the console and never have the key in them.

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

```typescript
const start = Date.now();
await client.emitSignal(Layer.L5_OUTPUT_DECODING, 'test');
const overhead = Date.now() - start;
console.log(`Overhead: ${overhead}ms`);
```

**Target: <5ms p99 overhead**

## Testing

Run tests:

```bash
npm install
npm test
```

`tests/server.test.ts` needs a real server and is skipped without one. `sdk/tests/with_server.py` starts one:

```bash
uv run --no-project ../tests/with_server.py node node_modules/jest/bin/jest.js tests/server.test.ts
```

## API Reference

### ArgusClient

```typescript
class ArgusClient {
  constructor(config?: ClientConfig)
  constructor(
    baseUrl?: string,
    appId?: string,
    appVersion?: string,
    sdkVersion?: string,
    environment?: string,
    timeout?: number,
    apiKey?: string
  )

  async initialize(): Promise<void>
  async close(): Promise<void>

  async emitSignal(
    layer: Layer,
    category: string,
    severity?: Severity,
    context?: SignalContext,
    durationMs?: number,
    traceId?: string,
    parentSpanId?: string,
  ): Promise<boolean>

  async sendSignals(signals: ArgusSignal[]): Promise<number>
  async flush(timeout?: number): Promise<boolean>
  getStats(): BufferStats

  setTraceId(traceId: string): void
  getTraceId(): string
}
```

### Middleware

```typescript
function argusMiddleware(options?: ArgusMiddlewareOptions): any
```

**Options:**
```typescript
interface ArgusMiddlewareOptions {
  client?: ArgusClient
  layer?: Layer
  category?: string
  severity?: Severity
  excludePaths?: string[]
  includeRequestBody?: boolean
  includeResponseBody?: boolean
}
```

## Examples

See `apps/` directory for complete examples:

- `rag-app/`: RAG pipeline (retrieval + inference)
- `agent-app/`: Agentic decision-making with tools
- `chatbot-app/`: Multi-turn conversation

All apps can be easily ported to TypeScript.

## Documentation

- [SDK Guide](../../docs/SDK_GUIDE.md) - Comprehensive guide
- [Reference Apps](../../docs/REFERENCE_APPS.md) - Example implementations
- [OTEL Integration](../../docs/OTEL_INTEGRATION.md) - OpenTelemetry bridge

## Support

- Issues: https://github.com/argusxdr/argus/issues
- Chat: https://discord.gg/argusxdr (community)

## License

Apache 2.0
