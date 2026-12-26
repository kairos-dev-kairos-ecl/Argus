/**
 * Functions for the endpoints with signals, traces, queries and alerts. What they have
 * in common, such as tokens and errors, is in http.ts.
 */

import { request as httpRequest } from './http'
import { ApiError } from './types'
import type {
  SignalsRequest,
  SignalsResponse,
  LayerStatusResponse,
  TraceResponse,
  QueryRequest,
  QueryResponse,
  AlertsResponse,
  AggregationsResponse,
} from './types'
import type { Detection, Span } from '../types'

// ============================================================================
// SIGNALS API
// ============================================================================

/**
 * Fetch signals with optional filters and pagination.
 *
 * @param request - Filter and pagination parameters
 * @returns Paginated signals list with next cursor
 * @throws ApiError on failure
 *
 * Endpoint: GET /v1/signals?{params}
 */
export async function getSignals(request: SignalsRequest = {}): Promise<SignalsResponse> {
  const params = new URLSearchParams()

  if (request.app_id) params.set('app_id', request.app_id)
  if (request.layer) params.set('layer', String(request.layer))
  if (request.category) params.set('category', request.category)
  if (request.severity) params.set('severity', String(request.severity))
  if (request.start) params.set('start', request.start)
  if (request.end) params.set('end', request.end)
  if (request.cursor) params.set('cursor', request.cursor)
  if (request.limit) params.set('limit', String(request.limit))

  const queryString = params.toString()
  const url = queryString ? `/v1/signals?${queryString}` : '/v1/signals'

  return httpRequest<SignalsResponse>(url)
}

// ============================================================================
// LAYER STATUS API
// ============================================================================

/**
 * Fetch layer status summary across 10-layer system.
 *
 * @returns Layer status with signal counts and health indicators
 * @throws ApiError on failure
 *
 * Endpoint: GET /api/v1/layers/status
 */
export async function getLayerStatus(): Promise<LayerStatusResponse> {
  return httpRequest<LayerStatusResponse>('/api/v1/layers/status')
}

// ============================================================================
// TRACE API
// ============================================================================

/** A trace as the server has it: its spans are signals. */
interface ServerTrace {
  trace_id: string
  spans: Span[] | null
  detections: Detection[] | null
  duration_ms: number
}

/**
 * Fetch complete trace with spans and detections.
 *
 * @param traceId - Trace identifier (UUID)
 * @returns Trace with all spans and correlated detections
 * @throws ApiError on failure (404 if trace not found)
 *
 * Endpoint: GET /api/v1/traces/{traceId}
 */
export async function getTrace(traceId: string): Promise<TraceResponse> {
  if (!traceId) {
    throw new ApiError(400, null, 'Trace ID is required')
  }
  const trace = await httpRequest<ServerTrace>(`/api/v1/traces/${encodeURIComponent(traceId)}`)
  return {
    trace_id: trace.trace_id,
    duration_ms: trace.duration_ms,
    detections: trace.detections ?? [],
    spans: (trace.spans ?? []).map((span) => ({
      span_id: span.signal_id,
      parent_span_id: span.parent_signal_id,
      name: span.message,
      start_ms: Date.parse(span.start_time),
      duration_ms: span.duration_ms,
      layer: Number(/^L(\d+)_/.exec(span.layer)?.[1] ?? 0), // such as L5_OUTPUT
      layer_name: span.layer,
      category: span.message,
    })),
  }
}

// ============================================================================
// QUERY API
// ============================================================================

/**
 * Execute ClickHouse SQL-like query.
 *
 * @param request - Query string
 * @returns Query results with execution metadata
 * @throws ApiError on failure (syntax error, timeout, permission denied)
 *
 * Endpoint: POST /api/v1/query
 */
export async function executeQuery(request: QueryRequest): Promise<QueryResponse> {
  if (!request.query) {
    throw new ApiError(400, null, 'Query string is required')
  }

  return httpRequest<QueryResponse>('/api/v1/query', {
    method: 'POST',
    body: { sql: request.sql ?? request.query },
  })
}

// ============================================================================
// ALERTS API
// ============================================================================

/**
 * Fetch alerts (detections) with pagination.
 *
 * @param limit - Page size (default 50)
 * @param offset - Pagination offset (default 0)
 * @returns Paginated alerts list
 * @throws ApiError on failure
 *
 * Endpoint: GET /api/v1/alerts?limit={limit}&offset={offset}
 */
export async function getAlerts(
  limit: number = 50,
  offset: number = 0
): Promise<AlertsResponse> {
  const params = new URLSearchParams()
  params.set('limit', String(limit))
  params.set('offset', String(offset))

  return httpRequest<AlertsResponse>(`/api/v1/alerts?${params.toString()}`)
}

// ============================================================================
// AGGREGATIONS API
// ============================================================================

/**
 * Fetch aggregated signal counts by layer.
 *
 * @returns Map of layer names to signal counts
 * @throws ApiError on failure
 *
 * Endpoint: GET /api/v1/aggregations/by-layer
 */
export async function getAggregationsByLayer(): Promise<AggregationsResponse> {
  return httpRequest<AggregationsResponse>('/api/v1/aggregations/by-layer')
}

/**
 * Fetch aggregated signal counts by model.
 *
 * @returns Map of model identifiers to signal counts
 * @throws ApiError on failure
 *
 * Endpoint: GET /api/v1/aggregations/by-model
 */
export async function getAggregationsByModel(): Promise<AggregationsResponse> {
  return httpRequest<AggregationsResponse>('/api/v1/aggregations/by-model')
}

/**
 * Generic aggregation fetcher for flexibility.
 * For MVP, returns mock data if endpoint not yet implemented.
 *
 * @param type - Aggregation type ('by-layer' | 'by-model')
 * @returns Aggregation data
 * @throws ApiError on failure
 */
export async function getAggregations(
  type: 'by-layer' | 'by-model'
): Promise<Record<string, number>> {
  if (type === 'by-layer') {
    return getAggregationsByLayer()
  } else if (type === 'by-model') {
    return getAggregationsByModel()
  }

  throw new ApiError(400, null, `Unknown aggregation type: ${type}`)
}

// ============================================================================
// HEALTH CHECK
// ============================================================================

/**
 * Check backend connectivity.
 *
 * @returns True if backend is healthy
 * @throws ApiError if backend is unreachable
 *
 * Endpoint: GET /health
 */
export async function healthCheck(): Promise<boolean> {
  try {
    const response = await fetch('/health', {
      method: 'GET',
      credentials: 'include',
    })
    return response.ok
  } catch {
    console.warn('Health check failed - backend may be offline')
    return false
  }
}
