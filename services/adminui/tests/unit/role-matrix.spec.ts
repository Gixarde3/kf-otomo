import { HttpResponse, http } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter, type RouteRecordRaw, type Router } from 'vue-router'
import { beforeEach, describe, expect, it } from 'vitest'

import { DENIED_PATH, installGuards, LOGIN_PATH } from '@/auth/guard'
import { resetClient } from '@/api/client'
import { routes } from '@/router'
import { navGroups, paletteEntries } from '@/router/nav'
import { server } from '@/mocks/server'
import { useSessionStore } from '@/stores/session'

/**
 * Every role against every guarded page: is it in the menu, and does the direct
 * URL open or hit the 403 page.
 *
 * The expected table below is written out by hand and deliberately NOT derived
 * from `meta.minRole`. A test that read the route table to decide what the table
 * should say would pass whatever anyone changed it to; this one fails the moment a
 * page's bar moves, and the person moving it has to say so here and in
 * ROUTE-MAP.md. `route-map.spec.ts` keeps the document honest against the table;
 * this keeps the table honest against what was intended.
 *
 * Six kinds of visitor, because the interesting failures are at the edges: nobody
 * signed in, a session with no roles at all, and a session whose only role is one
 * this build has never heard of must all be refused anything that names a role.
 */

type Visitor = 'anonymous' | 'no roles' | 'unknown role' | 'viewer' | 'live_ops' | 'admin'

const VISITORS: readonly Visitor[] = [
  'anonymous',
  'no roles',
  'unknown role',
  'viewer',
  'live_ops',
  'admin',
]

interface Page {
  /** The route pattern, as written in the route table. */
  pattern: string
  /** A concrete URL that matches it. */
  url: string
  /** Where the page is listed in the menu, or null when it is not in it. */
  menu: string | null
  /** The lowest of the three real roles that opens it, or 'any' for every session. */
  opensFor: 'viewer' | 'live_ops' | 'admin' | 'any'
}

const PAGES: readonly Page[] = [
  { pattern: '/config', url: '/config', menu: 'Live ops', opensFor: 'viewer' },
  { pattern: '/config/packs', url: '/config/packs', menu: 'Live ops', opensFor: 'viewer' },
  { pattern: '/config/releases', url: '/config/releases', menu: 'Live ops', opensFor: 'viewer' },
  { pattern: '/config/proposals', url: '/config/proposals', menu: 'Live ops', opensFor: 'viewer' },
  {
    pattern: '/config/namespaces/:namespace',
    url: '/config/namespaces/balance.weapons',
    menu: null,
    opensFor: 'viewer',
  },
  {
    pattern: '/config/namespaces/:name/schema',
    url: '/config/namespaces/balance.weapons/schema',
    menu: null,
    opensFor: 'viewer',
  },
  {
    pattern: '/config/releases/:channel/compose',
    url: '/config/releases/dev/compose',
    menu: null,
    opensFor: 'live_ops',
  },
  {
    pattern: '/config/releases/:channel/:releaseId',
    url: '/config/releases/dev/rel_1',
    menu: null,
    opensFor: 'viewer',
  },
  { pattern: '/dashboard', url: '/dashboard', menu: 'Services', opensFor: 'viewer' },
  { pattern: '/dashboard/logs', url: '/dashboard/logs', menu: 'Services', opensFor: 'viewer' },
  {
    pattern: '/dashboard/gameservers',
    url: '/dashboard/gameservers',
    menu: 'Services',
    opensFor: 'viewer',
  },
  { pattern: '/dashboard/fleet', url: '/dashboard/fleet', menu: 'Services', opensFor: 'viewer' },
  {
    pattern: '/dashboard/services/:name',
    url: '/dashboard/services/gateway_dev',
    menu: null,
    opensFor: 'viewer',
  },
  { pattern: '/dashboard/audit', url: '/dashboard/audit', menu: 'Audit', opensFor: 'viewer' },
  { pattern: '/liveops/update', url: '/liveops/update', menu: 'Live ops', opensFor: 'viewer' },
  {
    pattern: '/liveops/client-update',
    url: '/liveops/client-update',
    menu: 'Live ops',
    opensFor: 'viewer',
  },
  {
    pattern: '/liveops/experiments',
    url: '/liveops/experiments',
    menu: 'Live ops',
    opensFor: 'viewer',
  },
  {
    pattern: '/liveops/experiments/:id',
    url: '/liveops/experiments/onboarding_tips',
    menu: null,
    opensFor: 'viewer',
  },
  { pattern: '/maintenance', url: '/maintenance', menu: 'Live ops', opensFor: 'viewer' },
  {
    pattern: '/content/recordings',
    url: '/content/recordings',
    menu: 'Content',
    opensFor: 'viewer',
  },
  {
    pattern: '/content/announcements',
    url: '/content/announcements',
    menu: 'Content',
    opensFor: 'viewer',
  },
  { pattern: '/players', url: '/players', menu: 'Players', opensFor: 'viewer' },
  {
    pattern: '/players/data-requests',
    url: '/players/data-requests',
    menu: 'Players',
    opensFor: 'viewer',
  },
  {
    pattern: '/players/data-requests/:id',
    url: '/players/data-requests/7a0e0000-0000-4000-8000-0000000000a1',
    menu: null,
    opensFor: 'viewer',
  },
  {
    pattern: '/players/:id',
    url: '/players/0a7e0000-0000-4000-8000-000000000001',
    menu: null,
    opensFor: 'viewer',
  },
  {
    pattern: '/economy/gifts',
    url: '/economy/gifts',
    menu: 'Economy',
    opensFor: 'viewer',
  },
  {
    pattern: '/economy/reconciliation',
    url: '/economy/reconciliation',
    menu: 'Economy',
    opensFor: 'viewer',
  },
  { pattern: '/users', url: '/users', menu: 'Admin', opensFor: 'admin' },
  { pattern: '/account', url: '/account', menu: null, opensFor: 'any' },
  { pattern: '/account/agent', url: '/account/agent', menu: null, opensFor: 'any' },
]

