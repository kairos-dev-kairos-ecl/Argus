/**
 * SignalBuilder - Construct ArgusSignal messages from context
 */

import { randomUUID } from 'crypto';
import { ArgusSignal, SignalContext } from './types';

let lastTime = 0n;

/**
 * The current time, which is never the same twice: Argus stores one signal for each app,
 * layer and time, so a second one would replace the first. The clock has milliseconds
 * only, and what is below them is random because of other processes of the app.
 */
export function uniqueTimestamp(): string {
  const second = 1_000_000_000n;
  let now = BigInt(Date.now()) * 1_000_000n + BigInt(Math.floor(Math.random() * 1_000_000));
  // If the last time is far ahead, the clock was set back
  if (now <= lastTime && lastTime < now + second) now = lastTime + 1n;
  lastTime = now;
  const date = new Date(Number(now / 1_000_000n)).toISOString();
  return `${date.slice(0, 19)}.${(now % second).toString().padStart(9, '0')}Z`;
}

export class SignalBuilder {
  static build(
    layer: number,
    category: string,
    appId: string,
    appVersion: string,
    sdkVersion: string,
    environment: string,
    instanceId: string,
    severity: number = 1,
    durationMs?: number,
    traceId?: string,
    spanId?: string,
    parentSpanId?: string,
    context?: SignalContext,
  ): ArgusSignal {
    const signalId = SignalBuilder.generateULID();
    const trace = traceId || randomUUID();
    const span = spanId || randomUUID().substring(0, 8);

    const signal: ArgusSignal = {
      signal_id: signalId,
      trace_id: trace,
      span_id: span,
      parent_span_id: parentSpanId || '',
      layer,
      category,
      severity,
      timestamp: uniqueTimestamp(),
      duration_ms: durationMs || 0,
      source: {
        app_id: appId,
        app_version: appVersion,
        sdk_version: sdkVersion,
        environment,
        instance_id: instanceId,
      },
    };

    if (context) {
      signal.context = context;
    }

    return signal;
  }

  private static generateULID(): string {
    const timestampMs = Date.now();
    const randomPart = randomUUID().replace(/-/g, '').substring(0, 12).toUpperCase();
    return `${timestampMs.toString().padStart(10, '0')}${randomPart}`;
  }
}
