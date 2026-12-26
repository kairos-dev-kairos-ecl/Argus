import { randomBytes } from 'node:crypto'
import { mkdir } from 'node:fs/promises'
import { join, resolve } from 'node:path'
import { expect, test, type Browser, type Locator, type Page, type WebSocketRoute } from '@playwright/test'
import { awaitFreshStep, fillSecret, startArgus, totp, type Argus } from './argus'

/**
 * The dashboard against a real server, from an empty database on. The tests follow
 * each other in one browser: the server allows five logins a minute, and a copy of a
 * refresh cookie would end the session.
 */
test.describe.configure({ mode: 'serial' })

const email = 'admin@example.com'
const password = randomBytes(12).toString('hex')
const screenshots = resolve(import.meta.dirname, '../../test-results/pages')

let argus: Argus
let page: Page
/** API keys by the ID of their app */
const keys: Record<string, string> = {}

test.beforeAll(async ({ browser }) => {
  test.setTimeout(300_000)
  await mkdir(screenshots, { recursive: true })
  argus = await startArgus()
  page = await openPage(browser)
})

test.afterAll(async () => {
  test.setTimeout(120_000)
  await page?.close()
  await argus?.stop()
})

/** What the dashboard asked of other sites, which a closed network does not have */
const elsewhere = new Set<string>()

/** A page of somebody who is not signed in. */
async function openPage(browser: Browser): Promise<Page> {
  const opened = await browser.newPage({ baseURL: argus.url, viewport: { width: 1440, height: 900 } })
  const check = (url: string) => {
    const { origin, protocol } = new URL(url.replace(/^ws/, 'http'))
    if (origin !== argus.url && protocol !== 'data:' && protocol !== 'blob:') elsewhere.add(origin)
  }
  opened.on('request', (request) => check(request.url()))
  opened.on('websocket', (socket) => check(socket.url()))
  return opened
}

async function shoot(name: string, mask: Locator[] = []) {
  await page.screenshot({ path: join(screenshots, `${name}.png`), mask })
}

async function signIn() {
  await page.getByLabel('Email').fill(email)
  await fillSecret(page.getByLabel('Password'), password)
  await page.getByRole('button', { name: 'Authenticate' }).click()
}

async function signOut() {
  await page.getByRole('button', { name: 'Sign out' }).click()
  await expect(page.getByRole('button', { name: 'Authenticate' })).toBeVisible()
}

/** Goes to a page as a user does, without loading the dashboard again. */
async function follow(link: string) {
  await page.getByRole('navigation').getByRole('link', { name: link, exact: true }).click()
}

/** Reads a key that is shown once, checking that it is one without printing it. */
async function readKey(): Promise<string> {
  const key = (await page.getByTestId('new-key').textContent()) ?? ''
  expect(/^\S{20,}$/.test(key.trim()), 'a key is shown').toBe(true)
  return key.trim()
}

async function send(appID: string, signal: Record<string, unknown> = {}): Promise<string> {
  const id = randomBytes(8).toString('hex')
  const response = await fetch(`${argus.url}/v1/signals`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'X-Argus-API-Key': keys[appID] },
    body: JSON.stringify({
      signal_id: id, trace_id: `trace-${id}`, span_id: id, timestamp: new Date().toISOString(),
      layer: 'L10_APPLICATION', category: 'test.signal', severity: 'INFO', duration_ms: 12,
      source: { app_id: appID, sdk_version: '1' }, ...signal,
    }),
  })
  expect(response.status).toBe(201)
  return `trace-${id}`
}

