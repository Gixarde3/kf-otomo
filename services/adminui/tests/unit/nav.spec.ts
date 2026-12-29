import type { RouteRecordRaw } from 'vue-router'
import { describe, expect, it } from 'vitest'

import { routes } from '@/router'
import { breadcrumbs, NAV_GROUP_ORDER, navGroups, paletteEntries } from '@/router/nav'

/**
 * The navigation model derived from the route table.
 *
 * These are the properties the shell and the palette both rely on: the role
 * filter matches the guard's own `hasRoleAtLeast`, the order is explicit,
 * empty groups disappear, and every route marked `nav` names a real group so a
 * future ticket cannot add a page that never shows up.
 */

describe('navGroups', () => {
  it('shows a viewer the sections it may open, in operator-task order', () => {
    const sections = navGroups(routes, 'viewer')

    expect(sections.map((section) => section.group)).toEqual([
      'live-ops',
      'content',
      'players',
      'economy',
      'services',
      'audit',
    ])
    expect(sections.map((section) => section.label)).toEqual([
      'Live ops',
      'Content',
      'Players',
      'Economy',
      'Services',
      'Audit',
    ])
    expect(sections[0].items.map((item) => item.label)).toEqual([
      'Namespaces',
      'Packs',
      'Releases',
      'Review',
      'Maintenance',
      'Update gate',
      'Client update',
      'Experiments',
    ])
    expect(sections[1].items.map((item) => item.path)).toEqual([
      '/content/recordings',
      '/content/announcements',
    ])
    expect(sections[2].items.map((item) => item.path)).toEqual([
      '/players',
      '/players/data-requests',
    ])
    expect(sections[3].items.map((item) => item.path)).toEqual([
      '/economy/gifts',
      '/economy/reconciliation',
    ])
    expect(sections[4].items.map((item) => item.path)).toEqual([
      '/dashboard',
      '/dashboard/logs',
      '/dashboard/gameservers',
      '/dashboard/fleet',
    ])
    expect(sections[5].items.map((item) => item.path)).toEqual(['/dashboard/audit'])
  })

  it('shows the same sections to live_ops, and adds Admin only for admin', () => {
    const liveOps = navGroups(routes, ['live_ops'])
    expect(liveOps.map((section) => section.group)).toEqual([
      'live-ops',
      'content',
      'players',
      'economy',
      'services',
      'audit',
    ])

    const admin = navGroups(routes, ['admin'])
    expect(admin.map((section) => section.group)).toEqual([
      'live-ops',
      'content',
      'players',
      'economy',
      'services',
      'audit',
      'admin',
    ])
    expect(admin[6].label).toBe('Admin')
    expect(admin[6].items.map((item) => item.label)).toEqual(['Users'])
    expect(admin[6].items[0].path).toBe('/users')
  })

  it('renders the sections in the order operators work through them', () => {
    expect([...NAV_GROUP_ORDER]).toEqual([
      'live-ops',
      'content',
      'players',
      'economy',
      'services',
      'audit',
      'admin',
      'dev',
    ])
  })

  it('shows a section the moment a route is added to it, and only to roles that reach it', () => {
    // Without the real Players and Economy pages, so the sections start out absent.
    const withoutThem = routes.filter(
      (route) => route.meta?.navGroup !== 'players' && route.meta?.navGroup !== 'economy',
    )
    expect(navGroups(withoutThem, 'live_ops').map((section) => section.group)).toEqual([
      'live-ops',
      'content',
      'services',
      'audit',
    ])
    const added = [
      ...withoutThem,
      {
        path: '/economy/grants',
        name: 'economy-grants',
        component: { template: '<div />' },
        meta: { minRole: 'live_ops', title: 'Grants', nav: true, navGroup: 'economy', navOrder: 1 },
      },
      {
        path: '/players',
        name: 'players',
        component: { template: '<div />' },
        meta: { minRole: 'viewer', title: 'Players', nav: true, navGroup: 'players', navOrder: 1 },
      },
    ] as RouteRecordRaw[]

    const groupsFor = (roles: string) => navGroups(added, roles).map((section) => section.group)
    expect(groupsFor('viewer')).toEqual(['live-ops', 'content', 'players', 'services', 'audit'])
    expect(groupsFor('live_ops')).toEqual([
      'live-ops',
      'content',
      'players',
      'economy',
      'services',
      'audit',
    ])
  })

  it('drops a group with no visible item', () => {
    const sections = navGroups(routes, 'viewer')
    // A viewer reaches neither /users nor any other admin route, so the section
    // must not render empty.
    expect(sections.map((section) => section.group)).not.toContain('admin')
    expect(sections.every((section) => section.items.length > 0)).toBe(true)
  })

  it('hides Users from live_ops and shows it to admin', () => {
    const labels = (roles: string) =>
      navGroups(routes, roles).flatMap((section) => section.items.map((item) => item.label))
    expect(labels('live_ops')).not.toContain('Users')
    expect(labels('viewer')).not.toContain('Users')
    expect(labels('admin')).toContain('Users')
  })

  it('treats a single role string like a one-role list', () => {
    expect(navGroups(routes, 'viewer')).toEqual(navGroups(routes, ['viewer']))
  })

  it('gives every nav:true route a known navGroup', () => {
    for (const route of routes) {
      if (route.meta?.nav !== true) continue
      expect(NAV_GROUP_ORDER).toContain(route.meta.navGroup)
      expect(typeof route.meta.title).toBe('string')
    }
  })
})

