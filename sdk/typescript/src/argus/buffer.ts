/**
 * SignalBuffer - In-memory signal buffer with drop counter
 */

import { ArgusSignal, BufferStats } from './types';
import { uniqueTimestamp } from './signal-builder';

/** The error itself can have a request in it, and so an API key. */
function errorName(error: unknown): string {
  return error instanceof Error ? error.name : typeof error;
}

/** How many of count signals an emit function took. Without a number it is all. */
function numberTaken(result: unknown, count: number): number {
  return typeof result === 'number' && result >= 0 ? Math.min(result, count) : count;
}

export class SignalBuffer {
  private buffer: ArgusSignal[] = [];
  private maxSize: number;
  private flushIntervalSeconds: number;
  private dropCounter: number = 0;
  private stats: BufferStats = {
    totalEmitted: 0,
    totalDropped: 0,
    bufferSize: 0,
  };
  private flushing = false;
  private flushInterval: NodeJS.Timeout | null = null;

  constructor(maxSize: number = 100, flushIntervalSeconds: number = 1.0) {
    this.maxSize = maxSize;
    this.flushIntervalSeconds = flushIntervalSeconds;
  }

  /**
   * Add a signal to the buffer
   */
  async add(signal: ArgusSignal): Promise<boolean> {
    if (this.buffer.length >= this.maxSize) {
      // Buffer is full, drop signal
      this.dropCounter++;
      this.stats.totalDropped++;
      return false;
    }

    this.buffer.push(signal);
    this.stats.totalEmitted++;
    return true;
  }

  /**
   * Flush buffered signals. If emitFn gives a number, as ArgusClient.sendSignals does,
   * that is how many it took. It has dropped the others, and they are counted as dropped
   */
  async flush(emitFn: (signals: ArgusSignal[]) => Promise<unknown>): Promise<number> {
    if (this.buffer.length === 0 || this.flushing) {
      return 0;
    }

    // They stay in the buffer until they are sent, so that it never has more than maxSize
    const signals = [...this.buffer];
    this.flushing = true;
    try {
      const taken = numberTaken(await emitFn(signals), signals.length);
      this.buffer.splice(0, signals.length);
      this.dropCounter += signals.length - taken;
      this.stats.totalDropped += signals.length - taken;
      this.stats.lastFlush = Date.now();
      return taken;
    } catch (error) {
      console.error(`Failed to flush signals, they are kept: ${errorName(error)}`);
      return 0;
    } finally {
      this.flushing = false;
    }
  }

  /**
   * Start automatic flush task
   */
  async startAutoFlush(emitFn: (signals: ArgusSignal[]) => Promise<unknown>): Promise<void> {
    this.flushInterval = setInterval(async () => {
      try {
        await this.flush(emitFn);
      } catch (error) {
        console.error(`Error in auto flush: ${errorName(error)}`);
      }
    }, this.flushIntervalSeconds * 1000);
  }

  /**
   * Stop automatic flush task
   */
  async stopAutoFlush(): Promise<void> {
    if (this.flushInterval) {
      clearInterval(this.flushInterval);
      this.flushInterval = null;
    }
  }

  /**
   * Get the current drop counter
   */
  getDropCounter(): number {
    return this.dropCounter;
  }

  /**
   * Get buffer statistics
   */
  getStats(): BufferStats {
    return {
      totalEmitted: this.stats.totalEmitted,
      totalDropped: this.stats.totalDropped,
      bufferSize: this.buffer.length,
      lastFlush: this.stats.lastFlush,
    };
  }

  /**
   * Emit a drop counter signal
   */
  async emitDropCounterSignal(
    emitFn: (signals: ArgusSignal[]) => Promise<unknown>,
    appId: string,
    appVersion: string,
    sdkVersion: string,
    environment: string,
    instanceId: string,
  ): Promise<void> {
    if (this.dropCounter === 0) {
      return;
    }

    const dropped = this.dropCounter;
    const signal: ArgusSignal = {
      signal_id: this.generateULID(),
      trace_id: `drop-counter-${Date.now()}`,
      span_id: 'drop-counter',
      layer: 10, // L10_APPLICATION
      category: 'sdk.drop_counter',
      severity: 4, // HIGH
      timestamp: uniqueTimestamp(),
      duration_ms: 0,
      source: {
        app_id: appId,
        app_version: appVersion,
        sdk_version: sdkVersion,
        environment,
        instance_id: instanceId,
      },
      context: {
        dropped_signals: dropped,
      },
    };

    try {
      // More can have been dropped meanwhile
      if (numberTaken(await emitFn([signal]), 1) === 1) this.dropCounter -= dropped;
    } catch (error) {
      console.error(`Failed to emit drop counter signal: ${errorName(error)}`);
    }
  }

  private generateULID(): string {
    const timestampMs = Date.now();
    const randomPart = Math.random().toString(36).substring(2, 14).toUpperCase();
    return `${timestampMs.toString().padStart(10, '0')}${randomPart.padEnd(12, '0')}`;
  }
}
