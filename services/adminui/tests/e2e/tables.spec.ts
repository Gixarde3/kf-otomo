import { expect, gotoApp, test, type Page } from './fixtures'

/**
 * The table control in a browser (design/17, UI-21 to UI-23): editing, adding
 * and deleting rows against the fixture API, where problems show, and whether a
 * 5,000 × 60 table stays interactive. The unit specs cover what each cell emits;
 * these cover layout, focus and the virtualiser, which happy-dom cannot.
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

test('an edited cell is marked until the draft is saved', async ({ page }) => {
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/config/namespaces/balance.units')

  const hp = cell(page, 2, 'hp')
  await hp.fill('720')
  await expect(hp.locator('..')).toHaveClass(/table-control__cell--dirty/)

  await page.getByTestId('save-draft').click()
  await expect(hp.locator('..')).not.toHaveClass(/table-control__cell--dirty/)
  await expect(hp).toHaveValue('720')
})

test('a new row lists what it is missing, and the problem goes once it is filled in', async ({
  page,
}) => {
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/config/namespaces/balance.units')

  await page.getByTestId('table-add-row').click()
  const strip = page.locator('.table-control__issues')
  await expect(strip).toContainText('13')
  await expect(strip).toContainText('name')

  await strip.getByRole('button').filter({ hasText: 'name' }).first().click()
  await expect(cell(page, 12, 'name')).toBeFocused()
  await cell(page, 12, 'name').fill('Ranger')
  await cell(page, 12, 'hp').fill('880')
  await expect(strip).toHaveCount(0)
})

test('deleting a row asks first', async ({ page }) => {
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/config/namespaces/balance.units')

  const rows = page.locator('[data-row]')
  await expect(cell(page, 0, 'name')).toBeVisible()
  const before = await rows.count()
  await page.getByRole('button', { name: 'Delete 4 · Scout' }).click()
  await expect(rows).toHaveCount(before)
  await page.getByTestId('table-confirm-delete').click()
  await expect(page.getByText('11 rows')).toBeVisible()
})

test('the down arrow moves to the same column in the next row', async ({ page }) => {
  await signIn(page, 'liveops@example.com')
  await gotoApp(page, '/admin/config/namespaces/balance.units')

  await cell(page, 0, 'name').click()
  await page.keyboard.press('ArrowDown')
  await expect(cell(page, 1, 'name')).toBeFocused()
  await page.keyboard.press('Enter')
  await expect(cell(page, 2, 'name')).toBeFocused()
})

test('a 5,000 × 60 table scrolls and edits without stalling', async ({ page }) => {
  await signIn(page, 'admin@example.com')
  await gotoApp(page, '/admin/config')
  // Wait for the page to settle before touching the fixture: a fetch fired
  // while Vite is still reloading its optimized deps never resolves.
  await expect(page.getByTestId('create-namespace')).toBeVisible()

  const created = await page.evaluate(async () => {
    const response = await fetch(
      '/api/admin/config/__test__/namespaces/test.large/table?rows=5000&columns=60',
      { method: 'POST' },
    )
    return response.ok
  })
  expect(created).toBe(true)

  // In-app navigation: a reload would reset the fixture world.
  await page.evaluate(() => {
    window.history.pushState({}, '', '/admin/config/namespaces/test.large')
    window.dispatchEvent(new PopStateEvent('popstate'))
  })
  await expect(cell(page, 0, 'c1')).toBeVisible({ timeout: 15000 })

  // Sweep the whole table and record the longest gap between frames.
  const longestFrameMs = await page.evaluate(async () => {
    const scroller = document.querySelector<HTMLElement>('.table-control__scroll')
    if (scroller === null) return Number.POSITIVE_INFINITY
    let longest = 0
    let last = performance.now()
    const steps = 40
    for (let step = 1; step <= steps; step += 1) {
      scroller.scrollTop = (scroller.scrollHeight * step) / steps
      await new Promise((resolve) => requestAnimationFrame(() => resolve(undefined)))
      const now = performance.now()
      longest = Math.max(longest, now - last)
      last = now
    }
    return longest
  })
  // About 20 ms per jump here; 100 leaves room for a slower CI host.
  expect(longestFrameMs).toBeLessThan(100)
  await expect(page.locator('[data-row="4999"]')).toBeVisible()

  // Typing into a cell at the end of the table updates it promptly.
  const target = page.locator('[data-row="4999"] [data-cell$=":c1"]')
  const started = Date.now()
  await target.fill('42')
  await expect(target).toHaveValue('42')
  expect(Date.now() - started).toBeLessThan(750)
})
