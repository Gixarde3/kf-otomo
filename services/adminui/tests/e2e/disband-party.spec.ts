import { expect, gotoApp, PRODUCTION_WORD, serveAsLive, test, type Page } from './fixtures'

/**
 * Force-disband in a real browser: from a player's page, with the reason and the word LIVE
 * asks for (the page is served as LIVE; mock mode is dev), then the audit entry it wrote and
 * the party gone from the page.
 */

const MIKA = '0a7e0000-0000-4000-8000-000000000001'

async function signIn(page: Page, email: string): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').fill(email)
  await page.getByLabel('Password').fill('x')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

test('a live_ops user disbands a party with a reason, and the audit entry is shown', async ({
  page,
}) => {
  await serveAsLive(page)
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, `/admin/players/${MIKA}`)
  await expect(page.getByTestId('panel-profile')).toContainText('Tobias#0051')

  await page.getByTestId('disband-open').click()
  const dialog = page.getByTestId('disband-dialog')
  await expect(dialog.getByTestId('disband-members')).toContainText('Tobias#0051')
  const submit = dialog.getByTestId('disband-submit')
  await expect(submit).toHaveText('Disband party (2 players)')

  // Too short: nothing is sent, and the dialog says why.
  await dialog.getByTestId('disband-reason').fill('short')
  await expect(submit).toHaveAttribute('aria-disabled', 'true')
  await dialog.getByTestId('disband-live-confirm').fill(PRODUCTION_WORD)
  await submit.click()
  await expect(dialog).toContainText('at least 8 characters')

  await dialog.getByTestId('disband-reason').fill('Party stuck after a failed launch')
  await submit.click()

  await expect(dialog.getByTestId('disband-result')).toContainText('2 players were told')
  await expect(dialog.getByTestId('disband-audit-reason')).toContainText('Party stuck')
  await dialog.getByTestId('disband-done').click()

  // The page behind it is current: the party is gone.
  await expect(page.getByTestId('panel-profile')).toContainText('Not in a party')

  // And the audit log lists it, reached from inside the app: a full page load would reset
  // the fixture API's memory of the disband.
  await page.getByRole('link', { name: 'Audit', exact: true }).first().click()
  await expect(page).toHaveURL(/\/admin\/dashboard\/audit/)
  await expect(page.getByText('party.force_disband').first()).toBeVisible()
})

test('a viewer sees the party but cannot disband it, and is told why', async ({ page }) => {
  await signIn(page, 'viewer@example.com')
  await gotoApp(page, `/admin/players/${MIKA}`)
  await expect(page.getByTestId('disband-open')).toHaveAttribute('aria-disabled', 'true')
  await expect(page.getByTestId('disband-role-note')).toContainText('live_ops')
})

test('the list shows who is in a party, and offers the row action only to live_ops', async ({
  page,
}) => {
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/players?q=Mika')
  const row = page.locator('tbody tr', { hasText: 'Mika#0042' })
  await expect(row).toContainText('In a party')
  await expect(row.getByTestId('player-disband')).toBeVisible()
})