test('sets up the server with the code from its log', async () => {
  await page.goto('/')
  await expect(page).toHaveURL(/\/setup$/)
  await expect(page.getByText('log of the server')).toBeVisible() // where the code is

  await fillSecret(page.getByLabel('Setup code'), 'not-the-code')
  await page.getByLabel('Email').fill(email)
  await page.getByLabel('Display name').fill('Zoë Admin') // not ASCII, for the token
  await fillSecret(page.getByLabel(/^Password/), 'fourteen-chars')
  await fillSecret(page.getByLabel('Confirm password'), 'fourteen-chars')
  await page.getByRole('button', { name: 'Next' }).click()
  await expect(page.getByRole('alert')).toContainText('at least 15 characters')
  await fillSecret(page.getByLabel(/^Password/), password)
  await fillSecret(page.getByLabel('Confirm password'), password)
  await shoot('setup-account', [page.getByLabel('Setup code')])
  await page.getByRole('button', { name: 'Next' }).click()

  await page.getByLabel('Instance name').fill('Test')
  await page.getByLabel('App name').fill('My First App!')
  await expect(page.getByLabel('App ID')).toHaveValue('my-first-app')
  await page.getByLabel('App ID').fill('first-app')
  await page.getByLabel('App name').fill('First') // does not undo what was typed
  await expect(page.getByLabel('App ID')).toHaveValue('first-app')
  await shoot('setup-app')
  await page.getByRole('button', { name: 'Create instance' }).click()

  // Back at the code, with what the server said
  await expect(page.getByRole('alert')).toContainText('setup code')
  await fillSecret(page.getByLabel('Setup code'), argus.setupCode)
  await page.getByRole('button', { name: 'Next' }).click()
  await page.getByRole('button', { name: 'Create instance' }).click()

  keys['first-app'] = await readKey()
  await shoot('setup-key', [page.getByTestId('new-key')])
  await page.getByRole('button', { name: /saved it/i }).click()
  await page.getByRole('button', { name: 'Go to dashboard' }).click()
  await expect(page.getByText('Live', { exact: true })).toBeVisible()
  await expect(page.getByText('Zoë Admin')).toBeVisible()
})

test('says when signing out failed, and signs out for good', async () => {
  await page.route('**/api/v1/auth/logout', (route) =>
    route.fulfill({ status: 503, json: { error: 'service unavailable' } }))
  await page.getByRole('button', { name: 'Sign out' }).click()
  await expect(page.getByRole('alert')).toContainText('still signed in')
  await shoot('sign-out-failed')
  await page.unroute('**/api/v1/auth/logout')

  await page.getByRole('button', { name: 'Try again' }).click()
  await expect(page.getByRole('button', { name: 'Authenticate' })).toBeVisible()
  await page.goto('/')
  await expect(page.getByRole('button', { name: 'Authenticate' })).toBeVisible()
})

test('turns on MFA and signs in with it', async () => {
  await fillSecret(page.getByLabel('Password'), 'a wrong password')
  await page.getByLabel('Email').fill(email)
  await page.getByRole('button', { name: 'Authenticate' }).click()
  await expect(page.getByRole('alert')).toContainText('invalid credentials')
  await signIn()

  await follow('Profile')
  await page.getByRole('button', { name: 'MFA' }).click()
  await fillSecret(page.getByLabel('Current password'), 'a wrong password')
  await page.getByRole('button', { name: 'Begin enrollment' }).click()
  await expect(page.getByRole('alert')).toContainText('password not accepted')
  await fillSecret(page.getByLabel('Current password'), password)
  await page.getByRole('button', { name: 'Begin enrollment' }).click()
  await expect(page.getByAltText('MFA QR code')).toBeVisible()
  const secretText = page.getByTestId('mfa-secret')
  const secret = ((await secretText.textContent()) ?? '').trim()
  expect(/^[A-Z2-7]{16,}$/.test(secret), 'the key can be typed into an app').toBe(true)
  await shoot('mfa-enroll', [secretText, page.getByAltText('MFA QR code')])

  // The step before, so that the login below can have the current one: each works once
  await awaitFreshStep()
  await fillSecret(page.getByLabel('6-digit code'), totp(secret, -1))
  await page.getByRole('button', { name: 'Verify' }).click()
  const backupCodes = page.getByTestId('backup-codes')
  await expect(backupCodes.getByRole('listitem')).toHaveCount(8)
  await shoot('mfa-enabled', [backupCodes])

  await signOut()
  await signIn()
  await expect(page.getByLabel('6-digit authenticator code')).toBeVisible()
  await shoot('mfa-challenge')
  await fillSecret(page.getByLabel('6-digit authenticator code'), '000000')
  await page.getByRole('button', { name: 'Verify' }).click()
  await expect(page.getByRole('alert')).toContainText('invalid TOTP code')
  await awaitFreshStep()
  await fillSecret(page.getByLabel('6-digit authenticator code'), totp(secret))
  await page.getByRole('button', { name: 'Verify' }).click()
  await expect(page.getByText('Live', { exact: true })).toBeVisible()
})

