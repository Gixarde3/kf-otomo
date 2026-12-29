import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { describe, expect, it } from 'vitest'

import AppShell from '@/components/AppShell.vue'
import { useSessionStore } from '@/stores/session'

/**
 * What the shell tells a person about the session they are in. The menu is
 * already filtered by role (nav.spec.ts); this covers the other half of a
 * role-aware shell: the roles are named, and a session that can read but not
 * change anything is told so once, up front, instead of finding out per page.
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

function shellFor(roles: string[]) {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'

  const router = createRouter({ history: createMemoryHistory(), routes: [] })
  return mount(AppShell, {
    global: { plugins: [router, pinia], stubs: STUBS, renderStubDefaultSlot: true },
  })
}

describe('the roles in the shell', () => {
  it('names each role the session holds', () => {
    const wrapper = shellFor(['admin'])
    expect(wrapper.get('[data-testid="shell-roles"]').text()).toContain('admin')
    wrapper.unmount()
  })

  it('tells a viewer, and only a viewer, that the session is read-only', () => {
    const viewer = shellFor(['viewer'])
    expect(viewer.find('[data-testid="shell-read-only"]').exists()).toBe(true)
    expect(viewer.get('[data-testid="shell-read-only"]').text()).toBe('read-only')
    viewer.unmount()

    for (const role of ['live_ops', 'admin']) {
      const wrapper = shellFor([role])
      expect(wrapper.find('[data-testid="shell-read-only"]').exists(), role).toBe(false)
      wrapper.unmount()
    }
  })

  it('does not call a session with no roles read-only, because it can do nothing at all', () => {
    const wrapper = shellFor([])
    expect(wrapper.find('[data-testid="shell-read-only"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="shell-roles"]').text()).toContain('no roles')
    wrapper.unmount()
  })

  it('does not call a session whose only role is unrecognised read-only either', () => {
    // It ranks 0, so it can read nothing; "read-only" would promise too much.
    const wrapper = shellFor(['auditor'])
    expect(wrapper.find('[data-testid="shell-read-only"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="shell-roles"]').text()).toContain('auditor')
    wrapper.unmount()
  })
})
