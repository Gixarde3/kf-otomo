import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { http, HttpResponse } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'
import type { Component } from 'vue'
import { beforeEach, describe, expect, it } from 'vitest'

import { resetClient } from '@/api/client'
import { server } from '@/mocks/server'
import AuditView from '@/views/dashboard/AuditView.vue'
import NamespaceListView from '@/views/config/NamespaceListView.vue'
import PacksView from '@/views/config/PacksView.vue'
import ReleaseHistoryView from '@/views/config/ReleaseHistoryView.vue'
import UsersView from '@/views/admin/UsersView.vue'
import ReconciliationView from '@/views/economy/ReconciliationView.vue'
import PlayersView from '@/views/players/PlayersView.vue'
import MaintenanceView from '@/views/liveops/MaintenanceView.vue'
import UpdateGateView from '@/views/liveops/UpdateGateView.vue'
import ClientUpdateView from '@/views/liveops/ClientUpdateView.vue'
import AnnouncementsView from '@/views/content/AnnouncementsView.vue'

/**
 * What each data page shows when the API refuses it, is down, or has not answered.
 *
 * The route guard is the first line: a role below a page's bar never reaches the
 * page. This is the second, for when the SPA's own role table and the gateway
 * disagree and the page loads anyway. The gateway then answers `insufficient_role`
 * and the page must show the refusal and nothing else: not the server's wording
 * (which can name the thing it refused), not an "empty" message that says there is
 * nothing there, not rows, and not a retry that cannot help.
 */

const LEAK = 'the admin role is required to read namespace balance.weapons'

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: true,
  IonModal: true,
}

const VIEWS: readonly (readonly [string, Component, string])[] = [
  ['Audit', AuditView, '/dashboard/audit'],
  ['Namespaces', NamespaceListView, '/config'],
  ['Packs', PacksView, '/config/packs'],
  ['Users', UsersView, '/users'],
  ['Release history', ReleaseHistoryView, '/config/releases'],
  ['Maintenance', MaintenanceView, '/maintenance'],
  ['Update gate', UpdateGateView, '/liveops/update'],
  ['Client update', ClientUpdateView, '/liveops/client-update'],
  ['Announcements', AnnouncementsView, '/content/announcements'],
  ['Players', PlayersView, '/players'],
  ['Reconciliation', ReconciliationView, '/economy/reconciliation'],
]

async function mountView(
  view: Component,
  path: string,
): Promise<{ wrapper: VueWrapper; router: Router }> {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path, component: view },
      { path: '/:pathMatch(.*)*', component: { template: '<div />' } },
    ],
  })
  await router.push(path)
  await router.isReady()
  const wrapper = mount(view, {
    global: { plugins: [router], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return { wrapper, router }
}

function refuse(status: number, code: string): void {
  server.use(
    http.all('/api/admin/*', () =>
      HttpResponse.json(
        { error: { code, message: LEAK, request_id: `req_${status}` } },
        { status },
      ),
    ),
  )
}

beforeEach(() => {
  setActivePinia(createPinia())
  resetClient()
})

describe.each(VIEWS)('%s', (_name, view, path) => {
  it('shows only the refusal when the gateway says insufficient_role', async () => {
    refuse(403, 'insufficient_role')
    const { wrapper } = await mountView(view, path)

    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('You do not have access to this')
    // The server's words named the namespace it refused; the page must not.
    expect(wrapper.text()).not.toContain('balance.weapons')
    expect(wrapper.text()).not.toContain('admin role is required')
    expect(wrapper.text()).not.toContain('insufficient_role')
    // No rows, no table, no empty-list message, no retry.
    expect(wrapper.find('.data-table').exists()).toBe(false)
    expect(wrapper.find('[data-testid="state-loading"]').exists()).toBe(false)
    expect(wrapper.text()).not.toMatch(/No (namespaces|content packs|staff users)|Nothing recorded/)
    expect(wrapper.findAll('button').map((button) => button.text())).not.toContain('Try again')
    wrapper.unmount()
  })

  it('shows an ordinary failure as a failure, with a retry, when the server breaks', async () => {
    refuse(500, 'internal')
    const { wrapper } = await mountView(view, path)

    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('That did not work.')
    expect(wrapper.findAll('button').map((button) => button.text())).toContain('Try again')
    expect(wrapper.find('.data-table').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows only the loading state until the first answer arrives', async () => {
    server.use(http.all('/api/admin/*', () => new Promise<Response>(() => undefined)))
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [
        { path, component: view },
        { path: '/:pathMatch(.*)*', component: { template: '<div />' } },
      ],
    })
    await router.push(path)
    await router.isReady()
    const wrapper = mount(view, {
      global: { plugins: [router], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="state-loading"]').exists()).toBe(true)
    expect(wrapper.find('.data-table').exists()).toBe(false)
    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(false)
    wrapper.unmount()
  })
})
