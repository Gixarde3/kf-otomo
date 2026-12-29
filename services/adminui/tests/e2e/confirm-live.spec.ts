import { expect, gotoApp, PRODUCTION_WORD, serveAsLive, test, type Page } from './fixtures'

/**
 * (`ion-button` is a custom element, so Playwright's toBeDisabled does not see its
 * `disabled`; the `aria-disabled` Ionic mirrors onto it is what is asserted.)
 *
 * Principle 5, end to end: on LIVE, closing the game asks for the word.
 *
 * Mock mode runs as dev, so the test serves the page as LIVE (`serveAsLive`), where the
 * maintenance confirmation is the type-to-confirm one and the word is "production" (the
 * environment switcher's word). Nothing is saved until it is typed, and the button names
 * the action.
 */

async function signIn(page: Page): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').fill('admin@example.com')
  await page.getByLabel('Password').fill('x')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

test('closing the game on LIVE needs the word typed', async ({ page }) => {
  await serveAsLive(page)
  await signIn(page)
  await page.getByRole('link', { name: 'Maintenance' }).first().click()
  await expect(page).toHaveURL(/\/admin\/maintenance$/)

  await page.getByTestId('maintenance-mode').selectOption('hard')
  await page.getByTestId('maintenance-message').fill('Closed for an upgrade.')
  await page.getByTestId('maintenance-reason').fill('Planned upgrade')
  // Closing the game needs its preview first, so Save unlocks a moment after typing.
  await expect(page.getByTestId('maintenance-save')).not.toHaveAttribute('aria-disabled', 'true')
  await page.getByTestId('maintenance-save').click()

  const confirm = page.getByTestId('maintenance-confirm')
  await expect(confirm).toHaveText('Close the game')
  await expect(confirm).toHaveAttribute('aria-disabled', 'true')
  await expect(page.getByText(`Type ${PRODUCTION_WORD} to confirm`)).toBeVisible()

  await page.getByTestId('confirm-dialog-typed').fill(PRODUCTION_WORD.slice(0, -1))
  await expect(confirm).toHaveAttribute('aria-disabled', 'true')
  await page.getByTestId('confirm-dialog-typed').fill(PRODUCTION_WORD)
  await expect(confirm).not.toHaveAttribute('aria-disabled', 'true')
  await confirm.click()

  await expect(page.getByText('Maintenance is ON', { exact: true })).toBeVisible()
})