test('creates an app and shows its signals live', async () => {
  await follow('Apps')
  await page.getByRole('button', { name: 'New app' }).click()
  await page.getByLabel('Name').fill('Live App')
  await expect(page.getByLabel('App ID')).toHaveValue('live-app')
  await shoot('app-create')
  await page.getByRole('button', { name: 'Create', exact: true }).click()
  keys['live-app'] = await readKey()
  await shoot('app-key', [page.getByTestId('new-key')])
  await page.getByRole('button', { name: 'Done' }).click()
  await expect(page.getByRole('cell', { name: 'live-app', exact: true })).toBeVisible()

  await page.getByRole('row', { name: /live-app/ }).getByRole('button', { name: 'Keys' }).click()
  await page.getByRole('button', { name: 'Rotate' }).click()
  await page.getByRole('button', { name: 'Replace key' }).click()
  const old = keys['live-app']
  keys['live-app'] = await readKey()
  expect(keys['live-app'] !== old, 'the new key is another').toBe(true)
  await page.getByRole('button', { name: 'Done' }).click()
  await shoot('apps')

  await follow('Telemetry')
  await expect(page.getByText('Live', { exact: true })).toBeVisible()
  await expect(page.getByText('0 signals')).toBeVisible()
  // From here on only the stream can bring it
  const asked: string[] = []
  page.on('request', (request) => {
    if (new URL(request.url()).pathname === '/v1/signals') asked.push(request.url())
  })
  await send('live-app')
  await expect(page.getByText('1 signal', { exact: true })).toBeVisible()
  expect(asked).toEqual([])
  await shoot('dashboard')
})

// Runs if any part of a signal is taken for HTML
const hostile = '<img src=x onerror="window.pwned=1">'

const hasRun = () => page.evaluate(() => 'pwned' in window)

async function expectOnlyText() {
  expect(await hasRun(), 'part of a signal has run as a script').toBe(false)
  await expect(page.locator('img[src="x"]')).toHaveCount(0)
}

/** Moves the mouse over the chart until a tooltip shows the text, or runs it. */
async function hoverChart(text: string) {
  const chart = page.getByTestId('pipeline-chart')
  const box = (await chart.boundingBox())!
  const tooltip = chart.getByText(text)
  for (let round = 0; round < 3; round++) {
    for (let x = 0.03; x < 1; x += 0.03) {
      for (let y = 0.1; y < 0.95; y += 0.08) {
        await page.mouse.move(box.x + box.width * x, box.y + box.height * y)
        if ((await tooltip.first().isVisible()) || (await hasRun())) return
      }
    }
  }
  throw new Error('no tooltip with the text')
}

test('shows signals with HTML in them as text', async () => {
  await argus.addOldApp(hostile)
  await follow('Profile')
  await page.getByRole('button', { name: 'API keys' }).click()
  await page.getByLabel('Key name').fill(hostile)
  await page.getByLabel('App', { exact: true }).selectOption(hostile)
  await shoot('api-key-create')
  await page.getByRole('button', { name: 'Create', exact: true }).click()
  keys[hostile] = await readKey()
  const trace = await send(hostile, { category: hostile, layer: 'L3_TOKENIZER' })
  await expectOnlyText()

  // It is stored within seconds
  await expect(async () => {
    await page.goto('/topology')
    await expect(page.getByTestId('pipeline-chart')).toBeVisible({ timeout: 5_000 })
    await hoverChart(hostile)
  }).toPass({ timeout: 60_000 })
  await expectOnlyText()
  await shoot('topology-tooltip')

  await page.goto(`/trace/${trace}`)
  const span = page.locator('.react-flow__node').first()
  await expect(span).toContainText(hostile)
  await span.hover()
  await expect(page.getByRole('tooltip')).toContainText(hostile)
  await shoot('trace-tooltip')
  await expectOnlyText()

  // What the server cannot send today, because a layer is a number there
  await page.route('**/api/v1/overview', (route) => route.fulfill({ json: {
    app_layers: [{ app_id: hostile, layer: hostile, cnt: 1 }, { app_id: hostile, layer: 1, cnt: hostile },
      { app_id: hostile, layer: 2, cnt: 1 }],
    signal_counts: [{ t: hostile, cnt: hostile }], latency: [{ t: hostile, p99: hostile }],
    kpis: { hr: hostile, prev_hr: 1, apps: hostile }, p99: 1, busiest_layer: { layer: hostile, cnt: 1 },
  } }))
  await page.route('**/api/v1/traces/*', (route) => route.fulfill({ json: {
    trace_id: hostile, duration_ms: hostile, detections: [],
    spans: [{ signal_id: 's', layer: hostile, start_time: hostile, duration_ms: hostile, status: 'ok', message: hostile }],
  } }))
  await page.goto('/topology')
  await hoverChart(hostile)
  await expectOnlyText()
  for (const chart of await page.locator('canvas').all()) await chart.hover()
  await expectOnlyText()
  await page.goto(`/trace/${trace}`)
  await expect(span).toContainText(`${hostile} · ${hostile}`) // its layer and its message
  await span.hover()
  await expect(page.getByRole('tooltip')).toContainText(hostile)
  await expectOnlyText()
  await page.unrouteAll({ behavior: 'ignoreErrors' })
})

