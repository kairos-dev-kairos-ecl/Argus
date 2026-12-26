# OpenTelemetry Integration

Convert OpenTelemetry spans to Argus signals.

## Overview

The OTEL integration allows you to:

1. Export traces from your application using the OpenTelemetry SDK
2. Pass the export requests to the OTLP receiver of this SDK, or send them to `argus ingest` itself
3. Automatically convert OTLP spans to Argus signals
4. Correlate signals across your LLM system

## Components

### OTLPToArgusConverter
Converts OTLP spans to ArgusSignal protobuf messages.

**Span Kind → Layer Mapping:**
- INTERNAL (1) → L8_AGENTS
- SERVER (2) → L7_RAG_RETRIEVAL
- CLIENT (3) → L9_API_GATEWAY
- PRODUCER (4) → L5_OUTPUT_DECODING
- CONSUMER (5) → L4_TRANSFORMER

### OTLPReceiver
Converts OTLP trace exports to Argus signals and sends them. It does not listen on a port.

**Features:**
- Batch processing (configurable batch size)
- Automatic periodic flushing
- Signals are kept and sent again when Argus is unreachable, see [the client](../python/README.md#fail-open-behavior)
- Support for span attributes mapping

### OTLPGRPCReceiver
The body of a TraceService, for a gRPC server of your own.

## Setup

```python
from sdk import ArgusClient
from sdk.otel import OTLPReceiver

async with ArgusClient("https://argus.example.com", api_key=api_key) as client:
    receiver = OTLPReceiver(client)
    await receiver.start_periodic_flush()

    # For each ExportTraceServiceRequest that your server gets, as a dict of its JSON form
    await receiver.process_trace_service_request(request)

    await receiver.shutdown()
```

### Which app the signals belong to

An API key is for one app, and Argus refuses signals that name another. So `service.name` is not used as the app: the app is `app_id` of the receiver, else that of the client, else that of the key. The name of the service is kept as the custom attribute `service.name` (layer L10) and, if the span has no `service.instance.id`, as the instance ID.

## Usage

### Span Attributes for Layer Mapping

Set these attributes on your spans to map to specific Argus layers:

```python
with tracer.start_as_current_span("search") as span:
    # Set layer explicitly
    span.set_attribute("argus.layer", 7)  # L7_RAG_RETRIEVAL
    span.set_attribute("argus.category", "retrieval.search")
    
    # Add layer-specific context
    span.set_attribute("retrieval.operation", 1)
    span.set_attribute("retrieval.query", "search term")
    span.set_attribute("retrieval.results_count", 10)
    span.set_attribute("retrieval.embedding_model", "sentence-transformers/all-MiniLM-L6-v2")
    
    # Service metadata
    span.set_attribute("service.name", "my-rag-service")
    span.set_attribute("service.version", "1.0.0")
    span.set_attribute("deployment.environment", "production")
```

### Span Attribute Reference

**Common Attributes:**
- `argus.layer` (int): Explicit layer override (1-10)
- `argus.category` (string): Signal category

**L5 (Output Decoding) Attributes:**
- `llm.operation` (int): Operation type
- `llm.input_tokens` (int): Input token count
- `llm.output_tokens` (int): Output token count
- `llm.finish_reason` (string): Finish reason
- `llm.temperature` (float): Temperature
- `llm.top_p` (float): Top-p value

**L7 (RAG Retrieval) Attributes:**
- `retrieval.operation` (int): Operation type
- `retrieval.query` (string): Query text
- `retrieval.results_count` (int): Number of results
- `retrieval.embedding_model` (string): Embedding model
- `retrieval.vector_index` (string): Vector index name

**L8 (Agents) Attributes:**
- `agent.operation` (int): Operation type
- `agent.tool_name` (string): Tool name
- `agent.tool_provider` (string): Tool provider
- `agent.tool_latency_ms` (float): Tool latency
- `agent.step_number` (int): Agent step number
- `agent.total_steps` (int): Total steps planned

**Service Attributes:**
- `service.name` (string): Name of the service, not the Argus app
- `service.version` (string): Application version
- `service.instance.id` (string): Instance ID
- `deployment.environment` (string): Environment (dev/staging/prod)

## Signal Conversion

### Example Span → Signal

**Input OTLP Span:**
```json
{
  "traceId": "abc123...",
  "spanId": "xyz789...",
  "name": "vector_search",
  "kind": 2,
  "startTimeUnixNano": 1704067200000000000,
  "endTimeUnixNano": 1704067200050000000,
  "attributes": [
    {"key": "argus.layer", "value": {"intValue": 7}},
    {"key": "argus.category", "value": {"stringValue": "retrieval.search"}},
    {"key": "retrieval.results_count", "value": {"intValue": 10}}
  ]
}
```

The times in this example are old. Argus refuses spans that started more than 90 days ago or more than 24 hours from now.

**Output ArgusSignal:**
```protobuf
signal_id: "1704067200000abc123xyz"
trace_id: "abc123..."
span_id: "xyz789..."
layer: 7  # L7_RAG_RETRIEVAL
category: "retrieval.search"
severity: 1  # INFO
timestamp: 1704067200.000
duration_ms: 50
context_l7 {
  operation: 1  # VECTOR_SEARCH
  results_count: 10
}
```

## Performance

- **Batch processing**: Configurable batch size (default 100 spans)
- **Periodic flushing**: Configurable interval (default 1 second)
- **Fail-open**: Continues accepting spans if Argus unreachable
- **Low overhead**: Minimal processing before converting to Argus format

## Troubleshooting

### Spans not appearing in Argus

1. Look at the log of the `sdk` logger: refused signals are reported there with the reason
2. Check that the API key is right, and that `app_id` is the app of the key or not set
3. Check that `argus.layer` or `argus.category` are set (or span kind will be used)
4. Ensure Argus signal endpoint is reachable

### Missing attributes in signals

- Verify span attributes are set before span completion
- Check attribute key names match expected format
- Some attributes may be dropped if invalid or truncated

## Integration with OpenTelemetry Collector

For production deployments, let the official OpenTelemetry Collector send to `argus ingest`, which takes OTLP over HTTP at `/v1/traces` with the same API keys (`argus api` does not):

```yaml
receivers:
  otlp:
    protocols:
      grpc:
        endpoint: 0.0.0.0:4317

processors:
  batch:
    send_batch_size: 100
    timeout: 10s

exporters:
  otlphttp:
    endpoint: https://argus-ingest.example.com
    headers:
      X-Argus-API-Key: ${env:ARGUS_API_KEY}

service:
  pipelines:
    traces:
      receivers: [otlp]
      processors: [batch]
      exporters: [otlphttp]
```

## References

- [OpenTelemetry Protocol](https://opentelemetry.io/docs/specs/otel/protocol/)
- [Trace Semantic Conventions](https://opentelemetry.io/docs/specs/semconv/trace/)
- [OpenTelemetry Python](https://opentelemetry.io/docs/instrumentation/python/)
