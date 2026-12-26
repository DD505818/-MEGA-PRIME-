import { defineConfig, devices } from '@playwright/test'

/**
 * E2E for the dashboard-react onboarding wizard (src/pages/Onboarding.tsx).
 * Runs against the local Vite dev server only — no backend, no credentials,
 * no orders. PAPER-only: specs assert LIVE cannot be enabled in onboarding.
 */
const PORT = Number(process.env.E2E_PORT || 4173)
const BASE_URL = process.env.E2E_BASE_URL || `http://127.0.0.1:${PORT}`

export default defineConfig({
  testDir: './tests/e2e',
  timeout: 30_000,
  expect: { timeout: 5_000 },
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 1 : 0,
  reporter: process.env.CI ? 'github' : 'list',
  use: {
    baseURL: BASE_URL,
    trace: 'on-first-retry',
  },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'] } }],
  webServer: process.env.E2E_BASE_URL
    ? undefined
    : {
        command: `npm run dev -- --host 127.0.0.1 --port ${PORT} --strictPort`,
        url: BASE_URL,
        reuseExistingServer: !process.env.CI,
        timeout: 60_000,
      },
})
