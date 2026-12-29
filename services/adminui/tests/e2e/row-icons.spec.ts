import { expect, gotoApp, test, type Page } from './fixtures'

/**
 * Row icons in a browser (design/17 UI-33), against the fixture API.
 *
 * balance.units has an `x-otomo-image` column, `icon`, whose rows name three
 * 16×16 role portraits the mock serves from GET /images/{sha256}. Row 12
 * (Drifter) names bytes the mock holds that are NOT an image, which Config
 * would refuse to serve, so that row draws the missing-image state.
 *
 * What a unit test cannot see and these check: that the bytes really arrive
 * through the token-carrying fetch and decode as an image behind a `blob:` URL
 * (the CSP's img-src), that the hidden file input uploads through the service
 * worker, and that the thumbnails sit in the virtualised grid.
 */

/** A 16×16 purple PNG that no fixture row uses. */
const UPLOAD_PNG = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAABAAAAAQCAIAAACQkWg2AAAAS0lEQVR4nGP4TyJgIFODt0YKQYRPw7SAE9MCThCrAaIaUw92Dciq0fRg0YCpGlkPugZcquF6KNZAspPI8TQ5wUpOxBGVNEhOfMQDAPKe+hQMAkV5AAAAAElFTkSuQmCC',
  'base64',
)

async function signIn(page: Page, email: string): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').fill(email)
  await page.getByLabel('Password').fill('x')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

/**
 * Opens the units table with its icon column on screen. The presentation entry
 * names the visible columns and `icon` is not one of them, so it is turned on
 * from the Columns menu. It is then the last column, so the grid is scrolled to
 * its right edge, where the horizontal virtualiser draws it.
 */
async function openUnitsWithIcons(page: Page): Promise<void> {
  await gotoApp(page, '/admin/config/namespaces/balance.units')
  const menu = page.locator('.table-control__columns')
  await menu.locator('summary').click()
  await menu.getByLabel('Icon', { exact: true }).check()
  await menu.locator('summary').click()
  await page
    .locator('.table-control__scroll')
    .evaluate((scroller) => (scroller.scrollLeft = scroller.scrollWidth))
}

function iconCell(page: Page, row: number) {
  return page.locator(`[data-row="${row}"] .image-field`)
}

/** The decoded width of a row's thumbnail: 0 until the bytes are a real image. */
function naturalWidth(page: Page, row: number): Promise<number> {
  return iconCell(page, row)
    .locator('img[data-testid="image-thumb"]')
    .evaluate((img: HTMLImageElement) => img.naturalWidth)
}

test('the icon column shows each row its image, and a hash Config will not serve as a gap', async ({
  page,
}) => {
  await signIn(page, 'liveops@example.com')
  await openUnitsWithIcons(page)

  const first = iconCell(page, 0).locator('img[data-testid="image-thumb"]')
  await expect(first).toBeVisible()
  await expect(first).toHaveAttribute('src', /^blob:/)
  await expect.poll(() => naturalWidth(page, 0)).toBe(16)

  // Drifter's hash names bytes that are not a PNG or WebP: no image, an outlined gap.
  await expect(iconCell(page, 11).locator('img')).toHaveCount(0)
  await expect(iconCell(page, 11).locator('.image-thumb--missing')).toBeVisible()
})

test('uploading an icon puts the new image in the cell and marks it unsaved', async ({ page }) => {
  await signIn(page, 'liveops@example.com')
  await openUnitsWithIcons(page)

  const thumb = iconCell(page, 1).locator('img[data-testid="image-thumb"]')
  await expect(thumb).toHaveAttribute('src', /^blob:/)
  const before = await thumb.getAttribute('src')

  const upload = page.waitForRequest(
    (request) =>
      request.method() === 'POST' &&
      request.url().includes('/api/admin/config/assets?') &&
      request.url().includes('mode=image'),
  )
  await iconCell(page, 1)
    .locator('[data-testid="image-file"]')
    .setInputFiles({ name: 'Lancer Portrait.png', mimeType: 'image/png', buffer: UPLOAD_PNG })
  expect((await upload).url()).toContain('name=lancer_portrait')

  await expect(thumb).not.toHaveAttribute('src', before ?? '')
  await expect.poll(() => naturalWidth(page, 1)).toBe(16)
  const cell = iconCell(page, 1).locator('..')
  await expect(cell).toHaveClass(/table-control__cell--dirty/)

  await page.getByTestId('save-draft').click()
  await expect(cell).not.toHaveClass(/table-control__cell--dirty/)
})

