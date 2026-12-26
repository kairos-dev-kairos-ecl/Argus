/**
 * ArgusClient - Sends signals to Argus in the background
 */

import { randomUUID } from 'crypto';
import { toText, wireContext } from './context';
import { checkTarget, Sender, SenderOptions } from './sender';
import { SignalBuilder } from './signal-builder';
import { ArgusSignal, BufferStats, ClientConfig, Layer, Severity, SignalContext } from './types';

/**
 * Emitting puts a signal into a bounded buffer and returns at once. The signal is kept
 * and sent again while the server cannot be reached or has no room.
 */
export class ArgusClient {
  private readonly appId: string;
  private readonly appVersion: string;
  private readonly sdkVersion: string;
  private readonly environment: string;
  private readonly options: Omit<SenderOptions, 'apiKey'>;
  private readonly instanceId: string;
  // Really private, so that printing the client does not show it
  #apiKey?: string;
  private sender: Sender | null = null;
  private traceId: string | null = null;
  private warned = false;

  /** Takes a ClientConfig, or its first fields one by one. */
  constructor(
    baseUrl: string | ClientConfig = {},
    appId?: string,
    appVersion?: string,
    sdkVersion?: string,
    environment?: string,
    timeout?: number,
    apiKey?: string,
  ) {
    const config: ClientConfig = typeof baseUrl === 'object'
      ? baseUrl
      : { baseUrl, appId, appVersion, sdkVersion, environment, timeout, apiKey };
    this.appId = config.appId ?? '';
    this.appVersion = config.appVersion ?? '0.1.0';
    this.sdkVersion = config.sdkVersion ?? '0.1.0';
    this.environment = config.environment ?? 'test';
    this.instanceId = randomUUID().substring(0, 8);
    this.options = {
      baseUrl: (config.baseUrl ?? 'http://localhost:8080').replace(/\/+$/, ''),
      timeout: config.timeout ?? 30000,
      bufferSize: config.bufferSize ?? 1000,
      batchSize: Math.max(1, config.batchSize ?? 100),
      flushInterval: (config.flushInterval ?? 0) * 1000,
      closeTimeout: config.closeTimeout ?? 5000,
    };
    if (this.options.flushInterval > 60_000) {
      console.warn(`Argus: flushInterval is in seconds, so signals can wait ${config.flushInterval} seconds`);
    }
    this.#apiKey = checkTarget(this.options.baseUrl, config.apiKey).key;
  }

  /**
   * Initialize the client
   */
  async initialize(): Promise<void> {
    if (this.sender) return;
    if (!this.#apiKey) {
      console.warn('Argus: there is no apiKey, and the server refuses signals without one');
    }
    this.sender = new Sender(this.options, this.#apiKey);
  }

  /**
   * Send what is left, for closeTimeout at most. Signals after that are dropped
   */
  async close(): Promise<void> {
    await this.sender?.close();
  }

  /**
   * Set trace ID for subsequent signals
   */
  setTraceId(traceId: string): void {
    this.traceId = traceId;
  }

  /**
   * Get or generate trace ID
   */
  getTraceId(): string {
    if (!this.traceId) {
      this.traceId = randomUUID();
    }
    return this.traceId;
  }

  /**
   * Emit a signal to Argus. This does not wait for the server: the result is true if
   * the signal will be sent and false if it is dropped. It never rejects
   */
  async emitSignal(
    layer: Layer,
    category: string,
    severity: Severity = Severity.INFO,
    context?: SignalContext,
    durationMs?: number,
    traceId?: string,
    parentSpanId?: string,
  ): Promise<boolean> {
    if (!this.isReady()) return false;
    let signal: ArgusSignal;
    try {
      signal = SignalBuilder.build(
        layer, category, this.appId, this.appVersion, this.sdkVersion, this.environment, this.instanceId,
        severity, durationMs, traceId || this.getTraceId(), undefined, parentSpanId, context);
    } catch {
      this.dropUnbuilt();
      return false;
    }
    return (await this.sendSignals([signal])) === 1;
  }

  /**
   * Emit signals that are already built, such as those of SignalBuilder. Those that name
   * no app get the appId of this client. Returns how many will be sent
   */
  async sendSignals(signals: ArgusSignal[]): Promise<number> {
    const sender = this.sender;
    if (!this.isReady() || !sender) return 0;
    let taken = 0;
    for (const signal of signals) {
      try {
        const appId = signal.source.app_id || this.appId;
        if (sender.add({ signalId: signal.signal_id, appId, body: this.toWire(signal, appId) })) taken++;
      } catch {
        this.dropUnbuilt();
      }
      // Lets the sender work even if the application emits in a loop
      if (sender.pending() >= this.options.batchSize) await new Promise((resolve) => setImmediate(resolve));
    }
    return taken;
  }

  /**
   * Wait until the server has answered for all signals emitted so far. Returns false if
   * some still wait after the timeout (in milliseconds)
   */
  async flush(timeout: number = 5000): Promise<boolean> {
    return (await this.sender?.flush(timeout)) ?? true;
  }

  /**
   * How many signals were taken (totalEmitted), were dropped or refused (totalDropped)
   * and still wait (bufferSize)
   */
  getStats(): BufferStats {
    return this.sender?.stats() ?? { totalEmitted: 0, totalDropped: 0, bufferSize: 0 };
  }

  /** Without initialize() signals are dropped. An error could end the application. */
  private isReady(): boolean {
    if (!this.sender && !this.warned) {
      this.warned = true;
      console.warn('Argus: signals are dropped, because initialize() was not called');
    }
    return this.sender !== null;
  }

  /** Does not log the error: it can have what the application passed. */
  private dropUnbuilt(): void {
    this.sender?.drop('build', 'Argus: a signal could not be built and is dropped');
  }

  private toWire(signal: ArgusSignal, appId: string): string {
    const { context, source, ...rest } = signal;
    return JSON.stringify({
      ...rest,
      trace_id: toText(signal.trace_id),
      span_id: toText(signal.span_id),
      parent_span_id: toText(signal.parent_span_id ?? ''),
      category: toText(signal.category ?? ''),
      // Without an app the server takes that of the key
      source: { ...source, app_id: appId || undefined },
      ...wireContext(signal.layer, context),
    });
  }
}
