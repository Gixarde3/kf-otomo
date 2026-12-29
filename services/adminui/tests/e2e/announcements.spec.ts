import { expect, gotoApp, test, type Page } from './fixtures'

/**
 * The announcements page in a real browser: the states it draws, the player-like preview, a
 * refused body, and the save-to-release steps.
 *
 * What a unit test cannot show: that the draft round-trips through the service worker, that
 * `datetime-local` takes what the editor types into it, and that the page holds at a phone's
 * width.
 */

async function signIn(page: Page, email: string): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').fill(email)
  await page.getByLabel('Password').fill('x')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

test('the table shows each state and the preview shows only what a player would see', async ({
  page,
}) => {
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/content/announcements')

  const row = (title: string) => page.locator('tbody tr', { hasText: title })
  await expect(row('Welcome back').first()).toContainText('Live')
  await expect(row('A new season starts soon')).toContainText('Scheduled')
  await expect(row('Weekend event is over')).toContainText('Expired')
  await expect(row('Our store page looks different')).toContainText('Draft')

  const feed = page.getByTestId('preview-feed')
  await expect(feed).toContainText('Welcome back')
  await expect(feed).not.toContainText('A new season starts soon')
})

test('a body in the HTML subset previews as formatting, script never runs, and a tagged title is refused', async ({
  page,
}) => {
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/content/announcements')

  await page.getByTestId('add-announcement').click()
  const editor = page.getByTestId('announcement-editor')
  await page.getByTestId('ann-id').fill('patch-notes')

  // A tag in the title is refused: the title is shown as plain text.
  await page.getByTestId('ann-title').fill('<b>Patch</b> 1.5')
  await page.getByTestId('ann-body').fill('Fixes.')
  await page.getByTestId('ann-done').click()
  await expect(editor).toContainText('The title is plain text: remove the tags.')
  await expect(page.getByTestId('staged-bar')).toHaveCount(0)

  // The body takes the game's HTML subset: <b> previews as bold text, and the content of a
  // <script> is dropped with a note saying so, and is never run.
  let alerted = false
  page.once('dialog', async (dialog) => {
    alerted = true
    await dialog.dismiss()
  })
  await page.getByTestId('ann-title').fill('Patch 1.5')
  await page
    .getByTestId('ann-body')
    .fill('<b>Fixes</b> and balance changes.<script>alert(1)</script>')
  const preview = editor.getByTestId('announcement-card')
  await expect(preview.locator('strong')).toHaveText('Fixes')
  await expect(preview).not.toContainText('alert(1)')
  await expect(page.getByTestId('ann-body-notes')).toContainText('<script>')
  expect(alerted).toBe(false)

  await page.getByTestId('ann-body').fill('<b>Fixes</b> and balance changes.')
  await page.getByTestId('ann-state').selectOption('published')
  await page.getByTestId('ann-done').click()
  await expect(page.getByTestId('staged-bar')).toContainText('1 unsaved change')

  await page.getByTestId('save-draft').click()
  await expect(page.getByTestId('publish-steps')).toContainText('Draft saved')
  await expect(page.getByTestId('audit-link')).toBeVisible()
})

test('the editor previews an expired window as not shown, and shown at its start', async ({
  page,
}) => {
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/content/announcements')

  await page.getByTestId('add-announcement').click()
  await page.getByTestId('ann-state').selectOption('published')
  await page.getByTestId('ann-zone').selectOption('UTC')
  await page.getByTestId('ann-starts').fill('2020-01-01T10:00')
  await page.getByTestId('ann-ends').fill('2020-01-02T10:00')
  await expect(page.getByTestId('ann-outcome')).toContainText('Not shown')
  await page.getByTestId('ann-moment').selectOption('start')
  await expect(page.getByTestId('ann-outcome')).toContainText('Players see this.')
})

test('a viewer can read it but has nothing to change', async ({ page }) => {
  await signIn(page, 'viewer@example.com')
  await gotoApp(page, '/admin/content/announcements')

  await expect(page.getByTestId('preview-feed')).toBeVisible()
  await expect(page.getByTestId('add-announcement')).toHaveCount(0)
  await expect(page.getByTestId('announcement-remove')).toHaveCount(0)
})

test('the page is usable at a phone width, with nothing scrolling sideways', async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 })
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/content/announcements')

  await expect(page.getByTestId('preview-feed')).toBeVisible()
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
  )
  expect(overflow).toBeLessThanOrEqual(0)
})
