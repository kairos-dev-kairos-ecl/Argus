/**
 * How signals get to the server, and what happens if they do not
 */

import { readFileSync } from 'fs';
import { join } from 'path';
import { inspect } from 'util';
import { ArgusClient } from '../src/argus/client';
import { contextFields } from '../src/argus/context';
import { argusMiddleware, observeRoute } from '../src/argus/middleware';
import { retryAfter, timing, waitBeforeRetry } from '../src/argus/sender';
import { SignalBuilder } from '../src/argus/signal-builder';
import { ClientConfig, Layer, Severity } from '../src/argus/types';
import { Answer, FakeArgus } from './fake-argus';

const KEY = 'argus_sk_do-not-log-me';
const L5 = Layer.L5_OUTPUT_DECODING;

let argus: FakeArgus;
let client: ArgusClient;
let logged: string[];

async function start(answers: Answer[] = [], config: ClientConfig = {}): Promise<void> {
  argus = await new FakeArgus(answers).start();
  client = new ArgusClient({ baseUrl: argus.url, apiKey: KEY, closeTimeout: 100, ...config });
  await client.initialize();
}

function build(changes: { appId?: string; context?: any } = {}) {
  return SignalBuilder.build(
    5, 'built', changes.appId ?? '', '1', '1', 'test', 'i', 1, undefined, undefined, undefined, undefined, changes.context);
}

beforeEach(() => {
  timing.firstWait = 50;
  logged = [];
  for (const method of ['log', 'info', 'warn', 'error'] as const) {
    jest.spyOn(console, method).mockImplementation((...args) => {
      logged.push(args.map((arg) => (typeof arg === 'string' ? arg : inspect(arg, { depth: 9 }))).join(' '));
    });
  }
});

afterEach(async () => {
  await client?.close();
  await argus?.stop();
  jest.restoreAllMocks();
  expect(logged.join()).not.toContain(KEY);
});

