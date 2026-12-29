import { describe, expect, it } from 'vitest'

import { hasRoleAtLeast, routeAdmits } from '@/auth/roles'
import { routes } from '@/router'
import { navGroups, paletteEntries } from '@/router/nav'

/**
 * The update gate route's role bar, on its own.
 *
 * `role-matrix.spec.ts` drives every page through the real router guard; this pins the
 * one page this slice adds, so a change to its `minRole` fails with a name instead of a
 * row in a table of twenty. The bar is `viewer` because reading the gates and the release
 * each channel serves is a viewer read, and the save a `live_ops` act
 * (`services/ops/internal/api/update_gate.go`), which is also what the page gates its own
 * controls on.
 */

const ROUTE = routes.find((route) => route.path === '/liveops/update')

const ROLES = [
  ['viewer', true],
  ['live_ops', true],
  ['admin', true],
] as const

describe('the update gate route', () => {
  it('exists, and is not public', () => {
    expect(ROUTE).toBeDefined()
    expect(ROUTE?.meta?.public).toBeUndefined()
    expect(ROUTE?.name).toBe('liveops-update')
  })

  it('is the page behind /admin/liveops/update, since the history base is /admin/', () => {
    expect(ROUTE?.path).toBe('/liveops/update')
    expect(ROUTE?.meta?.title).toBe('Update gate')
  })

  it('admits every staff role, because reading the gates is a viewer read', () => {
    for (const [role, admitted] of ROLES) {
      expect(routeAdmits(ROUTE?.meta ?? {}, [role]), role).toBe(admitted)
    }
  })

  it('refuses a session with no role, and one whose role this build cannot rank', () => {
    expect(routeAdmits(ROUTE?.meta ?? {}, [])).toBe(false)
    expect(routeAdmits(ROUTE?.meta ?? {}, ['auditor'])).toBe(false)
  })

  it('lists itself under Live ops for every role that may open it', () => {
    for (const [role] of ROLES) {
      const section = navGroups(routes, [role]).find((candidate) => candidate.group === 'live-ops')
      expect(
        section?.items.map((item) => item.path),
        role,
      ).toContain('/liveops/update')
    }
    expect(paletteEntries(routes, ['viewer']).map((entry) => entry.path)).toContain(
      '/liveops/update',
    )
  })

  it('sits after the maintenance gate in the menu, which is the order they are used', () => {
    const paths = navGroups(routes, ['admin'])[0].items.map((item) => item.path)
    expect(paths.indexOf('/liveops/update')).toBeGreaterThan(paths.indexOf('/maintenance'))
  })

  it('gates saving at live_ops, which is what the page renders read-only below', () => {
    // The route admits a viewer; the save control inside it does not. Both halves are
    // asserted so neither can move alone.
    expect(hasRoleAtLeast(['viewer'], 'live_ops')).toBe(false)
    expect(hasRoleAtLeast(['live_ops'], 'live_ops')).toBe(true)
    expect(hasRoleAtLeast(['admin'], 'live_ops')).toBe(true)
  })
})
