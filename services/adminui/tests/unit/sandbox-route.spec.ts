import type { RouteRecordRaw } from 'vue-router'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { routeAdmits } from '@/auth/roles'
import { navGroups } from '@/router/nav'

/**
 * Who can open the sandbox, and where it shows up.
 *
 * The routes exist only when mock mode is on, and that is decided when the router
 * module is first evaluated, so each case resets the module registry and loads it
 * again with the flag set the way it wants. The expectations are written out, not
 * read from the route table, so changing who may open it fails here.
 *
 * The sandbox is open to every role on purpose: a viewer signs in to see the
 * read-only version of each sample screen as a viewer sees it.
 */

async function loadRoutes(mock: boolean): Promise<RouteRecordRaw[]> {
  vi.resetModules()
  vi.stubEnv('VITE_ENABLE_MOCK', mock ? '1' : '')
  const module = await import('@/router')
  return module.routes
}

afterEach(() => {
  vi.unstubAllEnvs()
  vi.resetModules()
})

const REAL_ROLES = [['viewer'], ['live_ops'], ['admin']]
const NO_USABLE_ROLE = [[], ['auditor']]

describe('without mock mode', () => {
  it('has neither the sandbox nor the style guide, so a real deployment cannot reach them', async () => {
    const routes = await loadRoutes(false)
    const paths = routes.map((route) => route.path)
    expect(paths).not.toContain('/sandbox')
    expect(paths).not.toContain('/styleguide')
  })

  it('shows nobody a Sandbox menu item, and no Developer section', async () => {
    const routes = await loadRoutes(false)
    const sections = navGroups(routes, ['admin'])
    expect(sections.flatMap((section) => section.items.map((item) => item.label))).not.toContain(
      'Sandbox',
    )
    expect(sections.map((section) => section.group)).not.toContain('dev')
  })
})

describe('with mock mode', () => {
  it('registers both before the catch-all, so the 404 does not claim them', async () => {
    const routes = await loadRoutes(true)
    const paths = routes.map((route) => route.path)
    expect(paths).toContain('/sandbox')
    expect(paths).toContain('/styleguide')
    expect(paths.at(-1)).toBe('/:pathMatch(.*)*')
  })

  it('puts the sandbox in its own Developer section, below Admin', async () => {
    const routes = await loadRoutes(true)
    const sections = navGroups(routes, ['admin'])
    expect(sections.map((section) => section.group).slice(-2)).toEqual(['admin', 'dev'])

    const dev = sections.find((section) => section.group === 'dev')
    expect(dev?.label).toBe('Developer')
    expect(dev?.items.map((item) => item.label)).toEqual(['Sandbox'])
    expect(dev?.items[0].path).toBe('/sandbox')
  })

  it('shows the Sandbox item to every role with a usable role, and to no one else', async () => {
    const routes = await loadRoutes(true)
    const listed = (roles: string[]) =>
      navGroups(routes, roles).some((section) =>
        section.items.some((item) => item.label === 'Sandbox'),
      )

    for (const roles of REAL_ROLES) expect(listed(roles), JSON.stringify(roles)).toBe(true)
    for (const roles of NO_USABLE_ROLE) expect(listed(roles), JSON.stringify(roles)).toBe(false)
  })

  it('does not give a viewer an Admin heading just to hold the sandbox', async () => {
    const routes = await loadRoutes(true)
    const groups = navGroups(routes, ['viewer']).map((section) => section.group)
    expect(groups).not.toContain('admin')
    expect(groups).toContain('dev')
  })

  it('opens the sandbox and the style guide for every usable role', async () => {
    const routes = await loadRoutes(true)
    for (const path of ['/sandbox', '/styleguide']) {
      const meta = routes.find((candidate) => candidate.path === path)?.meta
      expect(meta, path).toBeDefined()
      for (const roles of REAL_ROLES) {
        expect(routeAdmits(meta ?? {}, roles), `${path} ${JSON.stringify(roles)}`).toBe(true)
      }
      for (const roles of NO_USABLE_ROLE) {
        expect(routeAdmits(meta ?? {}, roles), `${path} ${JSON.stringify(roles)}`).toBe(false)
      }
    }
  })
})
