import { expect, gotoApp, test, type Page } from './fixtures'

/**
 * Curated recordings, end to end against the fixture API: open the page, add a rule with a
 * tag filter and a metadata filter, preview it, and save the draft. The mock environment
 * is `live` (public/env.json), which matters only for the publish step this test stops
 * short of: publishing goes through the release composer and its type-to-confirm gate.
 */

async function signIn(page: Page, email: string): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').fill(email)
  await page.getByLabel('Password').fill('x')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

test('add a rule, preview it, and save the draft', async ({ page }) => {
  await signIn(page, 'liveops@example.com')

  // The menu has a Content section, and the page starts out opt-in and empty.
  await gotoApp(page, '/admin/content/recordings')
  await expect(page.getByTestId('curation-page')).toBeVisible()
  await expect(page.getByTestId('curation-empty')).toContainText('Curated recordings are off')

  await page.getByTestId('add-first-rule').click()
  const editor = page.getByTestId('rule-editor')
  await expect(editor).toBeVisible()

  await editor.getByTestId('rule-name').fill('top-featured')
  await editor.getByTestId('rule-enabled').selectOption('on')
  await editor.getByTestId('rule-window-amount').fill('1')
  await editor.getByTestId('rule-window-unit').selectOption('d')
  await editor.getByTestId('rule-limit').fill('5')

  // A tag filter and a metadata filter, with a suggestion offered from the discovered keys.
  await editor.getByTestId('filter-add').click()
  await editor.getByTestId('filter-text').fill('featured')
  await editor.getByTestId('filter-add').click()
  const second = editor.getByTestId('filter-row').nth(1)
  await second.getByTestId('filter-kind').selectOption('meta')
  await second.getByTestId('filter-path').fill('players')
  await second.getByTestId('filter-op').selectOption('gte')
  await second.getByTestId('filter-value').fill('4')
  await expect(editor.locator('datalist option[value="score"]')).toHaveCount(1)

  await editor.getByTestId('order-mode').selectOption('meta')
  await editor.getByTestId('order-path').fill('score')

  // Preview: featured recordings with at least 4 players, highest score first.
  await editor.getByTestId('preview-button').click()
  await expect(editor.getByTestId('preview-count')).toContainText('4 recordings')
  const rows = editor.getByTestId('rule-preview').locator('tbody tr')
  await expect(rows).toHaveCount(4)
  await expect(rows.nth(0)).toContainText('rec-0001')
  await expect(rows.nth(0)).toContainText('score: 930')
  await expect(rows.nth(0)).toContainText('featured')
  await expect(rows.nth(1)).toContainText('rec-0004')
  await expect(rows.nth(2)).toContainText('rec-0002')
  // A text score is not a number, so that recording ranks last.
  await expect(rows.nth(3)).toContainText('rec-0007')

  // Stage it, review it, and save the draft.
  await page.getByTestId('rule-done').click()
  await expect(page.getByTestId('staged-bar')).toContainText('1 unsaved change')
  await expect(page.locator('tbody tr')).toHaveCount(1)
  await expect(page.locator('tbody tr')).toContainText('top-featured')

  await page.getByTestId('review-changes').click()
  await expect(page.getByTestId('dialog-body').last()).toContainText('top-featured')
  await page.getByTestId('review-close').click()

  await page.getByTestId('save-draft').click()
  await expect(page.getByTestId('publish-steps')).toContainText('Draft saved')
  await expect(page.getByTestId('staged-bar')).toHaveCount(0)
  await expect(page.getByTestId('create-version')).toBeVisible()

  // The saved draft is what the table shows, now with nothing left to save.
  await expect(page.locator('tbody tr')).toContainText('top-featured')
})