describe('what is sent', () => {
  test('is what the server expects', async () => {
    await start([], { baseUrl: undefined, appId: 'my-app' });
    client = new ArgusClient(argus.url + '/', 'my-app', '1.0.0', undefined, undefined, undefined, KEY);
    await client.initialize();
    expect(await client.emitSignal(L5, 'a.b', Severity.HIGH, { output_tokens: 3 }, 1.5, 'trace')).toBe(true);
    expect(await client.flush()).toBe(true);
    const [{ path, headers, signals }] = argus.requests;
    expect(path).toBe('/v1/signals');
    expect(headers['x-argus-api-key']).toBe(KEY);
    expect(headers['content-type']).toBe('application/json');
    expect(signals).toHaveLength(1);
    expect(signals[0]).toMatchObject({
      trace_id: 'trace', layer: 5, severity: 4, duration_ms: 1.5,
      source: { app_id: 'my-app', app_version: '1.0.0' }, context_l5: { output_tokens: 3 },
    });
    expect(signals[0]).not.toHaveProperty('context');
  });

  test('names no app if none is given, so that the server takes that of the key', async () => {
    await start();
    await client.emitSignal(L5, 'a');
    await client.flush();
    expect(argus.signals[0].source).not.toHaveProperty('app_id');
  });

  test('has a time of its own for every signal, as the table keeps one for each', async () => {
    await start();
    for (let i = 0; i < 300; i++) await client.emitSignal(L5, 'a');
    await client.flush();
    expect(new Set(argus.signals.map((s) => s.timestamp)).size).toBe(300);
    for (const { timestamp } of argus.signals) {
      expect(timestamp).toMatch(/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{9}Z$/);
      expect(Math.abs(Date.parse(timestamp) - Date.now())).toBeLessThan(10000);
    }
  });

  test('has only context that the schema has, or the server would refuse the signal', async () => {
    await start();
    for (let i = 0; i < 2; i++) {
      await client.emitSignal(L5, 'a\ud800', Severity.INFO, {
        output_tokens: 'many', model: 'secret prompt', input_tokens: 2, seed: 1.5, temperature: 1e300, finish_reason: 'x\ud800',
      });
    }
    await client.emitSignal(Layer.L10_APPLICATION, 'a', Severity.INFO, { user_id: 7, mine: { a: 1 }, error: 'no' });
    await client.emitSignal(Layer.L6_SAFETY, 'a', Severity.INFO, { category_scores: [{ category: 'c', score: 0.5, x: 1 }] });
    await client.emitSignal(Layer.L8_AGENTS, 'a', Severity.INFO, { tool_arguments: { n: 1 }, permissions_used: ['a'], error: 'no' });
    await client.flush();
    expect(argus.signals[0].context_l5).toEqual({ input_tokens: 2, finish_reason: 'x\ufffd' });
    expect(argus.signals[0].category).toBe('a\ufffd');
    expect(argus.signals[2].context_l10).toEqual({
      user_id: '7', error_message: 'no', custom_attributes: { mine: '{"a":1}' } });
    expect(argus.signals[3].context_l6).toEqual({ category_scores: [{ category: 'c', score: 0.5 }] });
    expect(argus.signals[4].context_l8).toEqual({ tool_arguments: { n: '1' }, permissions_used: ['a'], tool_error: 'no' });
    expect(logged.filter((text) => text.includes('output_tokens'))).toHaveLength(1);
    expect(logged.join()).not.toContain('secret prompt');
  });

  test('the context fields are those of the schema', () => {
    const proto = readFileSync(join(__dirname, '../../../proto/argus/v1/signal.proto'), 'utf8').replace(/\/\/.*/g, '');
    const kinds: Record<string, string> = {
      string: 's', float: 'f', bool: 'b', int32: 'i', int64: 'l', 'map<string, string>': 'm',
      Operation: 'i', Decision: 'i', RecommendedAction: 'i',
    };
    const parse = (name: string): Record<string, unknown> => {
      const start = proto.indexOf(`message ${name} {`);
      const body = proto.slice(start, proto.indexOf('\n}', start)).replace(/enum \w+ \{[^}]*\}/g, '');
      const fields: Record<string, unknown> = {};
      for (const [, label, type, field] of body.matchAll(/^\s+(optional |repeated )?(map<string, string>|\w+) (\w+) = \d+;/gm)) {
        const kind = kinds[type] ?? parse(type);
        fields[field] = label === 'repeated ' ? [kind] : kind;
      }
      return fields;
    };
    for (let layer = 1; layer <= 11; layer++) {
      expect(contextFields[layer]).toEqual(parse(layer === 11 ? 'ContextLDecision' : `ContextL${layer}`));
    }
  });
});

