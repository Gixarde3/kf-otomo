import { flushPromises, mount } from '@vue/test-utils'
import { HttpResponse, http } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { describe, expect, it } from 'vitest'

import AppShell from '@/components/AppShell.vue'
import { server } from '@/mocks/server'
import { useProposalsStore } from '@/stores/proposals'
import { useSessionStore } from '@/stores/session'

/**
 * The pending-count badge on the Review item: shown when proposals wait, absent when
 * none do, read from the server rather than assumed, and never asked for by a session
 * that is not signed in.
 */

const STUBS = {
  IonSplitPane: true,
  IonMenu: true,
  IonHeader: true,
  IonToolbar: true,
  IonTitle: true,
  IonContent: true,
  IonList: true,
  IonItem: true,
  IonLabel: true,
  IonNote: true,
  IonMenuToggle: true,
  IonRouterOutlet: true,
  RoutePalette: true,
}

function answer(pendingCount: number): void {
  server.use(
    http.get('/api/admin/config/proposals', () =>
      HttpResponse.json({
        proposals: [],
        next_before: null,
        pending_count: pendingCount,
        approval_channels: [],
      }),
    ),
  )
}

async function shellFor(roles: string[], signedIn = true) {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  if (signedIn) {
    store.user = { id: 'usr_test', name: 'Test Operator', roles }
    store.status = 'authenticated'
  }
  const router = createRouter({ history: createMemoryHistory(), routes: [] })
  const wrapper = mount(AppShell, {
    global: { plugins: [router, pinia], stubs: STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  return wrapper
}

describe('the Review badge', () => {
  it('shows how many proposals are pending, on the Review item only', async () => {
    answer(3)
    const wrapper = await shellFor(['viewer'])

    const badges = wrapper.findAll('[data-testid="nav-pending-badge"]')
    expect(badges).toHaveLength(1)
    expect(badges[0].text()).toBe('3')
    expect(badges[0].attributes('aria-label')).toBe('3 pending')
    expect(wrapper.text()).toContain('Review')
    wrapper.unmount()
  })

  it('is absent when nothing is pending', async () => {
    answer(0)
    const wrapper = await shellFor(['admin'])

    expect(wrapper.find('[data-testid="nav-pending-badge"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('keeps the last number when a refresh fails, rather than flickering away', async () => {
    answer(2)
    const wrapper = await shellFor(['live_ops'])
    expect(wrapper.get('[data-testid="nav-pending-badge"]').text()).toBe('2')

    server.use(http.get('/api/admin/config/proposals', () => HttpResponse.error()))
    await useProposalsStore().refresh()
    await flushPromises()
    expect(wrapper.get('[data-testid="nav-pending-badge"]').text()).toBe('2')
    wrapper.unmount()
  })

  it('does not ask while signed out', async () => {
    let asked = 0
    server.use(
      http.get('/api/admin/config/proposals', () => {
        asked += 1
        return HttpResponse.json({ proposals: [], pending_count: 9, approval_channels: [] })
      }),
    )
    const wrapper = await shellFor([], false)

    expect(asked).toBe(0)
    expect(wrapper.find('[data-testid="nav-pending-badge"]').exists()).toBe(false)
    wrapper.unmount()
  })
})
