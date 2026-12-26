/**
 * The context of a signal in the form that the server takes
 */

import { SignalContext } from './types';

// s: string, f: float, b: bool, i: int32, l: int64, m: map of strings, [x]: list
type Kind = 's' | 'f' | 'b' | 'i' | 'l' | 'm' | [Kind] | { [field: string]: Kind };

/** The fields of proto/argus/v1/signal.proto for each layer; 11 is L_DECISION. */
export const contextFields: { [layer: number]: { [field: string]: Kind } } = {
  1: {
    cpu_usage_pct: 'f', memory_used_mb: 'f', memory_total_mb: 'f', gpu_utilization_pct: 'f', gpu_memory_used_mb:
    'f', gpu_memory_total_mb: 'f', gpu_temperature_c: 'f', gpu_power_draw_w: 'f', gpu_count: 'i', gpu_model:
    's', disk_read_mbps: 'f', disk_write_mbps: 'f', net_rx_mbps: 'f', net_tx_mbps: 'f', cpu_steal_pct: 'f',
    load_avg_1m: 'f', load_avg_5m: 'f', load_avg_15m: 'f', open_file_descriptors: 'i', thread_count: 'i',
    host_id: 's', instance_type: 's', process_cpu_pct: 'f', process_memory_mb: 'f',
  },
  2: {
    model_id: 's', model_family: 's', model_version: 's', model_hash: 's', quantization: 's', parameter_count:
    'l', model_size_gb: 'f', load_time_ms: 'f', vram_allocated_gb: 'f', ram_allocated_gb: 'f', precision: 's',
    backend: 's', adapter_id: 's', adapter_hash: 's', weights_verified: 'b', weights_load_latency_ms: 'f',
    layers_offloaded: 'i', device_map: 's',
  },
  3: {
    input_tokens: 'i', output_tokens: 'i', total_tokens: 'i', tokenizer_id: 's', tokenizer_version: 's',
    encoding_time_ms: 'f', decoding_time_ms: 'f', context_window_size: 'i', context_utilization_pct: 'f',
    truncated_tokens: 'i', truncated: 'b', chat_template: 's', bos_token: 's', avg_token_length: 'f',
    unique_token_count: 'i', token_entropy: 'f', special_token_count: 'i', encoding_name: 's', vocab_size: 'i',
    compression_ratio: 'f', oov_rate: 'f', has_special_tokens: 'b',
  },
  4: {
    kv_cache_used_mb: 'f', kv_cache_total_mb: 'f', kv_cache_hit_rate: 'f', num_heads: 'i', num_layers: 'i',
    attention_entropy_mean: 'f', attention_entropy_max: 'f', attention_entropy_min: 'f', prefill_time_ms: 'f',
    decode_time_ms: 'f', batch_size: 'i', sequence_length: 'i', throughput_tokens_per_sec: 'f',
    memory_bandwidth_gbps: 'f', flash_attention: 'b', paged_attention: 'b', speculative_tokens: 'i',
    speculation_accept_rate: 'f', context_length_used: 'i', active_sequences: 'i', flops_utilized: 'f',
    attention_implementation: 's', compute_dtype: 's',
  },
  5: {
    operation: 'i', output_tokens: 'i', input_tokens: 'i', total_tokens: 'i', finish_reason: 's', temperature:
    'f', top_p: 'f', logprobs: [{ token: 's', logprob: 'f', top_alternatives: [{ token: 's', logprob: 'f' }] }],
    mean_logprob: 'f', min_logprob: 'f', entropy_mean: 'f', entropy_variance: 'f', ttft_ms: 'f', tps: 'f',
    top_k: 'i', min_p: 'f', repetition_penalty: 'f', presence_penalty: 'f', frequency_penalty: 'f', seed: 'l',
    stop_sequences: ['s'], output_repetition_score: 'f', distinct_ngrams_ratio: 'f', truncated: 'b',
    finish_reason_detail: 's',
  },
  6: {
    safety_score: 'f', safe: 'b', action_taken: 's', classifier_id: 's', category_scores: [{ category: 's',
    score: 'f', flagged: 'b' }], toxicity_score: 'f', bias_score: 'f', policy_id: 's', policy_version: 's',
    policy_violated: 'b', violation_type: 's', redaction_method: 's', redacted_tokens: 'i', evaluation_time_ms:
    'f', input_language: 's', language_confidence: 'f', jailbreak_detected: 'b', jailbreak_score: 'f',
    prompt_injection_detected: 'b', prompt_injection_score: 'f', pii_types_detected: 's', pii_redacted: 'b',
  },
  7: {
    operation: 'i', query_text: 's', query_embedding: ['f'], results_count: 'i', results_scores: ['f'],
    top_chunk_source: 's', context_window_pct: 'f', embedding_model: 's', vector_index: 's', reranker_applied:
    'b', reranker_delta: 'f', latency_breakdown: { embedding_ms: 'f', search_ms: 'f', rerank_ms: 'f' },
    query_cache_hit: 'b', query_cache_key: 's', citations_used: 'i', citation_overlap_score: 'f', index_name:
    's', index_type: 's', index_document_count: 'l', index_freshness_hours: 'f', reranker_score: 'f',
    reranker_model: 's', hybrid_search: 'b', sparse_weight: 'f', dense_weight: 'f',
  },
  8: {
    operation: 'i', tool_name: 's', tool_provider: 's', tool_arguments: 'm', tool_result: 's', tool_error: 's',
    tool_latency_ms: 'f', step_number: 'i', total_steps: 'i', permissions_used: ['s'], permissions_requested:
    ['s'], data_flow_tags: ['s'], task_id: 's', parent_task_id: 's', task_depth: 'i', subtask_count: 'i',
    memory_operation: 's', memory_items_read: 'i', memory_items_written: 'i', code_language: 's', code_executed:
    'b', code_exit_code: 'i', code_execution_time_ms: 'f', sandboxed: 'b', capabilities_used: ['s'],
    orchestrator_type: 's',
  },
  9: {
    method: 's', path: 's', status_code: 'i', latency_ms: 'f', client_ip: 's', user_agent: 's', api_key_id: 's',
    api_version: 's', request_size_bytes: 'l', response_size_bytes: 'l', cache_hit: 'b', cache_key: 's',
    rate_limit_remaining: 'f', rate_limit_reset_ms: 'f', rate_limited: 'b', auth_method: 's', authenticated:
    'b', client_id: 's', request_id: 's', upstream_id: 's', upstream_latency_ms: 'f', ssl_terminated: 'b',
    protocol: 's', region: 's', endpoint_alias: 's',
  },
  10: {
    user_id: 's', session_id: 's', conversation_id: 's', event_type: 's', component: 's', action: 's',
    feature_id: 's', ab_variant: 's', request_retry_count: 'i', client_latency_ms: 'f', error_code: 's',
    error_message: 's', error_recovered: 'b', platform: 's', app_version: 's', locale: 's', timezone: 's',
    feature_flags: 'm', custom_attributes: 'm', page_id: 's', referrer: 's', satisfaction_score: 'f',
    feedback_provided: 'b', deployment_id: 's',
  },
  11: {
    decision: 'i', confidence: 'f', reasoning: 's', recommended_action: 'i', policy_version: 's', policy_name:
    's', evaluation_time_ms: 'f', policy_id: 's', triggering_rule_id: 's', triggering_signal_id: 's',
    failed_open: 'b', decision_trace_id: 's', alert_threshold: 'f', matched_indicators: ['s'],
  },
};

