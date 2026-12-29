import { expect, gotoApp, test, type Page } from './fixtures'

/**
 * The shell's two promises about how it looks: the theme follows the OS until a
 * person chooses, and the choice sticks; and nothing scrolls sideways at phone
 * width, where the sidebar is a drawer.
 */

async function signIn(page: Page): Promise<void> {
  await gotoApp(page, '/admin/login')
  await page.getByLabel('Email').fill('admin@example.com')
  await page.getByLabel('Password').fill('x')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL(/\/admin\/dashboard$/)
}

test.describe('theme', () => {
  test.use({ colorScheme: 'dark' })

  test('follows the OS, and a manual choice is stored and survives a reload', async ({ page }) => {
    await signIn(page)
    const root = page.locator('html')
    await expect(root).toHaveAttribute('data-theme', 'dark')

    await page.getByTestId('theme-toggle').click()
    await expect(root).toHaveAttribute('data-theme', 'light')
    expect(await page.evaluate(() => window.localStorage.getItem('otomo.theme'))).toBe('light')

    // The OS still says dark; the stored choice wins.
    await page.reload()
    await expect(root).toHaveAttribute('data-theme', 'light')
    await expect(page.getByTestId('theme-toggle')).toHaveAttribute(
      'aria-label',
      'Switch to dark theme',
    )
  })

  test('shows the dark logo on dark and the light logo on light', async ({ page }) => {
    await signIn(page)
    const light = page.locator('.brand-logo__img--light').first()
    const dark = page.locator('.brand-logo__img--dark').first()
    await expect(dark).toBeVisible()
    await expect(light).toBeHidden()
    await page.getByTestId('theme-toggle').click()
    await expect(light).toBeVisible()
    await expect(dark).toBeHidden()
  })
})

test.describe('phone width', () => {
  test.use({ viewport: { width: 390, height: 844 } })

  for (const path of [
    '/admin/dashboard',
    '/admin/dashboard/services/config',
    '/admin/config',
    '/admin/config/releases',
    '/admin/dashboard/audit',
    '/admin/users',
    '/admin/account',
  ]) {
    test(`${path} has no horizontal scroll at 390px`, async ({ page }) => {
      await signIn(page)
      await gotoApp(page, path)
      // Still the page asked for, not a redirect to sign-in that would pass trivially.
      await expect(page).toHaveURL(new RegExp(`${path}$`))
      await page.waitForTimeout(800)
      const [scroll, inner] = await page.evaluate(() => [
        document.documentElement.scrollWidth,
        window.innerWidth,
      ])
      expect(scroll).toBeLessThanOrEqual(inner)
    })
  }

  test('the sidebar is a drawer that the menu button opens', async ({ page }) => {
    await signIn(page)
    const nav = page.getByRole('navigation', { name: 'Sections' })
    await expect(nav).toBeHidden()
    await page.locator('ion-menu-button').first().click()
    await expect(nav).toBeVisible()
    await expect(nav.getByText('Overview')).toBeVisible()
  })
})
