/**
 * Sender - brings signals to the server in the background
 *
 * Signals wait in a bounded buffer and are kept until the server has answered. Nothing
 * here throws into the application or lets it wait for the network.
 */

import axios, { AxiosResponse } from 'axios';
import { BufferStats } from './types';

// Milliseconds
export const timing = {
  firstWait: 1000, // after the first failure. Each failure in a row doubles it
  longestWait: 60_000,
  longestRetryAfter: 3_600_000, // the server can ask for more than longestWait, up to this
  logEvery: 60_000,
};

// The server takes 4 MB in one request, so a larger signal can never arrive. A batch
// stays below 1 MB, which is what many proxies allow
const MAX_SIGNAL_BYTES = (4 << 20) - 2;
const MAX_BATCH_BYTES = 900_000;
// How much the buffer can take, however many signals that is
const MAX_BUFFER_BYTES = 32 << 20;

// 502 and 504 come from a proxy that cannot reach the server
const TEMPORARY = [429, 502, 503, 504];

// Errors that trying again does not help against. All others are of the connection
const FINAL_ERRORS = ['ERR_INVALID_URL', 'ERR_BAD_OPTION', 'ERR_BAD_OPTION_VALUE', 'ERR_NOT_SUPPORT',
  'ERR_BAD_REQUEST', 'ERR_INVALID_CHAR', 'ERR_UNSUPPORTED_PROTOCOL'];

// In the answer for a single signal of a batch
const NO_ROOM = 'queue full';

/** Says whether it does not help to send a batch again after an error of axios. */
function isFinal(error: any): boolean {
  if (error instanceof TypeError || FINAL_ERRORS.includes(error?.code)) return true;
  if (error?.code !== 'ERR_BAD_RESPONSE') return false;
  // The answer is too long, or the connection was cut in the middle of it. If the server
  // took the batch, it stores what comes again only once
  const status = error.response?.status;
  return /maxContentLength/.test(String(error.message)) ||
    (status >= 300 && !TEMPORARY.includes(status));
}

/** A signal that is ready to be sent. */
export interface Item {
  signalId: string;
  appId: string;
  body: string; // JSON
}

export interface SenderOptions {
  baseUrl: string;
  apiKey?: string;
  timeout: number;
  bufferSize: number;
  batchSize: number;
  flushInterval: number; // milliseconds
  closeTimeout: number; // milliseconds
}

/** Reports settings that cannot work or are not safe. Returns the key to use. */
export function checkTarget(baseUrl: string, apiKey: string | undefined): { valid: boolean; key?: string } {
  let url: URL | undefined;
  try {
    url = new URL(baseUrl);
  } catch {
    // reported below
  }
  const valid = url !== undefined && ['http:', 'https:'].includes(url.protocol) && url.hostname !== '';
  if (!valid) {
    console.error('Argus: baseUrl must be like https://argus.example.com. No signals can be sent');
  }
  const key = (apiKey ?? '').trim();
  if (!key) return { valid };
  if (!/^[!-~]+$/.test(key)) {
    console.error('Argus: apiKey has characters that no key has. It is not used');
    return { valid };
  }
  if (valid && url && url.protocol === 'http:' && !isLocal(url.hostname)) {
    console.warn(`Argus: the API key goes over plain http to ${url.hostname}, where others can read it. Use https`);
  }
  return { valid, key };
}

function isLocal(host: string): boolean {
  return host === 'localhost' || host.endsWith('.localhost') || host === '[::1]' || /^127(\.\d+){3}$/.test(host);
}

/** Milliseconds to wait after so many failures in a row, if the server asked for `asked`. */
export function waitBeforeRetry(failures: number, asked?: number): number {
  const wait = Math.min(timing.longestWait, timing.firstWait * 2 ** (failures - 1)) * (0.5 + Math.random() / 2);
  if (asked === undefined) return wait;
  // A little more, or all clients would come back at the same time
  return Math.max(wait, Math.min(asked, timing.longestRetryAfter) * (1.01 + Math.random() * 0.24));
}

/** The milliseconds from a Retry-After header or, without one, from the body. */
export function retryAfter(header: unknown, body: string): number | undefined {
  const value = header || jsonObject(body).retry_after;
  if (typeof value !== 'string' && typeof value !== 'number') return undefined;
  const seconds = Number(value);
  let wait = seconds * 1000;
  if (Number.isNaN(seconds)) wait = Date.parse(String(value)) - Date.now();
  return wait >= 0 && Number.isFinite(wait) ? wait : undefined;
}

function jsonObject(body: string): { [name: string]: any } {
  try {
    const value = JSON.parse(body);
    return typeof value === 'object' && value !== null ? value : {};
  } catch {
    return {};
  }
}

