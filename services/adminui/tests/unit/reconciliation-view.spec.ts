import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { http, HttpResponse } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it } from 'vitest'
import { createMemoryHistory, createRouter } from 'vue-router'

import { resetClient } from '@/api/client'
import { resetPlayersEconomyMock, setReconciliationHealthy } from '@/mocks/playersEconomy'
import { server } from '@/mocks/server'
import ReconciliationView from '@/views/economy/ReconciliationView.vue'

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: { template: '<button v-bind="$attrs"><slot /></button>' },
}

async function mountView(): Promise<VueWrapper> {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [{ path: '/economy/reconciliation', component: ReconciliationView }],
  })
  await router.push('/economy/reconciliation')
  await router.isReady()
  const wrapper = mount(ReconciliationView, {
    global: { plugins: [router], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return wrapper
}

beforeEach(() => {
  setActivePinia(createPinia())
  resetClient()
  resetPlayersEconomyMock()
})

describe('the reconciliation report', () => {
  it('says plainly that every account matches when nothing disagrees', async () => {
    setReconciliationHealthy(true)
    const wrapper = await mountView()
    expect(wrapper.get('[data-testid="reconciliation-healthy"]').text()).toContain(
      'Every account matches its journal',
    )
    expect(wrapper.find('.data-table').exists()).toBe(false)
    wrapper.unmount()
  })

  it('lists each disagreeing account with both numbers and the gap', async () => {
    const wrapper = await mountView()
    expect(wrapper.get('[data-testid="reconciliation-count"]').text()).toContain(
      '2 accounts disagree',
    )
    const rows = wrapper.findAll('tbody tr')
    expect(rows).toHaveLength(2)
    expect(rows[0].text()).toContain('b3c1f0a2-5d4e-4a7b-9c10-2f6e8d7a1b01')
    expect(rows[0].text()).toContain('1,200')
    expect(rows[0].text()).toContain('1,150')
    expect(rows[0].text()).toContain('+50')
    // A missing cache row reads as cached 0 against the journal's 75.
    expect(rows[1].text()).toContain('account has no cached balance row')
    expect(rows[1].text()).toContain('-75')
    wrapper.unmount()
  })

  it('links each player-owned row to that player and drops the old notice', async () => {
    const wrapper = await mountView()
    const links = wrapper.findAll('[data-testid="reconciliation-player-link"]')
    expect(links.map((l) => l.attributes('href'))).toEqual([
      '/players/0a7e0000-0000-4000-8000-000000000001',
      '/players/0a7e0000-0000-4000-8000-000000000002',
    ])
    expect(wrapper.find('[data-testid="reconciliation-note"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('cannot link')
    wrapper.unmount()
  })

  it('does not link a system account, which no player owns', async () => {
    server.use(
      http.get('/api/admin/economy/reconciliation', () =>
        HttpResponse.json({
          imbalances: [
            {
              account_id: 'a1a1a1a1-5d4e-4a7b-9c10-2f6e8d7a1b09',
              player_id: null,
              owner_kind: 'system:faucet',
              currency: 'coins',
              cached: 0,
              entries: -5,
              reason: 'cached balance does not equal the sum of entries',
            },
          ],
          count: 1,
        }),
      ),
    )
    const wrapper = await mountView()
    expect(wrapper.find('tbody a').exists()).toBe(false)
    expect(wrapper.get('tbody').text()).toContain('System account')
    wrapper.unmount()
  })

  it('shows one disagreeing account in the singular', async () => {
    server.use(
      http.get('/api/admin/economy/reconciliation', () =>
        HttpResponse.json({
          imbalances: [
            {
              account_id: 'b3c1f0a2-5d4e-4a7b-9c10-2f6e8d7a1b01',
              player_id: '0a7e0000-0000-4000-8000-000000000001',
              owner_kind: 'player',
              currency: 'coins',
              cached: 5,
              entries: 4,
              reason: 'cached balance does not equal the sum of entries',
            },
          ],
          count: 1,
        }),
      ),
    )
    const wrapper = await mountView()
    expect(wrapper.get('[data-testid="reconciliation-count"]').text()).toContain(
      '1 account disagrees',
    )
    wrapper.unmount()
  })

  it('shows only the refusal on a 403', async () => {
    server.use(
      http.get('/api/admin/economy/reconciliation', () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'leak', request_id: 'req_403' } },
          { status: 403 },
        ),
      ),
    )
    const wrapper = await mountView()
    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="reconciliation-healthy"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('Every account matches')
    wrapper.unmount()
  })

  it('shows a failure, not the healthy message, when the check itself fails', async () => {
    server.use(
      http.get('/api/admin/economy/reconciliation', () =>
        HttpResponse.json(
          { error: { code: 'internal_error', message: 'boom', request_id: 'req_500' } },
          { status: 500 },
        ),
      ),
    )
    const wrapper = await mountView()
    expect(wrapper.text()).toContain('That did not work.')
    expect(wrapper.text()).not.toContain('Every account matches')
    expect(wrapper.findAll('button').map((b) => b.text())).toContain('Try again')
    wrapper.unmount()
  })
})
