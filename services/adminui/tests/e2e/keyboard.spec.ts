import { expect, gotoApp, PRODUCTION_WORD, serveAsLive, test, type Page } from './fixtures'

/**
 * Keyboard only: a maintenance preview and a grant, done without the mouse, and the
 * dialogs on the way checked for a focus trap and Escape.
 *
 * Every control is reached by pressing Tab, never by focusing it from the test, so a control the
 * keyboard cannot reach (or reaches out of order, past a dialog) fails the run. After the sign-in
 * the mouse is not touched. Moving between pages uses the command palette (Ctrl+K), which is how
 * a keyboard user gets around the console. The page is served as LIVE (`serveAsLive`; mock mode is
 * dev) so the run includes the typed confirmation, the hardest part to reach by keyboard.
 */

const MAX_TABS = 150

/** The test id of whatever has focus, or '' when focus is on something without one. */
function focusedId(page: Page): Promise<string> {
  return page.evaluate(() => document.activeElement?.getAttribute('data-testid') ?? '')
}

/** Presses Tab (or Shift+Tab) until the element with `testId` has focus. */
async function tabTo(page: Page, testId: string, backwards = false): Promise<void> {
  for (let presses = 0; presses < MAX_TABS; presses += 1) {
    if ((await focusedId(page)) === testId) return
    await page.keyboard.press(backwards ? 'Shift+Tab' : 'Tab')
  }
  throw new Error(`Tab never reached ${testId} in ${MAX_TABS} presses`)
}

/** Whether focus is inside the open dialog. */
function focusInDialog(page: Page): Promise<boolean> {
  return page.evaluate(() => document.activeElement?.closest('ion-modal') !== null)
}

/**
 * Where focus is while a dialog is open: in the dialog, out of the page altogether (the
 * browser's own toolbar, which every lap of a trap passes through on its way back to the first
 * field), or on page content behind the dialog, which is the one a trap must never allow.
 */
function focusPlace(page: Page): Promise<'dialog' | 'browser' | 'behind'> {
  return page.evaluate(() => {
    if (!document.hasFocus()) return 'browser'
    return document.activeElement?.closest('ion-modal') ? 'dialog' : 'behind'
  })
}

/** Tabs round the open dialog both ways and checks focus never reaches the page behind it. */
async function expectFocusTrapped(page: Page, presses = 25): Promise<void> {
  for (let i = 0; i < presses; i += 1) {
    await page.keyboard.press(i % 3 === 2 ? 'Shift+Tab' : 'Tab')
    expect(
      await focusPlace(page),
      `focus reached the page behind the dialog after ${i + 1} presses`,
    ).not.toBe('behind')
  }
}

async function signInByKeyboard(page: Page, email: string): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').focus()
  await page.keyboard.type(email)
  await page.keyboard.press('Tab')
  await page.keyboard.type('x')
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

/** Goes to a page through the command palette, as a keyboard user would. */
async function goTo(page: Page, name: string, url: RegExp): Promise<void> {
  await page.keyboard.press('Control+k')
  // Typed only once the palette has focus, or the first keys go to the page behind it.
  await expect(page.getByRole('combobox', { name: 'Search pages' })).toBeFocused()
  await page.keyboard.type(name)
  await expect(page.getByRole('option', { name: new RegExp(name, 'i') }).first()).toBeVisible()
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(url)
}

test('a maintenance preview and save, by keyboard alone, with the dialog trapping focus', async ({
  page,
}) => {
  await serveAsLive(page)
  await signInByKeyboard(page, 'admin@example.com')
  await goTo(page, 'Maintenance', /\/admin\/maintenance$/)

  // Close the game: the third option of the Gate select.
  await tabTo(page, 'maintenance-mode')
  await page.keyboard.press('ArrowDown')
  await page.keyboard.press('ArrowDown')
  await expect(page.getByTestId('maintenance-mode')).toHaveValue('hard')

  // Keep one class open, with Space on its checkbox.
  await tabTo(page, 'class-session.read')
  await page.keyboard.press('Space')
  await expect(page.getByTestId('class-session.read')).toBeChecked()

  // The preview answers for what was chosen.
  await expect(page.getByTestId('maintenance-preview-mode')).toContainText('Players are blocked')
  await expect(page.getByTestId('outcome-session.read')).toContainText('Allowed, with a warning')
  await expect(page.getByTestId('outcome-session.boot')).toContainText('Denied')

  // Save opens the confirmation (the button unlocks once the preview has landed).
  await expect(page.getByTestId('maintenance-save')).not.toHaveAttribute('aria-disabled', 'true')
  await tabTo(page, 'maintenance-save')
  await page.keyboard.press('Enter')
  await expect(page.getByTestId('maintenance-confirm')).toBeVisible()
  // Opening the dialog moves focus into it.
  await expect.poll(() => focusInDialog(page)).toBe(true)
  await expectFocusTrapped(page)

  // Escape backs out without saving.
  await page.keyboard.press('Escape')
  await expect(page.getByTestId('maintenance-confirm')).toBeHidden()
  await expect(page.getByText('Maintenance is ON', { exact: true })).toHaveCount(0)

  // And the save goes through from the keyboard, typed word included.
  await tabTo(page, 'maintenance-save', true)
  await page.keyboard.press('Enter')
  await expect(page.getByTestId('maintenance-confirm')).toBeVisible()
  await tabTo(page, 'confirm-dialog-typed')
  await page.keyboard.type(PRODUCTION_WORD)
  await tabTo(page, 'maintenance-confirm')
  await page.keyboard.press('Enter')
  await expect(page.getByText('Maintenance is ON', { exact: true })).toBeVisible()
  await expect(page.getByTestId('maintenance-saved')).toContainText('Players are blocked')
})