export class Sender {
  // Really private, so that printing the client does not show it
  #key?: string;
  private items: Item[] = [];
  private bytes = 0;
  private taken = 0;
  private settled = 0;
  private dropped = 0;
  private lastFlush?: number;
  private running = false;
  private closing = false;
  private failures = 0;
  private flushes: { target: number; done: () => void }[] = [];
  private wakeUp?: () => void; // ends the current wait, if that is allowed
  private gathering = false;
  private logged = new Map<string, number>();
  private abort = new AbortController();

  constructor(private readonly options: Omit<SenderOptions, 'apiKey'>, apiKey?: string) {
    this.#key = apiKey;
  }

  /** Take a signal. Returns false if it is dropped. */
  add(item: Item): boolean {
    const size = Buffer.byteLength(item.body);
    if (size > MAX_SIGNAL_BYTES) {
      this.drop('too large', 'Argus: a signal is too large for the server and is dropped');
      return false;
    }
    if (this.closing) {
      this.drop('closed', 'Argus: the client is closed, new signals are dropped');
      return false;
    }
    if (this.items.length >= this.options.bufferSize || this.bytes + size > MAX_BUFFER_BYTES) {
      this.drop('full', 'Argus: the buffer is full, new signals are dropped');
      return false;
    }
    this.items.push(item);
    this.bytes += size;
    this.taken++;
    if (!this.running) {
      this.running = true;
      void this.run();
    } else if (this.gathering && this.items.length >= this.options.batchSize) {
      this.wakeUp?.();
    }
    return true;
  }

  pending(): number {
    return this.items.length;
  }

  drop(key: string, message: string): void {
    this.dropped++;
    this.log(key, 'warn', message);
  }

  stats(): BufferStats {
    return {
      totalEmitted: this.taken,
      totalDropped: this.dropped,
      bufferSize: this.items.length,
      lastFlush: this.lastFlush,
    };
  }

  /** Wait until the server has answered for all signals taken so far. */
  async flush(timeout: number): Promise<boolean> {
    if (this.settled >= this.taken) return true;
    return new Promise<boolean>((resolve) => {
      const entry = { target: this.taken, done: () => finish(true) };
      const finish = (result: boolean) => {
        clearTimeout(timer);
        this.flushes = this.flushes.filter((other) => other !== entry);
        resolve(result);
      };
      const timer = setTimeout(() => finish(false), timeout);
      this.flushes.push(entry);
      if (this.gathering) this.wakeUp?.();
    });
  }

  /** Send what is left, for a limited time. */
  async close(): Promise<void> {
    if (this.closing) return;
    this.closing = true;
    this.wakeUp?.();
    await this.flush(this.options.closeTimeout);
    this.abort.abort();
    this.wakeUp?.();
    const lost = this.items.length;
    this.items = [];
    this.bytes = 0;
    this.dropped += lost;
    if (lost > 0) {
      console.warn(`Argus: ${lost} signals are lost, they could not be sent before the client was closed`);
    }
  }

  private async run(): Promise<void> {
    while (this.items.length > 0) {
      if (this.options.flushInterval > 0 && this.items.length < this.options.batchSize &&
          this.flushes.length === 0 && !this.closing) {
        this.gathering = true;
        await this.sleep(this.options.flushInterval, true);
        this.gathering = false;
      }
      const batch = this.nextBatch();
      let wait: { ms: number; asked: boolean } | undefined;
      try {
        wait = await this.send(batch);
      } catch (error) { // a fault of ours must not end the loop
        this.refused(batch, 'unexpected error');
      }
      if (this.abort.signal.aborted) break;
      if (wait) {
        // Closing ends the wait, unless the server asked for it
        await this.sleep(wait.ms, !wait.asked);
        if (this.abort.signal.aborted) break;
      } else {
        this.failures = 0;
        this.settle(batch);
      }
    }
    this.running = false;
  }

  /** The timer does not keep the program running. */
  private sleep(ms: number, canWake: boolean): Promise<void> {
    return new Promise((resolve) => {
      const done = () => {
        clearTimeout(timer);
        this.wakeUp = undefined;
        resolve();
      };
      const timer = setTimeout(done, ms);
      timer.unref();
      if (canWake) this.wakeUp = done;
    });
  }

  /**
   * The next signals, all of one app: the server refuses a whole request if one signal
   * in it names another app than the key is for.
   */
  private nextBatch(): Item[] {
    const batch: Item[] = [];
    let size = 0;
    for (const item of this.items) {
      size += Buffer.byteLength(item.body) + 1;
      if (batch.length >= this.options.batchSize ||
          (batch.length > 0 && (size > MAX_BATCH_BYTES || item.appId !== batch[0].appId))) break;
      batch.push(item);
    }
    return batch;
  }

  /** Removes a batch, which is at the front, apart from the signals to send again. */
  private settle(batch: Item[], again: Item[] = []): void {
    this.items.splice(0, batch.length, ...again);
    for (const item of batch) {
      if (!again.includes(item)) this.bytes -= Buffer.byteLength(item.body);
    }
    this.settled += batch.length - again.length;
    for (const { target, done } of [...this.flushes]) {
      if (this.settled >= target) done();
    }
  }

