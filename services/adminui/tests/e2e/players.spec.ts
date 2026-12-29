import { expect, gotoApp, PRODUCTION_WORD, serveAsLive, test, type Page } from './fixtures'

/**
 * Players, end to end against the fixture API: find a player in the list, open their
 * page, read the wallet, and grant a reward class. The grant test serves the page as LIVE
 * (`serveAsLive`; mock mode is dev), so the grant also goes through the type-to-confirm gate.
 */

async function signIn(page: Page, email: string): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').fill(email)
  await page.getByLabel('Password').fill('x')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

test('list, then a player, then a grant that moves the wallet', async ({ page }) => {
  await serveAsLive(page)
  await signIn(page, 'liveops@example.com')

  // The menu has the new sections.
  await gotoApp(page, '/admin/players')
  await expect(page.getByTestId('players-page')).toBeVisible()
  await expect(page.getByTestId('player-link')).toHaveCount(50)

  // Search by the start of a name, then open the one match.
  await page.getByTestId('players-search').fill('mik')
  await page.getByTestId('players-submit').click()
  await expect(page).toHaveURL(/\/admin\/players\?q=mik$/)
  await expect(page.getByTestId('player-link')).toHaveText(['Mika#0042'])
  await page.getByTestId('player-link').click()

  await expect(page).toHaveURL(/\/admin\/players\/0a7e0000-0000-4000-8000-000000000001$/)
  await expect(page.getByRole('heading', { level: 1, name: 'Mika#0042' })).toBeVisible()
  await expect(page.getByTestId('panel-profile')).toContainText('In game')
  await expect(page.getByTestId('profile-ext')).toContainText('Tail Wagger')

  // The wallet, before.
  await page.getByTestId('player-tab-economy').click()
  await expect(page.getByTestId('wallet')).toContainText('4,200')

  // Grant: a class and a reason, never an amount; LIVE asks for the word.
  await page.getByTestId('grant-open').click()
  const dialog = page.getByTestId('grant-dialog')
  await expect(dialog).toBeVisible()
  await expect(dialog.getByLabel(/amount/i)).toHaveCount(0)
  await dialog.getByTestId('grant-class').fill('starter_pack')
  await dialog.getByTestId('grant-reason').fill('Compensation for the 28 October outage')

  // Review first: what is about to happen, to whom, and the wallet as it stands.
  await dialog.getByTestId('grant-review-open').click()
  await expect(dialog.getByTestId('grant-review')).toContainText('starter_pack')
  await expect(dialog.getByTestId('grant-review-wallet')).toContainText('4,200')

  const submit = dialog.getByTestId('grant-submit')
  await expect(submit).toHaveText('Grant starter_pack')
  // ion-button is a custom element, so Playwright reads its state from aria-disabled.
  await expect(submit).toHaveAttribute('aria-disabled', 'true')
  await dialog.getByTestId('grant-live-confirm').fill(PRODUCTION_WORD)
  await expect(submit).not.toHaveAttribute('aria-disabled', 'true')
  await submit.click()

  await expect(dialog.getByTestId('grant-result')).toContainText('Granted starter_pack')
  // Before and after, both as the server reported them, in one table.
  await expect(dialog.getByTestId('grant-balances')).toContainText('4,200')
  await expect(dialog.getByTestId('grant-balances')).toContainText('7,200')
  // The audit record: the reason, and the account the server took from the token.
  await expect(dialog.getByTestId('grant-audit-reason')).toContainText(
    'Compensation for the 28 October outage',
  )
  await expect(dialog.getByTestId('grant-audit-ref')).toContainText('staff:')
  await dialog.getByTestId('grant-done').click()
  await expect(dialog).toBeHidden()

  // The wallet behind it has been refreshed, and the ledger explains why.
  await expect(page.getByTestId('wallet')).toContainText('7,200')
  await page.getByTestId('player-tab-ledger').click()
  await expect(page.getByTestId('panel-ledger')).toContainText(
    'Compensation for the 28 October outage',
  )
})

test("a player's entitlements: open first, a price where offered, claimed on request", async ({
  page,
}) => {
  await signIn(page, 'viewer@example.com')
  await gotoApp(page, '/admin/players/0a7e0000-0000-4000-8000-000000000001?tab=entitlements')
  const panel = page.getByTestId('panel-entitlements')
  const rows = panel.getByTestId('entitlement-row')
  await expect(rows).toHaveCount(3)
  await expect(rows.first().getByTestId('entitlement-status')).toHaveText('Open')
  await expect(rows.first().getByTestId('entitlement-price')).toContainText('coins')
  await expect(rows.nth(2).getByTestId('entitlement-status')).toHaveText('Available now')
  await expect(panel).not.toContainText('season_chest')

  await panel.getByTestId('entitlements-toggle').click()
  await expect(rows).toHaveCount(4)
  await expect(rows.last().getByTestId('entitlement-status')).toHaveText('Claimed')
})

test('a viewer sees the player but cannot grant, and the reason is on the page', async ({
  page,
}) => {
  await signIn(page, 'viewer@example.com')
  await gotoApp(page, '/admin/players/0a7e0000-0000-4000-8000-000000000001')
  await expect(page.getByTestId('grant-open')).toHaveAttribute('aria-disabled', 'true')
  await expect(page.getByTestId('grant-role-note')).toContainText('live_ops')
})

test('reconciliation lists the accounts that disagree', async ({ page }) => {
  await signIn(page, 'viewer@example.com')
  await gotoApp(page, '/admin/economy/reconciliation')
  await expect(page.getByTestId('reconciliation-count')).toContainText('2 accounts disagree')
  await expect(page.getByTestId('reconciliation-player-link').first()).toHaveAttribute(
    'href',
    '/admin/players/0a7e0000-0000-4000-8000-000000000001',
  )
})