test('a grant, by keyboard alone, from search to the audit record', async ({ page }) => {
  await serveAsLive(page)
  await signInByKeyboard(page, 'liveops@example.com')
  await goTo(page, 'Players', /\/admin\/players$/)

  await tabTo(page, 'players-search')
  await page.keyboard.type('Mika#0042')
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(/q=Mika/)
  await tabTo(page, 'player-link')
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(/\/admin\/players\/0a7e/)

  // Open the dialog: focus moves into it and stays there.
  await tabTo(page, 'grant-open')
  await page.keyboard.press('Enter')
  await expect(page.getByTestId('grant-dialog')).toBeVisible()
  await expect.poll(() => focusInDialog(page)).toBe(true)
  await expectFocusTrapped(page)

  // Escape closes it, and nothing was granted.
  await page.keyboard.press('Escape')
  await expect(page.getByTestId('grant-dialog')).toBeHidden()

  // Now the grant itself.
  await tabTo(page, 'grant-open', true)
  await page.keyboard.press('Enter')
  await expect(page.getByTestId('grant-dialog')).toBeVisible()
  await tabTo(page, 'grant-class')
  await page.keyboard.type('starter_pack')
  await tabTo(page, 'grant-reason')
  await page.keyboard.type('Keyboard-only grant check')
  await tabTo(page, 'grant-review-open')
  await page.keyboard.press('Enter')
  await expect(page.getByTestId('grant-review')).toContainText('starter_pack')

  // Served as LIVE, so the word is typed on the review step.
  await tabTo(page, 'grant-live-confirm')
  await page.keyboard.type(PRODUCTION_WORD)
  await tabTo(page, 'grant-submit')
  await page.keyboard.press('Enter')

  await expect(page.getByTestId('grant-result')).toContainText('Granted starter_pack')
  await expect(page.getByTestId('grant-audit-reason')).toContainText('Keyboard-only grant check')
  await expect(page.getByTestId('grant-audit-ref')).toContainText('staff:')
  await tabTo(page, 'grant-done')
  await page.keyboard.press('Enter')
  await expect(page.getByTestId('grant-dialog')).toBeHidden()
})

test('every dialog on the M2 screens closes on Escape when idle', async ({ page }) => {
  await signInByKeyboard(page, 'admin@example.com')

  const dialogs: { name: string; url: RegExp; open: string; probe: string }[] = [
    { name: 'Players', url: /\/admin\/players$/, open: 'player-disband', probe: 'disband-dialog' },
    {
      name: 'Announcements',
      url: /\/admin\/content\/announcements$/,
      open: 'add-announcement',
      probe: 'announcement-editor',
    },
    {
      name: 'Client update',
      url: /\/admin\/liveops\/client-update/,
      open: 'cu-rollback',
      probe: 'cu-confirm-rollback',
    },
  ]
  for (const dialog of dialogs) {
    await goTo(page, dialog.name, dialog.url)
    await tabTo(page, dialog.open)
    await page.keyboard.press('Enter')
    await expect(page.getByTestId(dialog.probe), dialog.name).toBeVisible()
    await expect.poll(() => focusInDialog(page), { message: dialog.name }).toBe(true)
    await expectFocusTrapped(page, 12)
    await page.keyboard.press('Escape')
    await expect(page.getByTestId(dialog.probe), dialog.name).toBeHidden()
  }
})
