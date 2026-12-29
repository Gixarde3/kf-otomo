import { expect, gotoApp, test, type Page } from './fixtures'

/**
 * The maintenance screen's window tools in a real browser: the zone-aware schedule, the
 * registry-fed exemption picker, the per-class preview, and what a save shows afterwards.
 *
 * What a unit test cannot show: that the preview answers through the service worker, that
 * `datetime-local` accepts what the page types into it, and that the page is usable at a
 * phone's width.
 */

async function signIn(page: Page, email: string): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').fill(email)
  await page.getByLabel('Password').fill('x')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

/** A `datetime-local` value `hours` from now, written as the given zone would show it. */
function localIn(hours: number, offsetHours: number): string {
  const when = new Date(Date.now() + (hours + offsetHours) * 3_600_000)
  const pad = (value: number): string => String(value).padStart(2, '0')
  return `${when.getUTCFullYear()}-${pad(when.getUTCMonth() + 1)}-${pad(when.getUTCDate())}T${pad(when.getUTCHours())}:00`
}

test('a scheduled window shows its UTC value and a per-class preview', async ({ page }) => {
  await signIn(page, 'admin@example.com')
  await gotoApp(page, '/admin/maintenance')

  await page.getByTestId('maintenance-mode').selectOption('hard')
  await page.getByTestId('maintenance-zone').selectOption('Asia/Singapore')
  await page.getByTestId('maintenance-starts').fill(localIn(3, 8))
  await page.getByTestId('maintenance-ends').fill(localIn(5, 8))
  await page.getByTestId('class-session.read').check()

  // The UTC value that will be saved is on screen, so the conversion is not on trust.
  await expect(page.getByTestId('maintenance-utc')).toContainText('UTC')

  // A scheduled window is not in force yet: nothing is denied until it starts.
  await expect(page.getByTestId('outcome-session.boot')).toContainText('Allowed')
  await page.getByTestId('maintenance-moment').selectOption('start')
  await expect(page.getByTestId('outcome-session.boot')).toContainText('Denied')
  await expect(page.getByTestId('outcome-session.read')).toContainText('warning')
  await expect(page.getByTestId('outcome-patch.read')).toContainText('Allowed')
})

test('saving shows when it takes effect and the audit entry it wrote', async ({ page }) => {
  await signIn(page, 'admin@example.com')
  await gotoApp(page, '/admin/maintenance')

  await page.getByTestId('maintenance-mode').selectOption('warning')
  await page.getByTestId('maintenance-message').fill('Heads up.')
  await page.getByTestId('maintenance-reason').fill('Rehearsal')
  await expect(page.getByTestId('maintenance-save')).not.toHaveAttribute('aria-disabled', 'true')
  await page.getByTestId('maintenance-save').click()

  await expect(page.getByTestId('maintenance-saved')).toContainText('Players are warned')
  const newest = page.locator('[data-testid^="audit-"]').first()
  await expect(newest).toContainText('just saved')
  await expect(newest).toContainText('Rehearsal')
})

test('live_ops cannot keep a write class open, and is told why', async ({ page }) => {
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/maintenance')

  await expect(page.getByTestId('class-session.write')).toBeDisabled()
  await expect(page.getByTestId('class-session.write-locked')).toContainText('admin role')
  await expect(page.getByTestId('class-session.read')).toBeEnabled()
})

test('the screen is usable at a phone width, with nothing scrolling sideways', async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 })
  await signIn(page, 'admin@example.com')
  await gotoApp(page, '/admin/maintenance')

  await expect(page.getByTestId('maintenance-mode')).toBeVisible()
  await expect(page.getByTestId('maintenance-classes')).toBeVisible()
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
  )
  expect(overflow).toBeLessThanOrEqual(0)
})