describe('what the server answers', () => {
  test.each([429, 502, 503, 504])('%d keeps the signals', async (status) => {
    await start([{ status }, { status }]);
    await client.emitSignal(L5, 'a');
    expect(await client.flush()).toBe(true);
    expect(argus.requests).toHaveLength(3);
    expect(new Set(argus.signals.map((s) => s.signal_id)).size).toBe(1);
    expect(client.getStats().totalDropped).toBe(0);
  });

  test.each([
    { status: 429, headers: { 'Retry-After': '1' } },
    { status: 429, body: { error: 'ingest queue full', retry_after: 1 } },
  ])('Retry-After is honoured', async (answer) => {
    await start([answer]);
    await client.emitSignal(L5, 'a');
    expect(await client.flush()).toBe(true);
    expect(argus.requests[1].at - argus.requests[0].at).toBeGreaterThanOrEqual(1000);
  });

  test('waits grow, are random and have a limit', () => {
    for (const [failures, low, high] of [[1, 25, 50], [2, 50, 100], [3, 100, 200], [5000, 30000, 60000]]) {
      const waits = Array.from({ length: 50 }, () => waitBeforeRetry(failures));
      expect(new Set(waits).size).toBeGreaterThan(10);
      expect(Math.min(...waits)).toBeGreaterThanOrEqual(low);
      expect(Math.max(...waits)).toBeLessThanOrEqual(high);
    }
    // setTimeout fires at once if it is given more than 2^31
    expect(waitBeforeRetry(1, 1e300)).toBeLessThan(2 ** 31);
    expect(waitBeforeRetry(1, 7000)).toBeGreaterThanOrEqual(7000);
  });

  test('forms of Retry-After', () => {
    expect(retryAfter('5', '')).toBe(5000);
    const date = retryAfter(new Date(Date.now() + 30000).toUTCString(), '') as number;
    expect(date).toBeGreaterThan(25000);
    expect(date).toBeLessThanOrEqual(30000);
    for (const nonsense of ['-1', 'soon', 'Infinity', '']) expect(retryAfter(nonsense, '[')).toBeUndefined();
  });

  test('connection errors keep the signals', async () => {
    const gone = await new FakeArgus().start();
    const port = Number(new URL(gone.url).port);
    await gone.stop();
    client = new ArgusClient({ baseUrl: gone.url, apiKey: KEY });
    await client.initialize();
    expect(await client.emitSignal(L5, 'a')).toBe(true);
    expect(await client.flush(200)).toBe(false);
    expect(client.getStats().bufferSize).toBe(1);
    argus = await new FakeArgus().start(port);
    expect(await client.flush()).toBe(true);
    expect(argus.signals).toHaveLength(1);
  });

  test.each([201, 429, 503])('%d that is cut off keeps the signals', async (status) => {
    await start([{ status, cut: true }]);
    await client.emitSignal(L5, 'a');
    expect(await client.flush()).toBe(true);
    expect(argus.requests).toHaveLength(2);
    expect(argus.signals[1]).toEqual(argus.signals[0]);
    expect(client.getStats()).toMatchObject({ totalDropped: 0, bufferSize: 0 });
  });

  test.each([{ status: 403, cut: true }, { status: 201, body: 'x'.repeat(11 << 20) }])(
    'an answer that is final stays so', async (answer) => {
      await start([answer]);
      await client.emitSignal(L5, 'a');
      expect(await client.flush()).toBe(true);
      expect(argus.requests).toHaveLength(1);
      expect(client.getStats().totalDropped).toBe(1);
    });

  test('207 sends again only the signals for which there was no room', async () => {
    const errors = [{ index: 1, error: 'timestamp must be' }, { index: 2, error: 'ingest queue full' }];
    await start([{ status: 207, body: { errors } }], { flushInterval: 0.03 });
    const signals = [build(), build(), build(), build()];
    expect(await client.sendSignals(signals)).toBe(4);
    expect(await client.flush()).toBe(true);
    expect(argus.requests.map((r) => r.signals.map((s) => signals.findIndex((x) => x.signal_id === s.signal_id))))
      .toEqual([[0, 1, 2, 3], [2]]);
    expect(client.getStats()).toMatchObject({ totalEmitted: 4, totalDropped: 1, bufferSize: 0 });
  });

  test('without initialize() signals are dropped and nothing rejects', async () => {
    client = new ArgusClient({ apiKey: KEY });
    expect(await client.emitSignal(L5, 'a')).toBe(false);
    expect(await client.sendSignals([build()])).toBe(0);
    expect(await client.flush()).toBe(true);
    expect(logged).toHaveLength(1);
    expect(logged[0]).toContain('initialize()');
  });

  test('flushInterval in milliseconds is noticed', () => {
    client = new ArgusClient({ flushInterval: 1000 });
    expect(logged.join()).toContain('flushInterval is in seconds');
  });

  test('a server that hangs keeps the signals', async () => {
    await start([{ status: 201, delay: 2000 }], { timeout: 100 });
    await client.emitSignal(L5, 'a');
    expect(await client.flush()).toBe(true);
    expect(argus.requests).toHaveLength(2);
  });

  test.each([301, 400, 401, 403, 404, 413, 500])('%d is final and reported once', async (status) => {
    const refusal = { status, body: { error: `because ${KEY}\n of this` }, headers: { Location: 'http://127.0.0.1:1/' } };
    await start([refusal, refusal]);
    for (let i = 0; i < 2; i++) {
      await client.emitSignal(L5, 'a');
      expect(await client.flush()).toBe(true);
    }
    expect(argus.requests).toHaveLength(2);
    expect(client.getStats()).toMatchObject({ totalDropped: 2, bufferSize: 0 });
    expect(logged).toHaveLength(1);
    expect(logged[0]).toContain(String(status));
    expect(logged[0]).toContain('of this');
    expect(logged[0]).not.toContain('\n');
  });

  test('207 reports only what was refused', async () => {
    const errors = [{ index: 1, error: 'timestamp must be' }];
    await start([{ status: 207, body: { accepted: 2, rejected: 1, errors } }], { flushInterval: 30 });
    const signals = [build(), build(), build()];
    expect(await client.sendSignals(signals)).toBe(3);
    expect(await client.flush()).toBe(true);
    expect(argus.requests).toHaveLength(1);
    expect(client.getStats().totalDropped).toBe(1);
    expect(logged).toHaveLength(1);
    expect(logged[0]).toContain('timestamp must be');
    expect(signals.map((s) => logged[0].includes(s.signal_id))).toEqual([false, true, false]);
  });

  test('signals for another app do not take others with them', async () => {
    await start([], { appId: 'mine', flushInterval: 30 });
    await client.sendSignals([build(), build({ appId: 'other' }), build()]);
    await client.flush();
    expect(argus.requests.map((r) => r.signals.map((s) => s.source.app_id))).toEqual([['mine'], ['other'], ['mine']]);
  });
});

