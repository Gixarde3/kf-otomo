import type { Locator } from '@playwright/test'
import { expect, gotoApp, serveAsLive, test, type Page } from './fixtures'

/**
 * Every dialog shows its title and keeps its primary action on screen.
 *
 * A dialog whose title collapsed to nothing, or whose buttons fell below the fold
 * (the grant dialog on LIVE, where the type-to-confirm box makes it tall), is a
 * dialog a person cannot use. The check is on boxes, not on text being in the DOM:
 * the title must have a size and sit inside the viewport, and so must the button
 * that does the thing, at a laptop and at a phone.
 */

const VIEWPORTS = [
  { name: '1440x900', width: 1440, height: 900 },
  { name: '390x844', width: 390, height: 844 },
]

async function signIn(page: Page): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').fill('admin@example.com')
  await page.getByLabel('Password').fill('x')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

interface Case {
  name: string
  open: (page: Page) => Promise<void>
  /** The button that does the thing, inside the open modal. */
  primary: (modal: Locator) => Locator
}

const CASES: Case[] = [
  {
    name: 'create namespace',
    open: async (page) => {
      await gotoApp(page, '/admin/config')
      await page.getByRole('button', { name: 'Create namespace' }).click()
    },
    primary: (modal) => modal.getByRole('button', { name: 'Create', exact: true }),
  },
  {
    name: 'grant reward (LIVE, with the confirm box)',
    open: async (page) => {
      await gotoApp(page, '/admin/players/0a7e0000-0000-4000-8000-000000000001')
      await page.getByTestId('player-tab-economy').click()
      await page.getByTestId('grant-open').click()
      // The confirm box and the button that grants are on the review step, which is the
      // tall one on LIVE, so that is the step worth checking.
      await page.getByTestId('grant-class').fill('starter_pack')
      await page.getByTestId('grant-reason').fill('Compensation for the outage')
      await page.getByTestId('grant-review-open').click()
    },
    primary: (modal) => modal.getByTestId('grant-submit'),
  },
  {
    name: 'close the game (confirm)',
    open: async (page) => {
      await gotoApp(page, '/admin/maintenance')
      await page.getByTestId('maintenance-mode').selectOption('hard')
      await page.getByTestId('maintenance-message').fill('Closed for an upgrade.')
      await page.getByTestId('maintenance-reason').fill('Planned upgrade')
      await page.getByTestId('maintenance-save').click()
    },
    primary: (modal) => modal.getByTestId('maintenance-confirm'),
  },
  {
    name: 'invite user',
    open: async (page) => {
      await gotoApp(page, '/admin/users')
      await page.getByRole('button', { name: 'Invite user' }).click()
    },
    primary: (modal) => modal.getByRole('button', { name: 'Send invite' }),
  },
  {
    name: 'change role',
    open: async (page) => {
      await gotoApp(page, '/admin/users')
      await page.getByRole('button', { name: 'Actions' }).nth(2).click()
      await page
        .getByText(/change role/i)
        .first()
        .click()
    },
    primary: (modal) => modal.getByRole('button', { name: 'Save role' }),
  },
  {
    name: 'create version',
    open: async (page) => {
      await gotoApp(page, '/admin/config/namespaces/balance.weapons')
      await page.getByTestId('create-version').click()
    },
    primary: (modal) => modal.getByRole('button', { name: 'Create version' }),
  },
  {
    name: 'roll back a release',
    open: async (page) => {
      await gotoApp(page, '/admin/config/releases')
      await page.getByTestId('rollback-release').first().click()
    },
    primary: (modal) => modal.getByTestId('rollback-confirm'),
  },
  {
    name: 'promote a release',
    open: async (page) => {
      await gotoApp(page, '/admin/config/releases?channel=staging')
      await page
        .getByRole('button', { name: /promote/i })
        .first()
        .click()
    },
    primary: (modal) => modal.getByTestId('promote-confirm'),
  },
]

async function expectInViewport(page: Page, target: Locator, what: string): Promise<void> {
  const box = await target.boundingBox()
  const viewport = page.viewportSize()
  expect(box, `${what} has a box`).not.toBeNull()
  expect(viewport).not.toBeNull()
  expect(box!.width, `${what} width`).toBeGreaterThan(0)
  expect(box!.height, `${what} height`).toBeGreaterThan(0)
  expect(box!.y, `${what} top`).toBeGreaterThanOrEqual(0)
  expect(box!.y + box!.height, `${what} bottom`).toBeLessThanOrEqual(viewport!.height)
}

for (const viewport of VIEWPORTS) {
  test.describe(`dialogs at ${viewport.name}`, () => {
    test.use({ viewport: { width: viewport.width, height: viewport.height } })

    for (const entry of CASES) {
      test(`${entry.name}: title and primary action are on screen`, async ({ page }) => {
        // As LIVE, where the type-to-confirm boxes make the dialogs their tallest.
        await serveAsLive(page)
        await signIn(page)
        await entry.open(page)

        const modal = page.locator('ion-modal:not(.overlay-hidden)').last()
        await expect(modal).toBeVisible()
        const title = modal
          .locator('[data-testid="dialog-title"], ion-title, [role="dialog"] h2')
          .first()
        await expect(title).toBeVisible()
        await expectInViewport(page, title, 'the title')
        await expectInViewport(page, entry.primary(modal), 'the primary action')
      })
    }
  })
}