const RANK: Record<string, number> = { viewer: 1, live_ops: 2, admin: 3 }

/** Whether this visitor's session reaches the page. Written out, not read from the table. */
function admitted(visitor: Visitor, page: Page): boolean {
  if (visitor === 'anonymous') return false
  if (page.opensFor === 'any') return true
  if (visitor === 'no roles' || visitor === 'unknown role') return false
  return RANK[visitor] >= RANK[page.opensFor]
}

/** What the menu may list: only pages with a menu section, only for a session that reaches them. */
function listed(visitor: Visitor, page: Page): boolean {
  return page.menu !== null && admitted(visitor, page)
}

function testRouter(): Router {
  const testRoutes = routes.map((route) => ({
    ...route,
    component: { template: '<div />' },
  })) as RouteRecordRaw[]
  const router = createRouter({ history: createMemoryHistory(), routes: testRoutes })
  installGuards(router)
  return router
}

async function go(router: Router, path: string): Promise<string> {
  await router.push(path).catch(() => undefined)
  return router.currentRoute.value.fullPath
}

/** Signs the visitor in through the fixture API, and returns the roles on the session. */
async function signInAs(visitor: Visitor): Promise<string[]> {
  if (visitor === 'anonymous') return []

  if (visitor === 'no roles' || visitor === 'unknown role') {
    const roles = visitor === 'no roles' ? [] : ['auditor']
    server.use(
      http.post('/admin-auth/login', () =>
        HttpResponse.json({
          access_token: 'tok_matrix',
          expires_in: 3600,
          user: { id: 'usr_matrix', name: 'Matrix', roles },
        }),
      ),
    )
    await useSessionStore().signIn('matrix@example.com', 'x')
    return roles
  }

  const email = { viewer: 'viewer', live_ops: 'liveops', admin: 'admin' }[visitor]
  await useSessionStore().signIn(`${email}@example.com`, 'x')
  return useSessionStore().roles
}

beforeEach(async () => {
  setActivePinia(createPinia())
  resetClient()
  await fetch('/admin-auth/logout', { method: 'POST' })
})

describe('the matrix covers the route table', () => {
  it('lists every guarded route, so a new page cannot be added without a row', () => {
    const guarded = routes
      .filter((route) => route.meta?.public !== true && route.redirect === undefined)
      .map((route) => route.path)
      .sort()
    expect(PAGES.map((page) => page.pattern).sort()).toEqual(guarded)
  })

  it('has a URL for each page that the route table really resolves to that page', () => {
    const router = testRouter()
    for (const page of PAGES) {
      const resolved = router.resolve(page.url)
      expect(resolved.matched.at(-1)?.path, `${page.url} resolves elsewhere`).toBe(page.pattern)
    }
  })
})

describe.each(VISITORS)('a visitor who is %s', (visitor) => {
  it.each(PAGES.map((page) => [page.url, page] as const))('direct URL %s', async (_url, page) => {
    const roles = await signInAs(visitor)
    expect(useSessionStore().status === 'authenticated').toBe(visitor !== 'anonymous')
    const router = testRouter()

    const landed = await go(router, page.url)

    if (visitor === 'anonymous') {
      expect(landed).toBe(`${LOGIN_PATH}?returnTo=${page.url}`)
    } else if (admitted(visitor, page)) {
      expect(landed, `roles ${JSON.stringify(roles)}`).toBe(page.url)
    } else {
      expect(landed, `roles ${JSON.stringify(roles)}`).toBe(`${DENIED_PATH}?area=${page.url}`)
    }
  })

  it('sees in the menu exactly the pages it may open that have a section', async () => {
    const roles = await signInAs(visitor)
    const inMenu = navGroups(routes, roles).flatMap((section) =>
      section.items.map((item) => item.path),
    )

    const expected = PAGES.filter((page) => listed(visitor, page)).map((page) => page.pattern)
    expect(inMenu.sort()).toEqual(expected.sort())
  })

  it('is offered the same pages by the command palette, plus its own account pages', async () => {
    // The shell renders neither the menu nor the palette without a session, so
    // there is nothing to offer a signed-out visitor and the question is moot.
    if (visitor === 'anonymous') return
    const roles = await signInAs(visitor)
    const offered = paletteEntries(routes, roles).map((entry) => entry.path)

    const expected = PAGES.filter(
      (page) =>
        listed(visitor, page) ||
        ((page.pattern === '/account' || page.pattern === '/account/agent') &&
          admitted(visitor, page)),
    ).map((page) => page.pattern)
    expect(offered.sort()).toEqual(expected.sort())
  })

  it('never lists a page in the menu that its own direct URL would refuse', async () => {
    const roles = await signInAs(visitor)
    if (visitor === 'anonymous') return
    const router = testRouter()

    for (const section of navGroups(routes, roles)) {
      for (const item of section.items) {
        // Menu items are fixed paths, so the item path is also a concrete URL.
        expect(await go(router, item.path), `${item.path} is listed but refused`).toBe(item.path)
      }
    }
  })
})