describe('paletteEntries', () => {
  it('adds the account page for every signed-in role without putting it in a nav group', () => {
    // It is linked from the sidebar footer, not the sections.
    for (const roles of [['viewer'], ['live_ops'], ['admin']]) {
      const paths = navGroups(routes, roles).flatMap((section) =>
        section.items.map((item) => item.path),
      )
      expect(paths).not.toContain('/account')
      const account = paletteEntries(routes, roles).find((entry) => entry.path === '/account')
      expect(account?.label).toBe('Account')
    }
  })

  it('still contains the role-filtered navigation it is built from', () => {
    const labels = paletteEntries(routes, ['admin']).map((entry) => entry.label)
    expect(labels).toContain('Overview')
    expect(labels).toContain('Users')
    expect(labels).toContain('Account')
  })

  it('offers the Players and Reconciliation pages to a viewer, but not the parameterised player page', () => {
    const entries = paletteEntries(routes, ['viewer'])
    expect(entries.find((entry) => entry.path === '/players')).toMatchObject({
      label: 'Players',
      groupLabel: 'Players',
    })
    expect(entries.find((entry) => entry.path === '/economy/reconciliation')).toMatchObject({
      label: 'Reconciliation',
      groupLabel: 'Economy',
    })
    // The palette lists fixed paths only; `/players/:id` is reached from the list.
    expect(entries.some((entry) => entry.path.includes(':'))).toBe(false)
  })
})

describe('breadcrumbs', () => {
  it('returns the list route as the only, current crumb', () => {
    expect(breadcrumbs({ name: 'config-namespaces' }, routes)).toEqual([
      { label: 'Namespaces', to: null },
    ])
  })

  it('links the list from the editor and names the namespace as the last crumb', () => {
    expect(
      breadcrumbs(
        { name: 'config-namespace-editor', params: { namespace: 'balance.weapons' } },
        routes,
      ),
    ).toEqual([
      { label: 'Namespaces', to: '/config' },
      { label: 'balance.weapons', to: null },
    ])
  })

  it('resolves a URL-encoded namespace from the route param', () => {
    expect(
      breadcrumbs(
        { name: 'config-namespace-editor', params: { namespace: 'ui.presentation' } },
        routes,
      )[1].label,
    ).toBe('ui.presentation')
  })

  it('hangs the schema page off the namespace list', () => {
    expect(
      breadcrumbs({ name: 'config-namespace-schema', params: { name: 'balance.weapons' } }, routes),
    ).toEqual([
      { label: 'Namespaces', to: '/config' },
      { label: 'balance.weapons', to: null },
    ])
  })

  it('has no crumbs for a route without a name', () => {
    expect(breadcrumbs({ params: {} }, routes)).toEqual([])
  })
})
