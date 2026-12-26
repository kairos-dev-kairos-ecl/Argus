import { defineConfig, devices } from '@playwright/test'

/**
 * The browser tests start their own server and dashboard: see tests/e2e/argus.ts, also
 * for what they need. Run them with npm run test:e2e.
 *
 * They use Chrome or Edge as installed. CI has Playwright's Chromium instead
 * (npx playwright install chromium). PLAYWRIGHT_CHANNEL chooses another, such as chrome.
 */
const installed = process.platform === 'win32' ? 'msedge' : 'chrome'
const channel = process.env.PLAYWRIGHT_CHANNEL ?? (process.env.CI ? undefined : installed)

// A failed test would else write what is on the page to a file, with passwords and keys
process.env.PLAYWRIGHT_NO_COPY_PROMPT = '1'

export default defineConfig({
  testDir: './tests/e2e',
  forbidOnly: !!process.env.CI,
  workers: 1,
  timeout: 90_000,
  expect: { timeout: 15_000 },
  // No traces, videos or automatic screenshots: they would hold passwords and keys
  reporter: 'list',
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'], channel } }],
})