  private async post(batch: Item[]): Promise<AxiosResponse<string>> {
    // The timeout of axios is for silence, so a slow answer could take for ever
    const abort = new AbortController();
    const stop = () => abort.abort();
    const timer = this.options.timeout > 0 ? setTimeout(stop, this.options.timeout) : undefined;
    timer?.unref();
    this.abort.signal.addEventListener('abort', stop);
    try {
      return await axios.post(`${this.options.baseUrl}/v1/signals`, `[${batch.map((item) => item.body).join()}]`, {
        headers: { 'Content-Type': 'application/json', ...(this.#key ? { 'X-Argus-API-Key': this.#key } : {}) },
        signal: abort.signal,
        maxRedirects: 0, // a redirect would take the key to another server
        maxContentLength: 10 << 20,
        responseType: 'text',
        transformRequest: [(data) => data],
        transformResponse: [(data) => data],
        validateStatus: () => true,
      });
    } finally {
      clearTimeout(timer);
      this.abort.signal.removeEventListener('abort', stop);
    }
  }

  /** Returns how long to wait before sending the batch again, or nothing if it is settled. */
  private async send(batch: Item[]): Promise<{ ms: number; asked: boolean } | undefined> {
    let response: AxiosResponse<string>;
    try {
      response = await this.post(batch);
    } catch (error: any) {
      if (this.abort.signal.aborted) return undefined;
      // Never the error itself: it has the request in it, and so the key
      const reason = this.clean(error?.code ?? error?.name);
      if (isFinal(error)) {
        this.refused(batch, reason);
        return undefined;
      }
      this.failures++;
      this.log('temporary', 'warn', `Argus: the server cannot be reached (${reason}). Signals are kept and sent again`);
      return { ms: waitBeforeRetry(this.failures), asked: false };
    }
    const status = response.status;
    const text = String(response.data ?? '');
    if (TEMPORARY.includes(status)) {
      this.failures++;
      this.log('temporary', 'warn', `Argus: the server answered ${status}. Signals are kept and sent again`);
      const asked = retryAfter(response.headers['retry-after'], text);
      return { ms: waitBeforeRetry(this.failures, asked), asked: asked !== undefined };
    }
    if (status === 207) {
      const again = this.partlyRefused(batch, text);
      if (again.length > 0) {
        this.settle(batch, again);
        this.failures++;
        this.lastFlush = Date.now();
        this.log('temporary', 'warn', `Argus: the server had no room for ${again.length} of ${batch.length} ` +
          'signals. These are kept and sent again');
        return { ms: waitBeforeRetry(this.failures), asked: false };
      }
    } else if (status < 200 || status >= 300) {
      const body = jsonObject(text);
      const errors = Array.isArray(body.errors) ? body.errors.slice(0, 3).map((e: any) => e?.error) : [];
      this.refused(batch, [status, ...[body.error, ...errors].filter(Boolean).map((e) => this.clean(e))].join(' '));
      return undefined;
    }
    this.lastFlush = Date.now();
    return undefined;
  }

  /** Reports what the server has refused. Returns the signals for which it had no room. */
  private partlyRefused(batch: Item[], text: string): Item[] {
    const errors = jsonObject(text).errors;
    const reasons = new Map<Item, string>();
    for (const e of Array.isArray(errors) ? errors : []) {
      if (Number.isInteger(e?.index) && batch[e.index]) reasons.set(batch[e.index], this.clean(e.error));
    }
    const again = batch.filter((item) => reasons.get(item)?.includes(NO_ROOM));
    const refused = [...reasons].filter(([item]) => !again.includes(item))
      .map(([item, reason]) => ({ id: item.signalId, reason }));
    if (refused.length === 0) return again;
    this.dropped += refused.length;
    this.log([...new Set(refused.map((r) => r.reason))].sort().join(), 'warn',
      `Argus: the server refused ${refused.length} of ${batch.length} signals, which are not sent again: ` +
      refused.slice(0, 5).map((r) => `${r.id}: ${r.reason}`).join('; '));
    return again;
  }

  private refused(batch: Item[], reason: string): void {
    this.dropped += batch.length;
    this.log(`refused ${reason}`, 'error',
      `Argus: signals are refused and not sent again: ${reason}. This is reported once`, Infinity);
  }

  private log(key: string, level: 'warn' | 'error', message: string, every = timing.logEvery): void {
    const last = this.logged.get(key);
    if (last !== undefined && Date.now() - last < every) return;
    if (this.logged.size > 100) this.logged.clear(); // reasons come from the server
    this.logged.set(key, Date.now());
    console[level](message);
  }

  /** Text from elsewhere for the log: one line, not long, without the key. */
  private clean(value: unknown): string {
    let text = String(value);
    if (this.#key) text = text.split(this.#key).join('***');
    // eslint-disable-next-line no-control-regex
    return text.slice(0, 200).replace(/[\u0000-\u001f\u007f-\u009f\u2028\u2029]/g, ' ');
  }
}