test('a file that is not a PNG or WebP is refused before it is sent', async ({ page }) => {
  await signIn(page, 'liveops@example.com')
  await openUnitsWithIcons(page)

  let uploads = 0
  page.on('request', (request) => {
    if (request.method() === 'POST' && request.url().includes('/api/admin/config/assets')) {
      uploads += 1
    }
  })

  await iconCell(page, 2)
    .locator('[data-testid="image-file"]')
    .setInputFiles({
      name: 'icon.svg',
      mimeType: 'image/svg+xml',
      buffer: Buffer.from('<svg xmlns="http://www.w3.org/2000/svg"/>'),
    })

  // Said out loud, not only in a tooltip: a toast naming the cell and the file,
  // and the cell outlined until the next attempt.
  await expect(page.getByTestId('toast').filter({ hasText: 'icon.svg' })).toContainText(
    'An icon must be a PNG or WebP file.',
  )
  await expect(page.getByTestId('toast').filter({ hasText: 'icon.svg' })).toContainText(
    'Icon, 3 · Mender',
  )
  await expect(iconCell(page, 2)).toHaveClass(/image-field--problem/)
  await expect(iconCell(page, 2)).toHaveAttribute('title', /PNG or WebP/)
  await expect(iconCell(page, 2).locator('..')).not.toHaveClass(/table-control__cell--dirty/)
  expect(uploads).toBe(0)

  // A good file afterwards clears the outline.
  await iconCell(page, 2)
    .locator('[data-testid="image-file"]')
    .setInputFiles({ name: 'mender.png', mimeType: 'image/png', buffer: UPLOAD_PNG })
  await expect(iconCell(page, 2)).not.toHaveClass(/image-field--problem/)
  await expect(iconCell(page, 2).locator('..')).toHaveClass(/table-control__cell--dirty/)
})

test('a column turned on stays on after leaving the page, until it is turned off', async ({
  page,
}) => {
  await signIn(page, 'liveops@example.com')
  await openUnitsWithIcons(page)
  const iconChoice = page.locator('.table-control__columns').getByLabel('Icon', { exact: true })
  await expect(iconChoice).toBeChecked()

  // To another page and back: the choice is remembered.
  await gotoApp(page, '/admin/config')
  await expect(page).toHaveURL(/\/admin\/config$/)
  await gotoApp(page, '/admin/config/namespaces/balance.units')
  await expect(page.locator('[data-cell="0:name"]')).toBeVisible()
  await expect(iconChoice).toBeChecked()
  await page
    .locator('.table-control__scroll')
    .evaluate((scroller) => (scroller.scrollLeft = scroller.scrollWidth))
  await expect(iconCell(page, 0).locator('img[data-testid="image-thumb"]')).toBeVisible()

  // Turned off, it stays off.
  const menu = page.locator('.table-control__columns')
  await menu.locator('summary').click()
  await iconChoice.uncheck()
  await menu.locator('summary').click()
  await page.reload()
  await expect(page.locator('[data-cell="0:name"]')).toBeVisible()
  await expect(iconChoice).not.toBeChecked()
  await expect(page.locator('.image-field')).toHaveCount(0)
})

test('clearing an icon removes the value and leaves the empty square', async ({ page }) => {
  await signIn(page, 'liveops@example.com')
  await openUnitsWithIcons(page)

  await iconCell(page, 3).getByTestId('image-clear').click()
  await expect(iconCell(page, 3).locator('img')).toHaveCount(0)
  await expect(iconCell(page, 3).locator('.image-thumb--empty')).toBeVisible()
  await expect(iconCell(page, 3).getByTestId('image-clear')).toHaveCount(0)
  await expect(iconCell(page, 3).locator('..')).toHaveClass(/table-control__cell--dirty/)
})

test('the problem list shows the row icon beside the row it names', async ({ page }) => {
  await signIn(page, 'liveops@example.com')
  // The icon column stays hidden here: the row icon comes from the schema, not from
  // what is on screen.
  await gotoApp(page, '/admin/config/namespaces/balance.units')

  // With its name gone the row is named by its key, 1.
  await page.locator('[data-cell="0:name"]').fill('')
  const problem = page.locator('.table-control__issue').first()
  await expect(problem).toBeVisible()
  const icon = problem.locator('img[data-testid="image-thumb"]')
  await expect(icon).toHaveAttribute('src', /^blob:/)
  await expect.poll(() => icon.evaluate((img: HTMLImageElement) => img.naturalWidth)).toBe(16)
})

test('a viewer sees the icons but no upload or clear controls', async ({ page }) => {
  await signIn(page, 'viewer@example.com')
  await openUnitsWithIcons(page)

  await expect(iconCell(page, 0).locator('img[data-testid="image-thumb"]')).toBeVisible()
  await expect(page.getByTestId('image-upload')).toHaveCount(0)
  await expect(page.getByTestId('image-clear')).toHaveCount(0)
})
