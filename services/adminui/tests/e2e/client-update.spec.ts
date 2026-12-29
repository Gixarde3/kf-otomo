import { expect, gotoApp, test, type Page } from './fixtures'

/**
 * The update gate flow (the Client update screen), end to end against the fixture API:
 * the preview of what a blocked player sees, the confirmation a raised minimum asks for, and the
 * audit entry the publish writes.
 *
 * Everything after sign-in moves inside the app: a full page load restarts the fixture API, so
 * a release published in one load is gone in the next.
 */

async function signIn(page: Page, email: string): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').fill(email)
  await page.getByLabel('Password').fill('x')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

async function openClientUpdate(page: Page): Promise<void> {
  await page.getByRole('link', { name: 'Client update', exact: true }).first().click()
  await expect(page).toHaveURL(/\/admin\/liveops\/client-update/)
  await page.getByTestId('cu-channel').selectOption('live')
  await expect(page.getByTestId('blocked-card')).toBeVisible()
}

test('the preview is the card a blocked player sees, and says when the button has nowhere to go', async ({
  page,
}) => {
  await signIn(page, 'admin@example.com')
  await openClientUpdate(page)

  await expect(page.getByTestId('blocked-card-message')).toContainText('A new version is required')
  await expect(page.getByTestId('blocked-card-facts')).toContainText('below the minimum')

  // A store button on a platform with no store link: no button, and the operator is told why.
  await page.getByTestId('cu-action-type').selectOption('store')
  await expect(page.getByTestId('blocked-card-missing')).toContainText('no store link for windows')
  await expect(page.getByTestId('blocked-card-nobutton')).toBeVisible()

  // The same block for an iOS client has a link, so the button is back with its target printed.
  await page.getByTestId('cu-sample-platform').selectOption('ios')
  await expect(page.getByTestId('blocked-card-target')).toContainText('apps.example.com/ios')
  await expect(page.getByTestId('blocked-card-missing')).toHaveCount(0)
})

test('raising a minimum asks for the word, publishes, and writes an audit entry', async ({
  page,
}) => {
  await signIn(page, 'admin@example.com')
  await openClientUpdate(page)

  await page.getByTestId('cu-default-min').fill('1.2.0')
  await page.getByTestId('cu-note').fill('Raise for the security fix')
  // A raise needs a preview of exactly this block before it can be published.
  const publish = page.getByTestId('cu-publish')
  await expect(publish).not.toHaveAttribute('aria-disabled', 'true')
  await publish.click()

  // The confirmation: nothing goes out until "raise" is typed.
  const confirm = page.getByTestId('cu-confirm-publish')
  await expect(confirm).toHaveAttribute('aria-disabled', 'true')
  await page.getByTestId('confirm-dialog-typed').fill('rais')
  await expect(confirm).toHaveAttribute('aria-disabled', 'true')
  await page.getByTestId('confirm-dialog-typed').fill('raise')
  await expect(confirm).not.toHaveAttribute('aria-disabled', 'true')
  await confirm.click()

  await expect(page.getByTestId('cu-published')).toContainText('Published as release')

  // The audit entry, reached from the link the page offers after a publish.
  await page.getByTestId('cu-audit-link').click()
  await expect(page).toHaveURL(/\/admin\/dashboard\/audit\?source=config/)
  const row = page.locator('tr', { hasText: 'release.client_update' }).first()
  await expect(row).toBeVisible()
  await expect(row).toContainText('live')
})

test('rolling back is confirmed on LIVE and audited as a rollback', async ({ page }) => {
  await signIn(page, 'admin@example.com')
  await openClientUpdate(page)

  await page.getByTestId('cu-rollback').click()
  const confirm = page.getByTestId('cu-confirm-rollback')
  await expect(confirm).toHaveAttribute('aria-disabled', 'true')
  await page.getByTestId('confirm-dialog-typed').fill('live')
  await confirm.click()
  await expect(page.getByTestId('blocked-card')).toHaveCount(0)

  await page.getByRole('link', { name: 'Audit', exact: true }).first().click()
  await expect(page).toHaveURL(/\/admin\/dashboard\/audit/)
  await expect(page.locator('tr', { hasText: 'release.rollback' }).first()).toBeVisible()
})

test('a viewer reads the gate but has nothing to publish or roll back', async ({ page }) => {
  await signIn(page, 'viewer@example.com')
  await openClientUpdate(page)

  await expect(page.getByTestId('cu-readonly')).toBeVisible()
  await expect(page.getByTestId('cu-publish')).toHaveCount(0)
  await expect(page.getByTestId('cu-rollback')).toHaveAttribute('aria-disabled', 'true')
})
