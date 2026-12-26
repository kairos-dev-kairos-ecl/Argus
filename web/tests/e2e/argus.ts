/**
 * Starts what the browser tests need: argus built from this tree, on databases of its
 * own (see harness/harness_test.go), and the production build of the dashboard.
 *
 * It needs Go and the variables ARGUS_TEST_POSTGRES_DSN and ARGUS_TEST_CLICKHOUSE_DSN,
 * which are those of the Go integration tests.
 */
import { execFile, spawn, type ChildProcess } from 'node:child_process'
import { createHmac } from 'node:crypto'
import { mkdtemp, rm } from 'node:fs/promises'
import { createServer, type AddressInfo } from 'node:net'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { createInterface } from 'node:readline'
import { promisify } from 'node:util'
import type { Locator } from '@playwright/test'

const root = resolve(import.meta.dirname, '../../..')

export interface Argus {
  /** Where the dashboard is */
  url: string
  /** Of the first run. Not for output */
  setupCode: string
  /** Puts an app into the database whose ID the server would refuse */
  addOldApp(appID: string): Promise<void>
  stop(): Promise<void>
}

async function freePort(): Promise<number> {
  const server = createServer()
  await new Promise<void>((done) => server.listen(0, '127.0.0.1', done))
  const { port } = server.address() as AddressInfo
  await new Promise((done) => server.close(done))
  return port
}

/** The JSON lines that a program prints, each for whoever waits for it. */
class Output {
  private seen: Record<string, unknown>[] = []
  private failed: Error | null = null
  private waiting = new Set<() => void>()

  constructor(program: ChildProcess) {
    createInterface({ input: program.stdout! }).on('line', (line) => {
      try {
        this.seen.push(JSON.parse(line))
      } catch {
        // The output of the test itself says why it failed. It never has a secret
        if (!line.startsWith('{') && /FAIL|Error|must be set|failed/.test(line)) console.error(line)
      }
      this.waiting.forEach((check) => check())
    })
    program.on('close', () => {
      this.failed = new Error('the server has ended')
      this.waiting.forEach((check) => check())
    })
  }

  async find(what: string, matches: (entry: Record<string, unknown>) => boolean): Promise<Record<string, unknown>> {
    return new Promise((done, fail) => {
      const finish = (act: () => void) => {
        clearTimeout(timer)
        this.waiting.delete(check)
        act()
      }
      const check = () => {
        const entry = this.seen.find(matches)
        if (entry) finish(() => done(entry))
        else if (this.failed) finish(() => fail(this.failed))
      }
      const timer = setTimeout(() => finish(() => fail(new Error(`no ${what} in the output of the server`))), 180_000)
      this.waiting.add(check)
      check()
    })
  }
}

export async function startArgus(): Promise<Argus> {
  const temp = await mkdtemp(join(tmpdir(), 'argus-e2e-'))
  const stops: (() => Promise<unknown>)[] = [
    () => rm(temp, { recursive: true, force: true, maxRetries: 20, retryDelay: 250 }),
  ]
  const stop = async () => {
    while (stops.length) await stops.pop()!()
  }
  try {
    const program = join(temp, process.platform === 'win32' ? 'harness.exe' : 'harness')
    await promisify(execFile)('go', ['test', '-c', '-tags', 'integration', '-o', program, './web/tests/e2e/harness'], { cwd: root })

    const address = `127.0.0.1:${await freePort()}`
    const harness = spawn(program, ['-test.v', '-test.timeout=30m'], {
      cwd: temp,
      env: { ...process.env, ARGUS_E2E_ADDR: address, ARGUS_E2E_ROOT: root },
      stdio: ['pipe', 'pipe', 'inherit'],
    })
    const ended = new Promise((done) => harness.on('close', done))
    stops.push(() => {
      harness.stdin.end()
      return ended
    })
    const output = new Output(harness)
    await output.find('address', (entry) => entry.msg === 'HTTP server listening')
    const { setup_code } = await output.find('setup code', (entry) => 'setup_code' in entry)

    // In a process of its own: Playwright changes how modules load, which Vite's do not survive
    const web = join(root, 'web')
    const vite = join(web, 'node_modules/vite/bin/vite.js')
    const env = { ...process.env, ARGUS_API_URL: `http://${address}` } // for vite.config.ts
    const dist = join(temp, 'dist')
    await promisify(execFile)(process.execPath, [vite, 'build', '--logLevel', 'error', '--outDir', dist], { cwd: web, env })
    const url = `http://127.0.0.1:${await freePort()}`
    const dashboard = spawn(process.execPath,
      [vite, 'preview', '--outDir', dist, '--host', '127.0.0.1', '--port', new URL(url).port, '--strictPort'],
      { cwd: web, env, stdio: 'ignore' })
    const closed = new Promise((done) => dashboard.on('close', done))
    stops.push(() => {
      dashboard.kill()
      return closed
    })
    for (let tries = 0; !(await fetch(url).then((r) => r.ok, () => false)); tries++) {
      if (tries === 100 || dashboard.exitCode !== null) throw new Error('the dashboard does not start')
      await new Promise((done) => setTimeout(done, 200))
    }

    return {
      url,
      setupCode: String(setup_code),
      async addOldApp(appID) {
        harness.stdin.write(JSON.stringify(appID) + '\n')
        await output.find('app', (entry) => entry.app === appID)
      },
      stop,
    }
  } catch (error) {
    await stop()
    throw error
  }
}

/** Types something that must not be in the output. Playwright reports what fill gets. */
export async function fillSecret(field: Locator, value: string): Promise<void> {
  await field.fill('')
  await field.focus()
  await field.page().keyboard.insertText(value)
}

/** Waits if a TOTP code from now could be out of date before the server has it. */
export async function awaitFreshStep(): Promise<void> {
  const left = 30_000 - (Date.now() % 30_000)
  if (left < 5_000) await new Promise((done) => setTimeout(done, left + 100))
}

/** The code of an authenticator app for the current step, or some steps from it (RFC 6238). */
export function totp(secret: string, steps = 0): string {
  let bits = ''
  for (const letter of secret) {
    bits += 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'.indexOf(letter).toString(2).padStart(5, '0')
  }
  const key = Buffer.from((bits.match(/.{8}/g) ?? []).map((byte) => parseInt(byte, 2)))
  const counter = Buffer.alloc(8)
  counter.writeBigUInt64BE(BigInt(Math.floor(Date.now() / 30_000) + steps))
  const mac = createHmac('sha1', key).update(counter).digest()
  const number = mac.readUInt32BE(mac[19] & 15) & 0x7fffffff
  return String(number % 1_000_000).padStart(6, '0')
}
