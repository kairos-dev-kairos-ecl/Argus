/**
 * The SDK against a real Argus server, which sdk/tests/with_server.py starts. Without
 * that these tests are skipped, and only these.
 */

import { randomUUID } from 'crypto';
import * as http from 'http';
import { ArgusClient, ArgusSignal, Layer, Severity, SignalBuilder } from '../src';
import { contextFields } from '../src/argus/context';

const url = process.env.ARGUS_TEST_SERVER_URL || '';
const appId = process.env.ARGUS_TEST_APP_ID || '';
const apiKey = process.env.ARGUS_TEST_API_KEY || '';

const withServer = url ? describe : describe.skip;

async function stored(category: string): Promise<any[]> {
  const query = new URLSearchParams({ app_id: appId, category, limit: '1000' });
  const headers = { Authorization: `Bearer ${process.env.ARGUS_TEST_ACCESS_TOKEN}` };
  const body = await new Promise<string>((resolve, reject) => {
    http.get(`${url}/v1/signals?${query}`, { headers }, (res) => {
      let text = '';
      res.on('data', (chunk) => (text += chunk)).on('end', () => resolve(text));
    }).on('error', reject);
  });
  return (JSON.parse(body).signals || []).filter((signal: any) => signal.category === category);
}

async function waitUntilStored(category: string, count: number): Promise<void> {
  let found: any[] = [];
  for (let i = 0; i < 100 && found.length < count; i++) {
    await new Promise((resolve) => setTimeout(resolve, 200));
    found = await stored(category);
  }
  expect(found).toHaveLength(count);
}

withServer('a real server (needs sdk/tests/with_server.py)', () => {
  jest.setTimeout(60000);
  let category: string;
  let client: ArgusClient;

  beforeEach(() => {
    category = 'sdk.typescript.' + randomUUID();
  });
  afterEach(async () => {
    await client.close();
    jest.restoreAllMocks();
  });

  test.each([['the app of the key', appId], ['no app', undefined]])('stores signals with %s', async (_, app) => {
    client = new ArgusClient({ baseUrl: url, apiKey, appId: app });
    await client.initialize();
    for (let i = 0; i < 250; i++) {
      expect(await client.emitSignal(Layer.L10_APPLICATION, category, Severity.HIGH, { user_id: 'u', mine: 1 }, 1.5)).toBe(true);
    }
    expect(await client.flush(20000)).toBe(true);
    expect(client.getStats().totalDropped).toBe(0);
    await waitUntilStored(category, 250);
  });

  test('accepts every context field', async () => {
    const samples: Record<string, unknown> = { s: 'x', f: 0.5, b: true, i: 1, l: 1, m: { a: 'b' } };
    const sample = (kind: any): unknown => {
      if (Array.isArray(kind)) return [sample(kind[0])];
      if (typeof kind === 'string') return samples[kind];
      return Object.fromEntries(Object.entries(kind).map(([name, part]) => [name, sample(part)]));
    };
    const signals: ArgusSignal[] = [];
    for (let layer = 1; layer <= 11; layer++) {
      signals.push(SignalBuilder.build(layer, category, '', '1', '1', 'test', 'i', 1, 1, undefined, undefined, undefined,
        sample(contextFields[layer]) as any));
    }
    client = new ArgusClient({ baseUrl: url, apiKey });
    await client.initialize();
    expect(await client.sendSignals(signals)).toBe(11);
    expect(await client.flush(20000)).toBe(true);
    expect(client.getStats().totalDropped).toBe(0);
    await waitUntilStored(category, 11);
  });

  test.each([['another app', 'another-app', true, '403'], ['a wrong key', undefined, false, '401']])(
    'refuses %s', async (_, app, rightKey, status) => {
      const error = jest.spyOn(console, 'error').mockImplementation(() => undefined);
      client = new ArgusClient({ baseUrl: url, apiKey: rightKey ? apiKey : 'argus_sk_wrong', appId: app });
      await client.initialize();
      await client.emitSignal(Layer.L10_APPLICATION, category);
      expect(await client.flush(20000)).toBe(true);
      expect(client.getStats().totalDropped).toBe(1);
      const text = error.mock.calls.join();
      expect([text.includes(status), text.includes(apiKey)]).toEqual([true, false]);
    });
});
