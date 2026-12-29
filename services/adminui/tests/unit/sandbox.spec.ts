import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { clearToasts } from '@/composables/useToast'
import { useSessionStore } from '@/stores/session'
import AnnouncementsExample from '@/views/dev/sandbox/AnnouncementsExample.vue'
import EconomyExample from '@/views/dev/sandbox/EconomyExample.vue'
import PlayersExample from '@/views/dev/sandbox/PlayersExample.vue'
import SandboxView from '@/views/dev/SandboxView.vue'
import StatesExample from '@/views/dev/sandbox/StatesExample.vue'

/**
 * The sandbox examples are development tooling, not product, so this is a smoke
 * test: each one renders for each kind of session, and the behaviours the sandbox
 * exists to show are the ones asserted. The browser walk-through is where they are
 * judged; this stops them rotting unnoticed when a shared component changes.
 */

const STUBS = {
  IonButton: { template: '<button v-bind="$attrs"><slot /></button>' },
  IonModal: { props: ['isOpen'], template: '<div v-if="isOpen"><slot /></div>' },
  IonHeader: true,
  IonToolbar: true,
  IonTitle: true,
  IonSpinner: true,
}

function mountAs(component: object, roles: string[]) {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'
  // The sandbox keeps the selected example in the query, so its tabs navigate; a
  // catch-all route lets them do that without a page behind them.
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [{ path: '/:pathMatch(.*)*', component: { template: '<div />' } }],
  })
  return mount(component, {
    global: { plugins: [router, pinia], stubs: STUBS, renderStubDefaultSlot: true },
  })
}

beforeEach(() => {
  vi.useFakeTimers()
  clearToasts()
})

afterEach(() => {
  clearToasts()
  vi.useRealTimers()
})

describe.each([
  ['Announcements', AnnouncementsExample],
  ['Economy', EconomyExample],
  ['Players', PlayersExample],
  ['States', StatesExample],
])('%s example', (_name, component) => {
  it.each(['viewer', 'live_ops', 'admin'])('renders for a %s', async (role) => {
    const wrapper = mountAs(component, [role])
    await vi.advanceTimersByTimeAsync(1000)
    await flushPromises()
    expect(wrapper.text().length).toBeGreaterThan(0)
    wrapper.unmount()
  })
})

describe('Economy example', () => {
  it('offers a grant to live_ops and not to a viewer', async () => {
    for (const [role, expected] of [
      ['live_ops', true],
      ['viewer', false],
    ] as const) {
      const wrapper = mountAs(EconomyExample, [role])
      await wrapper.get('form').trigger('submit')
      await vi.advanceTimersByTimeAsync(1000)
      await flushPromises()
      expect(wrapper.find('[data-testid="economy-grant"]').exists(), role).toBe(expected)
      wrapper.unmount()
    }
  })
})

describe('Players example', () => {
  it('narrows with the status filter and shows an empty state for no match', async () => {
    const wrapper = mountAs(PlayersExample, ['viewer'])
    expect(wrapper.findAll('.data-table__row')).toHaveLength(8)

    await wrapper.findAll('select')[0].setValue('banned')
    expect(wrapper.findAll('.data-table__row')).toHaveLength(2)

    await wrapper.get('input').setValue('zzz')
    expect(wrapper.text()).toContain('No players match')
    wrapper.unmount()
  })
})

describe('States example', () => {
  it('shows a 403 without the words the fake server used', async () => {
    const wrapper = mountAs(StatesExample, ['viewer'])
    const forbidden = wrapper.findAll('button').find((button) => button.text().includes('403'))
    await forbidden?.trigger('click')

    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('server.tuning')
    expect(wrapper.find('.data-table').exists()).toBe(false)
    wrapper.unmount()
  })
})

/**
 * Switches the sandbox to the economy sample and runs its lookup, which is what puts
 * a role-gated control on screen. The tab is a route change, so it needs a flush
 * before the panel behind it exists.
 */
async function openEconomy(wrapper: ReturnType<typeof mountAs>): Promise<void> {
  await wrapper.get('[data-testid="sandbox-tab-economy"]').trigger('click')
  await flushPromises()
  await flushPromises()
  await wrapper.get('form').trigger('submit')
  await vi.advanceTimersByTimeAsync(1000)
  await flushPromises()
}

describe('the Preview as picker', () => {
  const picker = '[data-testid="sandbox-preview-role"]'
  const options = (wrapper: ReturnType<typeof mountAs>) =>
    wrapper
      .get(picker)
      .findAll('option')
      .map((option) => option.text())

  it('shows an admin what a viewer would see, without changing the session', async () => {
    // The economy sample is the one example with a role-gated control: a viewer may
    // look a player up but is offered no grant.
    const wrapper = mountAs(SandboxView, ['admin'])
    await openEconomy(wrapper)
    expect(wrapper.find('[data-testid="economy-grant"]').exists()).toBe(true)

    await wrapper.get(picker).setValue('viewer')
    expect(wrapper.find('[data-testid="economy-grant"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('Your role can read a wallet but not change it.')
    // The session itself is untouched.
    expect(useSessionStore().roles).toEqual(['admin'])

    await wrapper.get(picker).setValue('actual')
    expect(wrapper.find('[data-testid="economy-grant"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('offers only the roles at or below the session', () => {
    const admin = mountAs(SandboxView, ['admin'])
    expect(options(admin)).toEqual(['My role (admin)', 'viewer', 'live_ops', 'admin'])
    admin.unmount()

    const liveOps = mountAs(SandboxView, ['live_ops'])
    expect(options(liveOps)).toEqual(['My role (live_ops)', 'viewer', 'live_ops'])
    liveOps.unmount()
  })

  it('gives a viewer no picker, and shows the read-only screens as they are', async () => {
    const wrapper = mountAs(SandboxView, ['viewer'])
    expect(wrapper.find(picker).exists()).toBe(false)
    await openEconomy(wrapper)
    expect(wrapper.find('[data-testid="economy-grant"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('Your role can read a wallet but not change it.')
    wrapper.unmount()
  })
})