describe('limits', () => {
  test('the buffer is bounded', async () => {
    await start([{ status: 503, delay: 300 }], { bufferSize: 5 });
    const taken = [];
    for (let i = 0; i < 8; i++) taken.push(await client.emitSignal(L5, 'a'));
    expect(taken).toEqual([true, true, true, true, true, false, false, false]);
    expect(client.getStats()).toMatchObject({ bufferSize: 5, totalEmitted: 5, totalDropped: 3 });
    expect(await client.flush()).toBe(true);
    expect(new Set(argus.signals.map((s) => s.signal_id)).size).toBe(5);
    expect(logged.filter((text) => text.includes('full'))).toHaveLength(1);
  });

  test('requests stay below the limits of the server', async () => {
    await start([], { flushInterval: 30, batchSize: 4 });
    const text = (length: number) => build({ context: { finish_reason: 'x'.repeat(length) } });
    const small = Array.from({ length: 9 }, () => build());
    expect(await client.sendSignals([...small, text(600_000), text(600_000), text(5_000_000)])).toBe(11);
    await client.flush();
    expect(argus.requests.map((r) => r.signals.length)).toEqual([4, 4, 2, 1]);
    expect(logged.join()).toContain('too large');
  });

  test('flushInterval gathers signals', async () => {
    await start([], { flushInterval: 30, batchSize: 3 });
    await client.emitSignal(L5, 'a');
    await new Promise((resolve) => setTimeout(resolve, 100));
    expect(argus.requests).toHaveLength(0);
    await client.emitSignal(L5, 'a');
    await client.emitSignal(L5, 'a');
    await new Promise((resolve) => setTimeout(resolve, 300));
    expect(argus.requests.map((r) => r.signals.length)).toEqual([3]);
  });
});

