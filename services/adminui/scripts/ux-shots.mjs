// Repeatable visual audit: screenshots of the SPA in mock mode, driven by the browser
// that is already on the machine (Microsoft Edge on Windows). No browser is downloaded.
//
//   npm run ux:shots -- --out ../../docs/ux/screens/after
//   npm run ux:shots -- --all --out ../../.ux-shots     # every route, four widths
//
// It starts `vite --mode mock` on 127.0.0.1 only, signs in as the admin fixture user,
// captures, and stops the server. It is deliberately not part of `npm test` or CI: it needs
// a real browser binary. Override the browser with UX_BROWSER=<path to msedge/chrome>.

import { spawn } from 'node:child_process'
import { existsSync, mkdirSync } from 'node:fs'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

import { chromium } from 'playwright-core'

const here = dirname(fileURLToPath(import.meta.url))
const root = resolve(here, '..')
const args = process.argv.slice(2)
const flag = (name) => args.includes(`--${name}`)
const value = (name, fallback) => {
  const at = args.indexOf(`--${name}`)
  return at >= 0 && args[at + 1] ? args[at + 1] : fallback
}

const out = resolve(root, value('out', '../../docs/ux/screens/current'))
const port = Number(value('port', '5198'))
const base = `http://127.0.0.1:${port}/admin`
const all = flag('all')
const maxHeight = Number(value('max-height', '1800'))
const only = value('only', '')?.split(',').filter(Boolean)
const onlyList = only.length > 0 ? only : null
/** Pages whose full height makes an oversized PNG are cropped to fewer pixels. */
const heightCap = { maintenance: 1000 }
const widths = all ? [360, 768, 1280, 1920] : [360, 1280]

/** [slug, path, curated]: the curated pages are the ones committed under docs/ux/screens. */
/** Interactive states: drive the release form to its review and success steps. */
const compose = async (page, upTo) => {
  await page.getByTestId('compose-version-balance.weapons').selectOption('10')
  await page.waitForTimeout(700)
  await page.getByTestId('compose-review-open').click()
  if (upTo === 'published') await page.getByTestId('compose-publish').click()
  await page.waitForTimeout(300)
}

const pages = [
  ['release-compose-dev', '/config/releases/dev/compose', true],
  [
    'release-compose-review',
    '/config/releases/dev/compose',
    true,
    { act: (page) => compose(page, 'review'), target: 'compose-review' },
  ],
  [
    'release-compose-published',
    '/config/releases/dev/compose',
    true,
    { act: (page) => compose(page, 'published'), target: 'compose-success' },
  ],
  ['release-compose-live', '/config/releases/live/compose', false],
  ['release-history', '/config/releases', true],
  ['release-detail', '/config/releases/dev/3', false],
  ['proposals', '/config/proposals', true],
  ['maintenance', '/maintenance', true],
  ['update-gate', '/liveops/update', true],
  ['client-update', '/liveops/client-update', false],
  ['announcements', '/content/announcements', true],
  ['players', '/players', true],
  ['player-detail', '/players/0a7e0000-0000-4000-8000-000000000008', false],
  ['game-servers', '/dashboard/gameservers', true],
  ['namespaces', '/config', true],
  ['packs', '/config/packs', false],
  ['overview', '/dashboard', false],
  ['logs', '/dashboard/logs', false],
  ['audit', '/dashboard/audit', false],
  ['service-detail', '/dashboard/services/config', false],
  ['recordings', '/content/recordings', false],
  ['reconciliation', '/economy/reconciliation', false],
  ['users', '/users', false],
  ['account', '/account', false],
].filter(([slug, , curated]) => (onlyList ? onlyList.includes(slug) : all || curated))

const browserPath =
  process.env.UX_BROWSER ??
  [
    'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe',
    'C:\\Program Files\\Microsoft\\Edge\\Application\\msedge.exe',
    '/usr/bin/microsoft-edge',
    '/usr/bin/google-chrome',
  ].find((candidate) => existsSync(candidate))

if (!browserPath) {
  console.error('No Edge/Chrome found. Set UX_BROWSER to a browser executable.')
  process.exit(1)
}

mkdirSync(out, { recursive: true })

const viteBin = join(root, 'node_modules', 'vite', 'bin', 'vite.js')
const server = spawn(
  process.execPath,
  [viteBin, '--mode', 'mock', '--host', '127.0.0.1', '--port', String(port), '--strictPort'],
  { cwd: root, stdio: 'ignore' },
)
const stop = () => {
  if (!server.killed) server.kill()
}
process.on('exit', stop)
process.on('SIGINT', () => process.exit(130))

async function waitForServer() {
  for (let attempt = 0; attempt < 120; attempt++) {
    try {
      const res = await fetch(`${base}/`)
      if (res.ok) return
    } catch {
      /* not up yet */
    }
    await new Promise((done) => setTimeout(done, 500))
  }
  throw new Error('vite did not start')
}

let browser
try {
  await waitForServer()
  browser = await chromium.launch({ executablePath: browserPath, headless: true })
  let count = 0
  for (const width of widths) {
    const context = await browser.newContext({ viewport: { width, height: 900 } })
    const page = await context.newPage()
    await page.goto(`${base}/login`)
    await page.getByLabel('Email').fill('admin@example.com')
    await page.getByLabel('Password').fill('x')
    await page.getByRole('button', { name: 'Sign in' }).click()
    await page.waitForURL(/\/admin\/dashboard$/)
    for (const [slug, path, , state] of pages) {
      await page.goto(`${base}${path}`)
      await page.waitForLoadState('networkidle')
      await page.waitForTimeout(600)
      const file = join(out, `${slug}-${width}.png`)
      if (state) {
        // Just that section: the page around it is already in the other shots.
        await state.act(page)
        await page.getByTestId(state.target).screenshot({ path: file })
        count++
        continue
      }
      // Ionic scrolls inside ion-content, so a plain fullPage capture is only the viewport.
      // Grow the viewport to the content's height (capped) and capture that.
      const height = await page.evaluate(() => {
        const inner = document
          .querySelector('ion-content')
          ?.shadowRoot?.querySelector('.inner-scroll')
        return Math.max(inner?.scrollHeight ?? 0, document.documentElement.scrollHeight)
      })
      await page.setViewportSize({
        width,
        height: Math.min(Math.max(height, 700), heightCap[slug] ?? maxHeight),
      })
      await page.waitForTimeout(150)
      await page.screenshot({ path: file })
      await page.setViewportSize({ width, height: 900 })
      count++
    }
    await context.close()
  }
  console.log(`wrote ${count} screenshots to ${out}`)
} finally {
  await browser?.close()
  stop()
}
