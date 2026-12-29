import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { HttpResponse, http } from 'msw'
import { createMemoryHistory, createRouter } from 'vue-router'
import { describe, expect, it } from 'vitest'

import dashboardGameServersFixture from '@/mocks/fixtures/dashboard-gameservers.json'
import { server } from '@/mocks/server'
import GameServersView from '@/views/dashboard/GameServersView.vue'

/**
 * The game-server release page against the fixture API: one row per server with
 * what it reports, a status chip whose text (not just its colour) says whether it
 * has the head release, and "Not reported" in words for a server that says nothing.
 */

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonButton: true,
  IonSpinner: true,
}

async function mountView(): Promise<VueWrapper> {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      {
        path: '/dashboard/gameservers',
        name: 'dashboard-gameservers',
        component: { template: '<div />' },
      },
    ],
  })
  await router.push('/dashboard/gameservers')
  await router.isReady()

  const wrapper = mount(GameServersView, {
    global: { plugins: [router], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return wrapper
}

function row(wrapper: VueWrapper, serverId: string) {
  const found = wrapper
    .findAll('.data-table__row')
    .find((candidate) => candidate.text().includes(serverId))
  expect(found, `no row for ${serverId}`).toBeDefined()
  return found!
}

describe('GameServersView', () => {
  it('shows each server with its address, state, players, build and release fields', async () => {
    const wrapper = await mountView()

    expect(wrapper.findAll('.data-table__row')).toHaveLength(3)

    const first = row(wrapper, 'gs-1').text()
    expect(first).toContain('gs-1:27015')
    expect(first).toContain('busy')
    expect(first).toContain('5 / 8')
    expect(first).toContain('1.8.0-4f2a9c1')
    expect(first).toContain('17')
    expect(first).toContain('42 / none staged')
    expect(first).toContain('3 s ago')
    wrapper.unmount()
  })

  it('shows the installed and the staged docs release side by side', async () => {
    const wrapper = await mountView()
    expect(row(wrapper, 'gs-2').text()).toContain('41 / 42')
    wrapper.unmount()
  })

  it('says Not reported in words for a server that reports nothing, never a blank or a zero', async () => {
    const wrapper = await mountView()
    const text = row(wrapper, 'gs-3').text()
    expect(text.match(/Not reported/g)?.length).toBe(2)
    expect(text).not.toContain('null')
    wrapper.unmount()
  })

  it('shows an empty config release as a dash with a tooltip, not as a broken cell', async () => {
    const [first, ...rest] = dashboardGameServersFixture.servers
    server.use(
      http.get('/api/admin/dashboard/gameservers', () =>
        HttpResponse.json({
          ...dashboardGameServersFixture,
          servers: [{ ...first, config_release: '' }, ...rest],
        }),
      ),
    )
    const wrapper = await mountView()

    // gs-1 reports a docs release but no config release (the optional field).
    const cell = row(wrapper, 'gs-1').get('[data-testid="gameserver-config-release-empty"]')
    expect(cell.text()).toBe('—')
    expect(cell.attributes('title')).toBe('not reported by this server')
    // The docs release is the authoritative indicator, so the chip is unaffected.
    expect(wrapper.get('[data-testid="gameserver-status-gs-1"]').text()).toBe('Current')
    // A server that does report one has no dash.
    expect(
      row(wrapper, 'gs-2').find('[data-testid="gameserver-config-release-empty"]').exists(),
    ).toBe(false)
    expect(row(wrapper, 'gs-2').text()).toContain('16')
    wrapper.unmount()
  })

  it('labels the status chip in text: Current, Behind, Unknown', async () => {
    const wrapper = await mountView()
    expect(wrapper.get('[data-testid="gameserver-status-gs-1"]').text()).toBe('Current')
    expect(wrapper.get('[data-testid="gameserver-status-gs-2"]').text()).toBe('Behind')
    expect(wrapper.get('[data-testid="gameserver-status-gs-3"]').text()).toBe('Unknown')
    wrapper.unmount()
  })

  it('flags a heartbeat that has gone quiet', async () => {
    const wrapper = await mountView()
    const beat = (id: string) => row(wrapper, id).get('[data-testid="gameserver-heartbeat"]')
    expect(beat('gs-1').classes()).not.toContain('gs__stale')
    expect(beat('gs-3').classes()).toContain('gs__stale')
    expect(beat('gs-3').text()).toBe('15 s ago')
    wrapper.unmount()
  })

  it('names the channel head the statuses were computed against', async () => {
    const wrapper = await mountView()
    const head = wrapper.get('[data-testid="gameservers-head"]').text()
    expect(head).toContain('staging')
    expect(head).toContain('42')
    expect(wrapper.find('[data-testid="gameservers-degraded"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('says so when the head could not be read, and names the degraded upstream', async () => {
    server.use(
      http.get('/api/admin/dashboard/gameservers', () =>
        HttpResponse.json({
          ...dashboardGameServersFixture,
          head: { channel: 'staging', release_id: null },
          degraded: ['ops'],
        }),
      ),
    )
    const wrapper = await mountView()
    expect(wrapper.get('[data-testid="gameservers-head"]').text()).toContain('could not be read')
    expect(wrapper.get('[data-testid="gameservers-degraded"]').text()).toContain('ops')
    wrapper.unmount()
  })

  it('shows an empty pool as an empty state', async () => {
    server.use(
      http.get('/api/admin/dashboard/gameservers', () =>
        HttpResponse.json({ ...dashboardGameServersFixture, servers: [] }),
      ),
    )
    const wrapper = await mountView()
    expect(wrapper.text()).toContain('No game servers')
    expect(wrapper.findAll('.data-table__row')).toHaveLength(0)
    wrapper.unmount()
  })

  it('shows a failure instead of stale rows when the dashboard cannot answer', async () => {
    server.use(
      http.get('/api/admin/dashboard/gameservers', () =>
        HttpResponse.json(
          {
            error: {
              code: 'upstream_error',
              message: 'the allocator could not be read',
              request_id: 'r1',
            },
          },
          { status: 502 },
        ),
      ),
    )
    const wrapper = await mountView()
    expect(wrapper.findAll('.data-table__row')).toHaveLength(0)
    expect(wrapper.find('[role="alert"], .error-panel').exists()).toBe(true)
    wrapper.unmount()
  })
})
