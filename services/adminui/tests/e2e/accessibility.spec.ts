import { auditPage, type A11yReport } from './a11y'
import { expect, gotoApp, serveAsLive, test, type Page } from './fixtures'

/**
 * Labels and contrast on the M2 screens, in light and dark, on each page and with each
 * of its dialogs open. The checks are in ./a11y.ts and run in the page: every visible control has
 * an accessible name, and visible text meets WCAG 2.2 AA contrast against what is behind it
 * (gradients judged at their worst stop).
 *
 * The first test proves the checker catches what it should, by planting one failure of each kind,
 * so the clean result of the others is evidence and not an empty pass.
 *
 * The pages are served as LIVE, where the type-to-confirm boxes and the production banner add the
 * most text and controls.
 */

const MIKA = '0a7e0000-0000-4000-8000-000000000001'

async function signIn(page: Page): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').fill('admin@example.com')
  await page.getByLabel('Password').fill('x')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

/** A readable failure message: every problem found, one per line. */
function problems(report: A11yReport): string {
  return [
    ...report.unnamed.map((u) => `no accessible name: ${u.control}`),
    ...report.lowContrast.map(
      (l) =>
        `contrast ${l.ratio}:1 (needs ${l.required}:1) ${l.element} "${l.text}" ${l.colour} on ${l.background}`,
    ),
  ].join('\n')
}

async function expectClean(page: Page, where: string): Promise<void> {
  const report = await auditPage(page)
  expect(report.checked, `${where}: no text was measured`).toBeGreaterThan(0)
  expect(report.skipped, `${where}: text whose backdrop could not be read`).toBe(0)
  expect(problems(report), where).toBe('')
}

test('the checker catches an unnamed control, pale text and text on a bad gradient stop', async ({
  page,
}) => {
  await signIn(page)
  await page.evaluate(() => {
    const host =
      document.querySelector('.ion-page:not(.ion-page-hidden) ion-content') ?? document.body
    const box = document.createElement('div')
    box.style.cssText = 'background:#ffffff;padding:8px'
    box.innerHTML = `
      <input data-testid="planted-unnamed" type="text">
      <p data-testid="planted-pale" style="color:#bbbbbb;font-size:14px">Pale grey on white</p>
      <p data-testid="planted-gradient"
         style="color:#ffffff;font-size:14px;background:linear-gradient(90deg,#1e3a8a,#c7d2fe)">
        White on a gradient that turns pale
      </p>`
    host.prepend(box)
  })
  const report = await auditPage(page)
  expect(report.unnamed.map((u) => u.control).join(' ')).toContain('planted-unnamed')
  const low = report.lowContrast.map((l) => l.element).join(' ')
  expect(low).toContain('planted-pale')
  expect(low).toContain('planted-gradient')
})

for (const scheme of ['light', 'dark'] as const) {
  test.describe(`M2 screens in ${scheme} mode`, () => {
    test.beforeEach(async ({ page }) => {
      await serveAsLive(page)
      await page.emulateMedia({ colorScheme: scheme })
      await signIn(page)
    })

    test('update gate: client update and the operators gate, with the publish confirmation', async ({
      page,
    }) => {
      await gotoApp(page, '/admin/liveops/client-update?channel=live')
      await expect(page.getByTestId('blocked-card')).toBeVisible()
      await expectClean(page, 'client update')

      await page.getByTestId('cu-default-min').fill('1.2.0')
      await expect(page.getByTestId('cu-publish')).not.toHaveAttribute('aria-disabled', 'true')
      await page.getByTestId('cu-publish').click()
      await expect(page.getByTestId('cu-confirm-publish')).toBeVisible()
      await expectClean(page, 'client update: publish confirmation')
      await page.keyboard.press('Escape')

      await gotoApp(page, '/admin/liveops/update')
      await expect(page.getByTestId('gate-add')).toBeVisible()
      await expectClean(page, 'update gate')
    })

    test('maintenance: the form, the preview and the close-the-game confirmation', async ({
      page,
    }) => {
      await gotoApp(page, '/admin/maintenance')
      await page.getByTestId('maintenance-mode').selectOption('hard')
      await expect(page.getByTestId('maintenance-preview-mode')).toContainText('blocked')
      await expectClean(page, 'maintenance')

      await expect(page.getByTestId('maintenance-save')).not.toHaveAttribute(
        'aria-disabled',
        'true',
      )
      await page.getByTestId('maintenance-save').click()
      await expect(page.getByTestId('maintenance-confirm')).toBeVisible()
      await expectClean(page, 'maintenance: confirmation')
    })

    test('announcements: the list, the preview and the editor', async ({ page }) => {
      await gotoApp(page, '/admin/content/announcements')
      await expect(page.getByTestId('preview-feed')).toBeVisible()
      await expectClean(page, 'announcements')

      await page.getByTestId('add-announcement').click()
      await expect(page.getByTestId('announcement-editor')).toBeVisible()
      await expectClean(page, 'announcements: editor')
    })

    test('players: the list, a player, the grant review and the disband dialog', async ({
      page,
    }) => {
      await gotoApp(page, '/admin/players')
      await expect(page.getByTestId('players-page')).toBeVisible()
      await expectClean(page, 'players')

      await gotoApp(page, `/admin/players/${MIKA}?tab=economy`)
      await expect(page.getByTestId('wallet')).toBeVisible()
      await expectClean(page, 'player: economy')

      await page.getByTestId('grant-open').click()
      await page.getByTestId('grant-class').fill('starter_pack')
      await page.getByTestId('grant-reason').fill('Accessibility check')
      await page.getByTestId('grant-review-open').click()
      await expect(page.getByTestId('grant-live-gate')).toBeVisible()
      await expectClean(page, 'player: grant review')
      await page.keyboard.press('Escape')

      await gotoApp(page, `/admin/players/${MIKA}`)
      await page.getByTestId('disband-open').click()
      await expect(page.getByTestId('disband-members')).toBeVisible()
      await expectClean(page, 'player: disband dialog')
    })
  })
}