describe('the application comes first', () => {
  test('a slow server does not slow it', async () => {
    await start(Array.from({ length: 20 }, () => ({ status: 503, delay: 500 })));
    const times: number[] = [];
    for (let i = 0; i < 500; i++) {
      const begin = performance.now();
      await client.emitSignal(L5, 'a', Severity.INFO, { output_tokens: 1, finish_reason: 'stop' });
      times.push(performance.now() - begin);
    }
    // The median: on a busy machine the slowest calls tell about the machine
    expect(times.sort((a, b) => a - b)[250]).toBeLessThan(5);
  });

  test('a loop that only emits lets the signals out', async () => {
    await start([], { bufferSize: 200 });
    for (let i = 0; i < 3000; i++) await client.emitSignal(L5, 'a');
    expect(await client.flush()).toBe(true);
    expect(client.getStats().totalDropped).toBeLessThan(3000);
    expect(argus.signals.length).toBeGreaterThan(200);
  });

  test('closing is quick if the server hangs', async () => {
    await start([{ status: 201, delay: 5000 }], { closeTimeout: 200 });
    await client.emitSignal(L5, 'a');
    const begin = Date.now();
    await client.close();
    expect(Date.now() - begin).toBeLessThan(1000);
    expect(logged.join()).toContain('lost');
    expect(await client.emitSignal(L5, 'a')).toBe(false);
  });

  test('closing tries again at once', async () => {
    timing.firstWait = 30000;
    await start([{ status: 503 }], { closeTimeout: 3000 });
    await client.emitSignal(L5, 'a');
    expect(await client.flush(300)).toBe(false);
    await client.close();
    expect(argus.requests).toHaveLength(2);
  });

  test('emitting never throws', async () => {
    await start();
    const cyclic: any = {};
    cyclic.self = cyclic;
    const hostile = { get finish_reason() { throw new Error('no'); } };
    expect(await client.emitSignal(L5, 'a', Severity.INFO, hostile)).toBe(false);
    expect(await client.emitSignal(L5, 'a', Severity.INFO, { finish_reason: cyclic, output_tokens: 10n })).toBe(true);
    expect(await client.emitSignal(L5, undefined as any)).toBe(true);
    expect(await client.sendSignals([null as any, build()])).toBe(1);
  });

  test('the middleware emits once and survives bodies that are not JSON', async () => {
    await start();
    const cyclic: any = {};
    cyclic.self = cyclic;
    const middleware = argusMiddleware({ client, includeRequestBody: true });
    const sent: any[] = [];
    // As Express does: send() with an object calls send() again with the text
    const res: any = {
      statusCode: 201,
      send(data: any) {
        if (typeof data === 'object') return this.send('text');
        sent.push(data);
        return this;
      },
    };
    middleware({ path: '/x', method: 'GET', headers: {}, body: cyclic } as any, res, () => undefined);
    res.send({ a: 1 });
    expect(sent).toEqual(['text']);
    await client.flush();
    expect(argus.signals).toHaveLength(1);
    expect(argus.signals[0].context_l9).toEqual({ method: 'GET', path: '/x', status_code: 201 });
  });

  test('observed routes work with a client that is not ready', async () => {
    const closed = new ArgusClient({ baseUrl: 'http://127.0.0.1:1', apiKey: KEY });
    const descriptor: PropertyDescriptor = { value: async () => 'result' };
    observeRoute(L5, 'a', closed)({}, 'route', descriptor);
    expect(await descriptor.value({ headers: {} }, {}, () => undefined)).toBe('result');
  });
});

describe('the key', () => {
  test.each([
    ['http://argus.example.com:8080', true], ['HTTP://10.0.0.5', true], ['http://localhost.example.com', true],
    ['http://127.0.0.1.example.com', true], ['http://u:pw@argus.example.com', true],
    ['https://argus.example.com', false], ['http://localhost:8080', false], ['http://127.1.2.3', false],
    ['http://[::1]:8080', false], ['http://argus.localhost', false],
  ])('over plain http to %s: warns %s', (baseUrl, warns) => {
    new ArgusClient({ baseUrl });
    expect(logged.join()).not.toContain('plain http');
    new ArgusClient({ baseUrl, apiKey: KEY });
    expect(logged.filter((text) => text.includes('plain http'))).toHaveLength(warns ? 1 : 0);
    expect(logged.join()).not.toContain('pw');
  });

  test('is not shown when the client is printed', async () => {
    await start();
    await client.emitSignal(L5, 'a');
    expect(inspect(client, { depth: 20, showHidden: true })).not.toContain(KEY);
    expect(JSON.stringify(client) ?? '').not.toContain(KEY);
  });

  test('can end with a newline, and is not used if it cannot be a header', async () => {
    await start([], { apiKey: KEY + '\n' });
    await client.emitSignal(L5, 'a');
    await client.flush();
    expect(argus.requests[0].headers['x-argus-api-key']).toBe(KEY);
    await client.close();
    new ArgusClient({ apiKey: KEY + '\nX: y' });
    expect(logged.join()).toContain('apiKey');
  });

  test.each(['localhost:8080', 'http://[::1', 'ftp://x', ''])('a URL like %p is reported at start', async (baseUrl) => {
    client = new ArgusClient({ baseUrl, apiKey: KEY });
    expect(logged.join()).toContain('baseUrl');
    await client.initialize();
    await client.emitSignal(L5, 'a');
    expect(await client.flush()).toBe(true); // not tried again
  });

  test('is missed at start', async () => {
    client = new ArgusClient('http://127.0.0.1:1');
    await client.initialize();
    expect(logged.join()).toContain('apiKey');
  });
});