test('stays signed in while the server cannot refresh', async () => {
  const refresh = '**/api/v1/auth/refresh'
  const unauthorized = '**/api/v1/apps'
  // The access token has expired
  await page.goto('/dashboard')
  await expect(page.getByText('Live', { exact: true })).toBeVisible()
  await page.route(unauthorized, (route) => route.fulfill({ status: 401, json: { error: 'unauthorized' } }))
  for (const answer of [429, 503, 0]) {
    await page.route(refresh, (route) => answer
      ? route.fulfill({ status: answer, json: { error: 'not now' } }) : route.abort('connectionrefused'))
    await follow('Apps')
    await expect(page.getByRole('alert')).toBeVisible()
    await expect(page.getByRole('button', { name: 'Sign out' })).toBeVisible()
    await page.unroute(refresh)
    await follow('Telemetry')
  }

  // The same when the dashboard loads: it waits instead of asking for a password
  await page.route(refresh, (route) => route.fulfill({ status: 503, json: { error: 'service unavailable' } }))
  await page.goto('/apps')
  await expect(page.getByRole('alert')).toContainText('service unavailable')
  await shoot('server-unavailable')
  await page.unroute(refresh)
  await page.unroute(unauthorized)
  await page.getByRole('button', { name: 'Try again' }).click()
  await expect(page.getByRole('cell', { name: 'live-app', exact: true })).toBeVisible()
})

test('opens the stream again, more slowly each time, and refreshes once', async () => {
  const opened: { at: number; first: string }[] = []
  let refreshes = 0
  let end: (socket: WebSocketRoute) => void = (socket) => socket.close({ code: 1013, reason: 'too many streams' })
  await page.routeWebSocket('**/v1/signals/stream', (socket) => {
    socket.onMessage((message) => {
      const { type, token } = JSON.parse(String(message))
      opened.push({ at: Date.now(), first: type === 'auth' && typeof token === 'string' ? 'auth' : 'something else' })
      end(socket)
    })
  })
  page.on('request', (request) => {
    if (request.url().endsWith('/auth/refresh')) refreshes++
  })
  await page.goto('/dashboard')
  await expect(page.getByText('Reconnecting')).toBeVisible()
  await expect(() => expect(opened.length).toBeGreaterThanOrEqual(4)).toPass({ timeout: 30_000 })
  expect(new Set(opened.map((o) => o.first))).toEqual(new Set(['auth']))
  const waits = opened.slice(1).map((o, i) => o.at - opened[i].at)
  expect(waits[0]).toBeGreaterThan(400)
  expect(waits[2]).toBeGreaterThan(1_500)

  end = (socket) => socket.close({ code: 1008, reason: 'authentication failed' })
  await expect(page.getByText('Stream stopped')).toBeVisible({ timeout: 40_000 })
  const before = { opened: opened.length, refreshes }
  await page.waitForTimeout(3_000)
  expect({ opened: opened.length, refreshes }).toEqual(before)
  expect(refreshes, 'one when the page loaded, one for the stream').toBe(2)
  await shoot('stream-stopped')

  end = (socket) => socket.send(JSON.stringify({ type: 'ready' }))
  await page.getByRole('button', { name: 'Reconnect' }).click()
  await expect(page.getByText('Live', { exact: true })).toBeVisible()
})

