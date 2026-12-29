import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'

import { describe, expect, it } from 'vitest'

import { hasRoleAtLeast } from '@/auth/roles'
import { routes } from '@/router'
import { NAV_GROUP_LABELS } from '@/router/nav'

/**
 * ROUTE-MAP.md against the route table.
 *
 * The doc is what a person reads to learn who can open what, so it is only worth
 * having if it cannot go stale. The matrix between its markers is parsed here and
 * compared with `routes` row by row; adding, retitling or re-roling a page
 * without touching the doc fails this test, and so does the reverse.
 */

const DOC = readFileSync(resolve(process.cwd(), 'ROUTE-MAP.md'), 'utf-8')

const ROLES = ['viewer', 'live_ops', 'admin'] as const

interface Row {
  page: string
  minRole: string
  menu: string
  admitted: string[]
}

function docMatrix(): Map<string, Row> {
  const start = DOC.indexOf('<!-- route-matrix:start -->')
  const end = DOC.indexOf('<!-- route-matrix:end -->')
  expect(start).toBeGreaterThanOrEqual(0)
  expect(end).toBeGreaterThan(start)

  const rows = new Map<string, Row>()
  for (const line of DOC.slice(start, end).split('\n')) {
    if (!line.startsWith('| `')) continue
    const cells = line
      .split('|')
      .slice(1, -1)
      .map((cell) => cell.trim())
    const [path, page, minRole, menu, ...admitted] = cells
    rows.set(path.replaceAll('`', ''), { page, minRole, menu, admitted })
  }
  return rows
}

/** The pages a session has to be signed in for: not public, not a redirect. */
const guarded = routes.filter(
  (route) => route.meta?.public !== true && route.redirect === undefined,
)

function expectedRow(route: (typeof routes)[number]): Row {
  const meta = route.meta ?? {}
  const minRole = meta.minRole
  return {
    page: String(meta.title),
    minRole: minRole ?? 'any',
    menu: meta.nav === true && meta.navGroup !== undefined ? NAV_GROUP_LABELS[meta.navGroup] : '-',
    admitted: ROLES.map((role) =>
      minRole === undefined
        ? meta.anySession === true
          ? '✓'
          : '-'
        : hasRoleAtLeast([role], minRole)
          ? '✓'
          : '-',
    ),
  }
}

describe('ROUTE-MAP.md', () => {
  const documented = docMatrix()

  it('lists exactly the guarded routes in the route table', () => {
    expect([...documented.keys()].sort()).toEqual(guarded.map((route) => route.path).sort())
  })

  it.each(guarded.map((route) => [route.path, route] as const))(
    'describes %s the way the route table does',
    (path, route) => {
      expect(documented.get(path)).toEqual(expectedRow(route))
    },
  )

  it('names every menu section', () => {
    for (const label of Object.values(NAV_GROUP_LABELS)) {
      expect(DOC).toMatch(new RegExp(String.raw`^\| ${label}\s*\|`, 'm'))
    }
  })
})

describe('the route table', () => {
  it('classifies every guarded route: a role, or an explicit anySession', () => {
    for (const route of guarded) {
      const classified = route.meta?.minRole !== undefined || route.meta?.anySession === true
      expect(classified, `${route.path} names neither minRole nor anySession`).toBe(true)
    }
  })

  it('never names both, which would make the role meaningless', () => {
    for (const route of guarded) {
      const both = route.meta?.minRole !== undefined && route.meta?.anySession === true
      expect(both, `${route.path} names both minRole and anySession`).toBe(false)
    }
  })

  it('gives every guarded route a title, which is its page label and its tab title', () => {
    for (const route of guarded) {
      expect(typeof route.meta?.title, `${route.path} has no title`).toBe('string')
    }
  })
})