const MAX_FLOAT = 3.4028234e38;
const reported = new Set<string>();

/** Text that fits into a signal. Half of a surrogate pair, as cut text can have, does not. */
export function toText(value: unknown): string {
  const text = typeof value === 'string' ? value : typeof value === 'object' ? JSON.stringify(value) : String(value);
  return text.replace(/[\ud800-\udbff](?![\udc00-\udfff])|(?<![\ud800-\udbff])[\udc00-\udfff]/g, '\ufffd');
}

/** Returns undefined for a value that does not fit. */
function convert(kind: Kind, value: any): unknown {
  if (Array.isArray(kind)) {
    if (!Array.isArray(value)) return undefined;
    const items = value.map((item) => convert(kind[0], item));
    return items.includes(undefined) ? undefined : items;
  }
  if (typeof kind === 'object') {
    if (typeof value !== 'object') return undefined;
    const result: { [field: string]: unknown } = {};
    for (const [name, part] of Object.entries(value)) {
      const converted = has(kind, name) && part != null ? convert(kind[name], part) : undefined;
      if (converted !== undefined) result[name] = converted;
    }
    return result;
  }
  switch (kind) {
    case 's':
      return toText(value);
    case 'b':
      return typeof value === 'boolean' ? value : undefined;
    case 'f':
      return typeof value === 'number' && Math.abs(value) <= MAX_FLOAT ? value : undefined;
    case 'i':
      return Number.isInteger(value) && Math.abs(value) < 2 ** 31 ? value : undefined;
    case 'l':
      return Number.isSafeInteger(value) ? value : undefined;
    default:
      if (typeof value !== 'object' || Array.isArray(value)) return undefined;
      return Object.fromEntries(Object.entries(value).map(([key, item]) => [toText(key), toText(item)]));
  }
}

function has(object: object, name: string): boolean {
  return Object.prototype.hasOwnProperty.call(object, name);
}

/**
 * Returns the field of the signal for its context, such as { context_l5: {...} }. What
 * the schema of the layer has no field for goes into the custom attributes of L10. In
 * other layers it is left out, as the server would refuse the whole signal.
 */
export function wireContext(layer: number, context: SignalContext | undefined): { [field: string]: unknown } {
  const fields = contextFields[layer];
  if (!context || !fields) return {};
  const result: { [field: string]: any } = {};
  const attributes: { [name: string]: string } = {};
  for (const [name, value] of Object.entries(context)) {
    if (value == null) continue;
    let field = name;
    if (name === 'error') field = ['tool_error', 'error_message'].find((f) => has(fields, f)) ?? name;
    let converted: unknown;
    try {
      if (has(fields, field)) {
        converted = convert(fields[field], value);
        if (converted !== undefined) result[field] = converted;
      } else if (has(fields, 'custom_attributes')) {
        converted = attributes[toText(name)] = toText(value);
      } else if (name === 'error') {
        continue; // the severity tells about it
      }
    } catch {
      converted = undefined; // such as an object that contains itself
    }
    const key = `${layer} ${name}`;
    if (converted === undefined && !reported.has(key) && reported.size < 100) {
      reported.add(key);
      console.warn(`Argus: context field ${JSON.stringify(name.slice(0, 100))} does not fit layer ${layer} and is left out`);
    }
  }
  if (Object.keys(attributes).length > 0) {
    result.custom_attributes = { ...attributes, ...result.custom_attributes };
  }
  return { [layer === 11 ? 'context_l_decision' : `context_l${layer}`]: result };
}
