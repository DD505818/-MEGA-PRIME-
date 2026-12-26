import { test, expect, type Page } from '@playwright/test'

/**
 * Onboarding wizard E2E (dashboard-react/src/pages/Onboarding.tsx).
 * Local dev server only; no backend/credentials/orders. The wizard is shown
 * until localStorage op_onboarded=true, so each test starts un-onboarded.
 */

const STEP_TITLES = [
  'Welcome to OMEGA PRIME',
  'Authentication',
  'Risk Profile',
  'Exchange API Keys',
  'Wallet Connect',
  'Paper Trading',
  'System Check',
  'Ready',
]

async function gotoOnboarding(page: Page) {
  await page.addInitScript(() => localStorage.removeItem('op_onboarded'))
  await page.goto('/')
  await expect(page.getByTestId('onboarding')).toBeVisible()
}

async function continueTo(page: Page, title: string) {
  for (let i = 0; i < STEP_TITLES.length; i++) {
    if ((await page.getByTestId('onboarding-step-title').textContent()) === title) return
    await page.getByTestId('onboarding-continue').click()
  }
  await expect(page.getByTestId('onboarding-step-title')).toHaveText(title)
}

test.beforeEach(async ({ page }) => {
  // The wizard must never need a backend: fail loudly on API calls.
  await page.route('**/api/**', (route) => route.abort())
})

test('walks all 8 steps in order and launches the dashboard', async ({ page }) => {
  await gotoOnboarding(page)
  for (const [i, title] of STEP_TITLES.entries()) {
    await expect(page.getByTestId('onboarding-step-title')).toHaveText(title)
    await expect(page.getByTestId('onboarding-progress').locator('> div')).toHaveCount(8)
    const cta = page.getByTestId('onboarding-continue')
    await expect(cta).toHaveText(i === STEP_TITLES.length - 1 ? 'Launch Dashboard' : 'Continue')
    await cta.click()
  }
  // Onboarding complete: wizard gone, dashboard shell shown, flag persisted.
  await expect(page.getByTestId('onboarding')).toHaveCount(0)
  await expect(page.getByRole('link', { name: 'Market' })).toBeVisible()
  expect(await page.evaluate(() => localStorage.getItem('op_onboarded'))).toBe('true')
})

test('risk profile presets and sliders update the displayed limits', async ({ page }) => {
  await gotoOnboarding(page)
  await continueTo(page, 'Risk Profile')
  await expect(page.getByText('Max Daily Loss: 2%')).toBeVisible()
  await expect(page.getByText('Max Drawdown: 10%')).toBeVisible()

  await page.getByRole('button', { name: 'Conservative' }).click()
  await expect(page.getByText('Max Daily Loss: 1%')).toBeVisible()
  await expect(page.getByText('Max Drawdown: 5%')).toBeVisible()
  await expect(page.getByTestId('max-daily-loss')).toHaveValue('1')
  await expect(page.getByTestId('max-drawdown')).toHaveValue('5')

  await page.getByRole('button', { name: 'Extreme' }).click()
  await expect(page.getByText('Max Daily Loss: 5%')).toBeVisible()
  await expect(page.getByText('Max Drawdown: 20%')).toBeVisible()

  await page.getByTestId('max-daily-loss').fill('3')
  await expect(page.getByText('Max Daily Loss: 3%')).toBeVisible()
})

test('paper trading step is locked on (LIVE cannot be enabled)', async ({ page }) => {
  await gotoOnboarding(page)
  await continueTo(page, 'Paper Trading')
  await expect(page.getByText('Paper Trading Mode')).toBeVisible()
  await expect(page.getByText(/LIVE locked/)).toBeVisible()
  const toggle = page.getByTestId('paper-toggle')
  await expect(toggle).toBeDisabled()
  await expect(toggle).toHaveAttribute('aria-pressed', 'true')
})

test('system check step lists each subsystem', async ({ page }) => {
  await gotoOnboarding(page)
  await continueTo(page, 'System Check')
  const check = page.getByTestId('system-check')
  for (const sys of ['WebSocket', 'Kafka', 'Risk Engine', 'Market Data', 'AI Models']) {
    await expect(check.getByText(sys, { exact: true })).toBeVisible()
  }
})

test('already-onboarded users skip the wizard', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('op_onboarded', 'true'))
  await page.goto('/')
  await expect(page.getByTestId('onboarding')).toHaveCount(0)
  await expect(page.getByRole('link', { name: 'Market' })).toBeVisible()
})
