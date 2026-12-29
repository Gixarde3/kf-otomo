import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createMemoryHistory, createRouter } from 'vue-router'

import { resetClient } from '@/api/client'
import { listDataRequests } from '@/api/dataRequests'
import { clearToasts } from '@/composables/useToast'
import { resetDataRequestsMock } from '@/mocks/dataRequests'
import { resetPlayersEconomyMock } from '@/mocks/playersEconomy'
import { useSessionStore } from '@/stores/session'
import DataRequestDetailView from '@/views/players/DataRequestDetailView.vue'
import DataRequestsView from '@/views/players/DataRequestsView.vue'
import PlayerDetailView from '@/views/players/PlayerDetailView.vue'

/**
 * The player data panel, the queue and one request. What matters: asking is admin only, an
 * erasure needs a reason and the player's tag typed before it can be sent, the queue filters by
 * state, and a request shows what each service did with the actions its state allows.
 */

const env = vi.hoisted(() => ({ environment: 'dev' }))

vi.mock('@/api/env', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/env')>()
  return { ...actual, envConfig: () => ({ ...actual.envConfig(), environment: env.environment }) }
})

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonTitle: true,
  IonMenuButton: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: { template: '<button v-bind="$attrs"><slot /></button>' },
  IonModal: { props: ['isOpen'], template: '<div v-if="isOpen"><slot /></div>' },
}

const MIKA = '0a7e0000-0000-4000-8000-000000000001'
const MIKA_TAG = 'Mika#0042'
const FAILED_ERASE = '7a0e0000-0000-4000-8000-0000000000a2'
const DONE_EXPORT = '7a0e0000-0000-4000-8000-0000000000a1'

async function mountAt(roles: string[], path: string, component: object): Promise<VueWrapper> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/players/data-requests', component: DataRequestsView },
      { path: '/players/data-requests/:id', component: DataRequestDetailView },
      { path: '/players/:id', component: PlayerDetailView },
      { path: '/:pathMatch(.*)*', component: { template: '<div />' } },
    ],
  })
  await router.push(path)
  await router.isReady()
  const wrapper = mount(component, {
    global: { plugins: [router, pinia], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return wrapper
}

beforeEach(() => {
  resetClient()
  resetDataRequestsMock()
  resetPlayersEconomyMock()
  clearToasts()
  env.environment = 'dev'
})

describe('the player data panel', () => {
  it('lists the player’s requests and offers nothing to a viewer', async () => {
    const wrapper = await mountAt(['viewer'], `/players/${MIKA}`, PlayerDetailView)
    const panel = wrapper.get('[data-testid="player-data-panel"]')
    expect(panel.text()).toContain('export')
    expect(panel.text()).toContain('erase')
    expect(wrapper.get('[data-testid="erase-open"]').attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-testid="data-role-note"]').text()).toContain('admin')
  })

  it('erases only with a reason and the player’s tag typed', async () => {
    const wrapper = await mountAt(['admin'], `/players/${MIKA}`, PlayerDetailView)
    await wrapper.get('[data-testid="erase-open"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="erase-warning"]').text()).toContain('cannot be undone')
    const submit = () => wrapper.get('[data-testid="data-request-submit"]')
    expect(submit().attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="erase-confirm-tag"]').setValue(MIKA_TAG)
    expect(submit().attributes('disabled')).toBeUndefined()

    await submit().trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="data-request-result"]').exists()).toBe(false)

    await wrapper.get('[data-testid="data-request-reason"]').setValue('erasure requested by email')
    await submit().trigger('click')
    await flushPromises()
    // The player already has an open erasure in the fixture: Session answers that one.
    expect(wrapper.get('[data-testid="data-request-result"]').text()).toContain('queued')
  })

  it('exports, and the new request is in the queue', async () => {
    const wrapper = await mountAt(['admin'], `/players/${MIKA}`, PlayerDetailView)
    await wrapper.get('[data-testid="export-open"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="data-request-reason"]').setValue('access request by email')
    await wrapper.get('[data-testid="data-request-submit"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="data-request-result"]').exists()).toBe(true)
    const staff = (await listDataRequests({ playerId: MIKA })).items.filter(
      (r) => r.origin === 'staff',
    )
    expect(staff).toHaveLength(1)
    expect(staff[0].kind).toBe('export')
  })
})

describe('the queue and one request', () => {
  it('lists every request and follows the state in the URL', async () => {
    const wrapper = await mountAt(
      ['viewer'],
      '/players/data-requests?state=failed',
      DataRequestsView,
    )
    const links = wrapper
      .findAll('a')
      .map((a) => a.attributes('href') ?? '')
      .filter((href) => href.startsWith('/players/data-requests/'))
    expect(links).toEqual([`/players/data-requests/${FAILED_ERASE}`])
  })

  it('shows what each service did, and offers retry to an admin', async () => {
    const wrapper = await mountAt(
      ['admin'],
      `/players/data-requests/${FAILED_ERASE}`,
      DataRequestDetailView,
    )
    const steps = wrapper.get('[data-testid="request-steps"]').text()
    expect(steps).toContain('match_player')
    expect(steps).toContain('anonymised')
    expect(steps).toContain('not configured on this deployment')
    expect(steps).toContain('economy answered 503')
    await wrapper.get('[data-testid="request-retry"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="request-state"]').text()).toBe('queued')
  })

  it('offers no actions to a viewer', async () => {
    const wrapper = await mountAt(
      ['viewer'],
      `/players/data-requests/${DONE_EXPORT}`,
      DataRequestDetailView,
    )
    expect(wrapper.find('[data-testid="request-download"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="request-kind"]').text()).toBe('export')
  })
})
