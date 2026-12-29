import { expect, gotoApp, test, type Page } from './fixtures'

/**
 * Concurrent editing in a browser (design/18, UI-38 and UI-39): a save sends what
 * changed, a colleague's unrelated save merges on its own, and only a real collision
 * opens the merge editor.
 *
 * The colleague is the fixture's `__test__` set hook, which writes one element, bumps
 * the revision and records the save — everything a second editor would do, without a
 * second page (each page has its own copy of the fixture's state).
 */

async function signIn(page: Page, email: string): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').fill(email)
  await page.getByLabel('Password').fill('x')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

function cell(page: Page, position: number, column: string) {
  return page.locator(`[data-cell="${position}:${column}"]`)
}

/** A colleague's save: one element, one revision, recorded in the draft's log. */
async function colleagueSaves(
  page: Page,
  path: (string | number)[],
  value: unknown,
  actor = 'Ana Ruiz',
): Promise<void> {
  const saved = await page.evaluate(
    async ({ path, value, actor }) => {
      const response = await fetch(
        '/api/admin/config/__test__/namespaces/balance.units/draft/set',
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ path, value, actor }),
        },
      )
      return response.ok
    },
    { path, value, actor },
  )
  expect(saved).toBe(true)
}

test('a colleague changing a different cell merges on its own, and the editor says so', async ({
  page,
}) => {
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/config/namespaces/balance.units')

  const hp = cell(page, 2, 'hp')
  await hp.fill('720')

  // Someone else saves a different cell while this editor holds its changes.
  await colleagueSaves(page, ['rows', 0, 'name'], 'Warden II', 'Ana Ruiz')

  await page.getByTestId('save-draft').click()

  // No dialog: the two edits name different elements, so both hold.
  await expect(page.getByTestId('merge-conflicts')).toBeHidden()
  // The chip names the saver (the fixture session's own display name), never the id.
  await expect(page.getByTestId('status-saved-by')).toContainText('saved by Liveops')
  await expect(page.getByTestId('status-saved-by')).not.toContainText('usr_')
  await expect(page.getByTestId('editor-merged')).toContainText('Merged with 1 save by Ana Ruiz')

  // The editor adopted the merged draft: our cell and the colleague's are both on
  // screen, which is the whole promise of merging instead of reloading.
  await expect(hp).toHaveValue('720')
  await expect(cell(page, 0, 'name')).toHaveValue('Warden II')
})

test('the same cell changed by two people opens the merge editor, and a typed result is what saves', async ({
  page,
}) => {
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/config/namespaces/balance.units')

  const hp = cell(page, 2, 'hp')
  await hp.fill('720')

  // The colleague changes the same cell after this editor loaded it.
  await colleagueSaves(page, ['rows', 2, 'hp'], 999, 'Ana Ruiz')

  await page.getByTestId('save-draft').click()

  const dialog = page.getByTestId('merge-conflicts')
  await expect(dialog).toBeVisible()
  // Was / theirs / mine, and who: the three values a person needs to decide.
  await expect(dialog.getByTestId('merge-saves')).toContainText('Ana Ruiz')
  await expect(dialog.getByTestId('merge-theirs')).toContainText('999')

  // A typed result wins over both sides.
  const result = dialog.getByTestId('merge-result').first()
  await result.fill('750')
  await dialog.getByTestId('merge-save').click()

  await expect(dialog).toBeHidden()
  await expect(hp).toHaveValue('750')
})

test('a save during resolution reopens the dialog with only the new conflicts', async ({
  page,
}) => {
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/config/namespaces/balance.units')

  // Two cells of ours, so the save carries two changes.
  await cell(page, 2, 'hp').fill('720')
  await cell(page, 2, 'speed').fill('7.5')

  // One of them collides, which opens the dialog.
  await colleagueSaves(page, ['rows', 2, 'hp'], 999)
  await page.getByTestId('save-draft').click()
  const dialog = page.getByTestId('merge-conflicts')
  await expect(dialog).toBeVisible()
  await expect(dialog.getByTestId('merge-path')).toHaveCount(1)

  // While the person is deciding, the colleague moves the OTHER cell too.
  await colleagueSaves(page, ['rows', 2, 'speed'], 9.5, 'Ben Okafor')

  // Resolving the first one and saving lands the second refusal: the dialog comes back
  // with only the new conflict, not the one just settled.
  await dialog.getByTestId('merge-save').click()
  await expect(dialog).toBeVisible()
  await expect(dialog.getByTestId('merge-path')).toHaveCount(1)
  await expect(dialog.getByTestId('merge-path')).toContainText('speed')
})