test('gives each role what it may use', async ({ browser }) => {
  await page.goto('/users')
  const invite = async (name: string, role: string) => {
    await page.getByRole('button', { name: 'Invite user' }).click()
    await page.getByLabel('Email').fill(`${name}@example.com`)
    await page.getByLabel('Role', { exact: true }).selectOption(role)
    await page.getByRole('button', { name: 'Create invite' }).click()
    const link = await page.getByLabel('Invite link').inputValue()
    await page.getByRole('button', { name: 'Cancel' }).click()

    const other = await openPage(browser)
    const { pathname, search } = new URL(link, argus.url)
    await other.goto(pathname + search)
    await other.getByLabel('Display name').fill(name)
    await fillSecret(other.getByLabel(/^Password/), 'fourteen-chars')
    await fillSecret(other.getByLabel('Confirm password'), 'fourteen-chars')
    await other.getByRole('button', { name: 'Create account' }).click()
    await expect(other.getByRole('alert')).toContainText('at least 15 characters')
    await fillSecret(other.getByLabel(/^Password/), password)
    await fillSecret(other.getByLabel('Confirm password'), password)
    await other.getByRole('button', { name: 'Create account' }).click()
    await expect(other.getByText('Live', { exact: true })).toBeVisible()
    return other
  }

  const analyst = await invite('analyst', 'analyst')
  const nav = analyst.getByRole('navigation')
  await expect(nav.getByRole('link', { name: 'Hunting' })).toBeVisible()
  await expect(nav.getByRole('link', { name: 'Apps' })).toHaveCount(0)
  await nav.getByRole('link', { name: 'Profile' }).click()
  await analyst.getByRole('button', { name: 'API keys' }).click()
  await analyst.getByLabel('Key name').fill('mine')
  await analyst.getByLabel('App ID').fill('no-such-app')
  await analyst.getByRole('button', { name: 'Create', exact: true }).click()
  await expect(analyst.getByRole('alert')).toContainText('no app with this app_id')
  await analyst.getByLabel('App ID').fill('live-app')
  await analyst.getByRole('button', { name: 'Create', exact: true }).click()
  await expect(analyst.getByTestId('new-key')).toBeVisible()
  await analyst.screenshot({ path: join(screenshots, 'analyst-key.png'), mask: [analyst.getByTestId('new-key')] })

  const viewer = await invite('viewer', 'viewer')
  await expect(viewer.getByRole('link', { name: 'Traces' })).toBeVisible()
  await expect(viewer.getByRole('link', { name: 'Hunting' })).toHaveCount(0)
  await viewer.goto('/query')
  await expect(viewer.getByText('Insufficient permissions')).toBeVisible()

  // A role and a status of somebody else, which end that user's session
  await page.reload()
  const row = page.getByRole('row', { name: /viewer@example\.com/ })
  await row.getByLabel(/^Role of/).selectOption('analyst')
  await expect(row.getByLabel(/^Role of/)).toHaveValue('analyst')
  await row.getByRole('button', { name: 'Deactivate' }).click()
  await expect(row).toContainText('deactivated')
  await shoot('users')
  await viewer.goto('/')
  await expect(viewer.getByRole('button', { name: 'Authenticate' })).toBeVisible()
  await analyst.close()
  await viewer.close()
})

test('keeps the cursor while somebody types a query', async () => {
  await page.goto('/query')
  const editor = page.locator('.cm-content')
  await editor.click()
  await page.keyboard.press('ControlOrMeta+a')
  await page.keyboard.type('SELECT 42 AS answer', { delay: 20 })
  await expect(editor).toHaveText('SELECT 42 AS answer')
  await expect(editor).toBeFocused()
  await page.keyboard.press('ControlOrMeta+Enter') // with the query as it is now
  await expect(page.getByText('answer', { exact: false }).nth(1)).toBeVisible()
  await shoot('query-typed')
})

test('changes the password and ends the other sessions', async () => {
  await page.goto('/profile')
  await page.getByRole('button', { name: 'Sessions' }).click()
  await expect(page.getByText('Current', { exact: true })).toBeVisible()
  await shoot('sessions')
  await page.getByRole('button', { name: 'Password' }).click()
  await fillSecret(page.getByLabel('Current password'), password)
  await fillSecret(page.getByLabel('New password', { exact: false }).first(), password + '-2')
  await fillSecret(page.getByLabel('Confirm new password'), password + '-2')
  await page.getByRole('button', { name: 'Change password' }).click()
  await expect(page.getByRole('status')).toContainText('Password updated')

  // The server has ended the session: only now does the dashboard ask for a login
  await page.route('**/api/v1/auth/refresh', (route) => route.fulfill({ status: 401, json: { error: 'invalid refresh token' } }))
  await page.route('**/api/v1/apps', (route) => route.fulfill({ status: 401, json: { error: 'unauthorized' } }))
  await follow('Apps')
  await expect(page.getByRole('button', { name: 'Authenticate' })).toBeVisible()
})

test('has all it needs, fonts too, on its own server', async () => {
  // The pages that no other test visits. The cookie is still good: the refusals were made up
  await page.unrouteAll({ behavior: 'ignoreErrors' })
  for (const path of ['/query', '/incidents', '/alerts', '/audit', '/kairos', '/rules', '/connectors', '/config', '/settings']) {
    await page.goto(path)
    await expect(page.getByRole('button', { name: 'Sign out' })).toBeVisible()
  }
  expect([...elsewhere]).toEqual([])
  const fonts = await page.evaluate(async () => {
    await document.fonts.ready
    return [...document.fonts].filter((f) => f.status === 'loaded').map((f) => f.family.replace(/"/g, ''))
  })
  expect(new Set(fonts)).toEqual(new Set(['JetBrains Mono', 'Space Grotesk']))
})
