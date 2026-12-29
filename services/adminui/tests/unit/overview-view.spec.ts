import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { HttpResponse, http } from 'msw'
import { createMemoryHistory, createRouter } from 'vue-router'
import { describe, expect, it } from 'vitest'

import dashboardOverviewFixture from '@/mocks/fixtures/dashboard-overview.json'
import { server } from '@/mocks/server'
import OverviewView from '@/views/dashboard/OverviewView.vue'

/**
 * The redesigned overview, mounted against the fixture API.
 *
 * Ionic is auto-stubbed: these tests are about the page's own logic and markup,
 * and the real components would drag a shadow-DOM layout in for no extra
 * coverage. The router is real so `useRouter`/`RouterLink` resolve, and the
 * shared fixture from `src/mocks/handlers.ts` is what the page reads.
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

async function mountView() {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/dashboard', name: 'dashboard-overview', component: { template: '<div />' } },
    ],
  })
  await router.push('/dashboard')
  await router.isReady()

  const wrapper = mount(OverviewView, {
    global: {
      plugins: [router],
      stubs: IONIC_STUBS,
      // The stubs stand in for Ionic, they do not hide the page: without this
      // they swallow the default slots the whole view is nested in.
      renderStubDefaultSlot: true,
    },
  })
  await flushPromises()
  await flushPromises()
  return wrapper
}

function cardNames(wrapper: VueWrapper): string[] {
  return wrapper
    .findAll('[data-testid="service-card"]')
    .map((card) => card.find('.overview__card-name').text())
}

function cardByName(wrapper: VueWrapper, name: string) {
  const card = wrapper
    .findAll('[data-testid="service-card"]')
    .find((candidate) => candidate.find('.overview__card-name').text() === name)
  expect(card).toBeDefined()
  return card!
}

/** Serve the default overview with one or more fields replaced. */
function overviewWith(overrides: Record<string, unknown>): void {
  server.use(
    http.get('/api/admin/dashboard/overview', () =>
      HttpResponse.json({
        ...dashboardOverviewFixture,
        generated_at: new Date().toISOString(),
        ...overrides,
      }),
    ),
  )
}

const CRITICAL_AND_WARNING = [
  {
    name: 'PlayerServiceDown',
    severity: 'critical',
    service: 'session',
    summary: 'session is down',
    active_at: '2026-09-29T03:10:00Z',
  },
  {
    name: 'GameServerPoolEmpty',
    severity: 'warning',
    service: '',
    summary: 'Allocator game-server pool is empty',
    active_at: '2026-09-29T02:00:00Z',
  },
]

describe('OverviewView', () => {
  it('lists the game services in request-flow order, not by trouble', async () => {
    const wrapper = await mountView()
    // A request meets the gateway first, then auth, then the services that do the
    // work. Trouble is shown by the status summary and each row's state, not by
    // moving the row.
    expect(cardNames(wrapper)).toEqual([
      'gateway_dev',
      'admin-auth',
      'config',
      'patch',
      'dashboard',
    ])
    wrapper.unmount()
  })

  it('renders a null figure in words, with units, never as a zero or a dash', async () => {
    const wrapper = await mountView()

    // Disk is null in the fixture: the host card says so in words, never "0%".
    const host = wrapper.get('[data-testid="tile-host"]')
    expect(host.text()).toContain('Disk')
    expect(host.text()).toContain('n/a')
    expect(host.text()).not.toContain('Disk 0%')

    // A null p95 reads as words, not a dash and not 0 ms.
    const gateway = cardByName(wrapper, 'gateway_dev')
    expect(gateway.text()).toContain('p95 not measured')
    expect(gateway.text()).not.toContain('p95 0')
    wrapper.unmount()
  })

  it('shows the ready reason on a not-ready card', async () => {
    const wrapper = await mountView()

    const adminAuth = cardByName(wrapper, 'admin-auth')
    expect(adminAuth.find('.overview__reason').text()).toContain('connection refused')
    // A healthy card has no reason line at all.
    expect(cardByName(wrapper, 'config').find('.overview__reason').exists()).toBe(false)
    wrapper.unmount()
  })

  it('names the unavailable figures at the top rather than blanking the page', async () => {
    const wrapper = await mountView()

    expect(wrapper.text()).toContain('Some figures are unavailable right now: disk')
    // The cards still render underneath the notice.
    expect(cardNames(wrapper)).toHaveLength(5)
    wrapper.unmount()
  })

  it('leaves a card unlinked while the service detail route does not exist', async () => {
    const wrapper = await mountView()
    expect(wrapper.find('[data-testid="service-card"]').element.tagName).toBe('ARTICLE')
    wrapper.unmount()
  })

  it('shows no alerts panel when nothing is firing', async () => {
    overviewWith({ alerts: [] })
    const wrapper = await mountView()
    expect(wrapper.find('[data-testid="overview-alerts"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('renders the critical alert first with badges, summary, service and the alert role', async () => {
    overviewWith({ alerts: CRITICAL_AND_WARNING })
    const wrapper = await mountView()

    const panel = wrapper.find('[data-testid="overview-alerts"]')
    expect(panel.exists()).toBe(true)
    expect(panel.attributes('role')).toBe('alert')
    expect(panel.text()).toContain('Firing alerts (2)')

    const rows = wrapper.findAll('[data-testid="overview-alert"]')
    expect(rows).toHaveLength(2)
    expect(rows[0].find('.overview__alert-badge').text()).toBe('critical')
    expect(rows[0].text()).toContain('session is down')
    expect(rows[0].text()).toContain('session')
    expect(rows[0].text()).toContain('since')
    expect(rows[1].find('.overview__alert-badge').text()).toBe('warning')
    expect(rows[1].text()).toContain('Allocator game-server pool is empty')
    wrapper.unmount()
  })

  it('uses the status role when only a warning is firing', async () => {
    overviewWith({ alerts: [CRITICAL_AND_WARNING[1]] })
    const wrapper = await mountView()

    const panel = wrapper.find('[data-testid="overview-alerts"]')
    expect(panel.attributes('role')).toBe('status')
    wrapper.unmount()
  })

  it('names alerts in the degraded notice', async () => {
    overviewWith({ alerts: [], degraded: ['host.disk', 'alerts'] })
    const wrapper = await mountView()
    expect(wrapper.text()).toContain('Some figures are unavailable right now: disk, alerts')
    wrapper.unmount()
  })
})

describe('OverviewView: the redesigned page', () => {
  const MIXED = [
    {
      name: 'gateway_dev',
      up: true,
      ready: true,
      reason: '',
      rps: 0.2,
      error_ratio: 0,
      p95_ms: 5,
      version: '43885e6',
    },
    {
      name: 'auth',
      up: true,
      ready: true,
      reason: '',
      rps: 0.1,
      error_ratio: 0.02,
      p95_ms: 1500,
      version: '43885e6',
    },
    {
      name: 'config',
      up: true,
      ready: true,
      reason: '',
      rps: 0,
      error_ratio: 0,
      p95_ms: 0,
      version: 'local',
    },
    {
      name: 'patch',
      up: true,
      ready: false,
      reason: 'not probed yet',
      rps: null,
      error_ratio: null,
      p95_ms: null,
      version: 'local',
    },
    {
      name: 'admin-auth',
      up: true,
      ready: false,
      reason: 'not_ready: db',
      rps: 0.3,
      error_ratio: 0,
      p95_ms: 61,
      version: 'php',
    },
    {
      name: 'loki',
      up: true,
      ready: true,
      reason: '',
      rps: null,
      error_ratio: null,
      p95_ms: null,
      version: '',
    },
    {
      name: 'prometheus',
      up: true,
      ready: true,
      reason: '',
      rps: null,
      error_ratio: null,
      p95_ms: null,
      version: '',
    },
  ]

  it('summarises the four states in one line', async () => {
    overviewWith({ services: MIXED })
    const wrapper = await mountView()
    expect(wrapper.get('[data-testid="status-summary"]').text().replace(/\s+/g, ' ')).toBe(
      '5 healthy 1 degraded 0 down 1 not monitored',
    )
    wrapper.unmount()
  })

  it('shows a not-probed service as Not monitored, never as a warning', async () => {
    overviewWith({ services: MIXED })
    const wrapper = await mountView()
    const patch = cardByName(wrapper, 'patch')
    expect(patch.find('[aria-label="Not monitored"]').exists()).toBe(true)
    expect(patch.find('.status-icon--warn').exists()).toBe(false)
    expect(patch.text()).toContain('Metrics not collected')
    expect(cardByName(wrapper, 'admin-auth').find('.status-icon--warn').exists()).toBe(true)
    wrapper.unmount()
  })

  it('writes figures with units, and idle as words', async () => {
    overviewWith({ services: MIXED })
    const wrapper = await mountView()
    const gateway = cardByName(wrapper, 'gateway_dev').text()
    expect(gateway).toContain('0.2 req/s')
    expect(gateway).toContain('0 errors')
    expect(gateway).toContain('p95 5 ms')
    expect(cardByName(wrapper, 'auth').text()).toContain('2.0% errors')
    expect(cardByName(wrapper, 'auth').text()).toContain('p95 1.5 s')
    expect(cardByName(wrapper, 'config').text()).toContain('No traffic in last 5 min')
    expect(cardByName(wrapper, 'config').text()).not.toMatch(/—|rps/)
    wrapper.unmount()
  })

  it('folds the observability stack into one line that expands', async () => {
    overviewWith({ services: MIXED })
    const wrapper = await mountView()
    expect(cardNames(wrapper)).not.toContain('loki')
    const toggle = wrapper.get('[data-testid="observability-toggle"]')
    expect(toggle.text()).toContain('2 services · all running')
    expect(toggle.attributes('aria-expanded')).toBe('false')
    expect(wrapper.get('#overview-stack').attributes('style')).toContain('display: none')

    await toggle.trigger('click')
    expect(toggle.attributes('aria-expanded')).toBe('true')
    expect(wrapper.get('#overview-stack').attributes('style') ?? '').not.toContain('display: none')
    expect(wrapper.findAll('[data-testid="stack-card"]')).toHaveLength(2)
    wrapper.unmount()
  })

  it('puts players first and says "Not reported" for the metrics that do not exist', async () => {
    const wrapper = await mountView()
    const tiles = wrapper.findAll('.stat-tile')
    expect(tiles[0].text()).toContain('Online players')
    expect(tiles[0].text()).toContain('1284')
    expect(tiles[0].classes()).toContain('stat-tile--lg')
    expect(wrapper.get('[data-testid="tile-matches"]').text()).toContain('Not reported')
    expect(wrapper.get('[data-testid="tile-auth"]').text()).toContain('Not reported')
    // Never a made-up number in their place.
    expect(wrapper.get('[data-testid="tile-matches"]').text()).not.toMatch(/\d/)
    wrapper.unmount()
  })

  it('says Not reported for players too when the metric is absent', async () => {
    overviewWith({ online_players: null })
    const wrapper = await mountView()
    expect(wrapper.get('[data-testid="tile-players"]').text()).toContain('Not reported')
    wrapper.unmount()
  })

  it('says "No active alerts" in plain text when nothing is firing', async () => {
    overviewWith({ alerts: [] })
    const wrapper = await mountView()
    expect(wrapper.get('[data-testid="overview-no-alerts"]').text()).toBe('No active alerts')
    wrapper.unmount()
  })

  it('lists the last five audit entries and links to the audit log', async () => {
    const wrapper = await mountView()
    const items = wrapper.findAll('[data-testid="recent-activity"] li')
    expect(items.length).toBeGreaterThan(0)
    expect(items.length).toBeLessThanOrEqual(5)
    expect(wrapper.text()).toContain('View audit log')
    wrapper.unmount()
  })

  it('shows when the data was fetched as Updated hh:mm', async () => {
    const wrapper = await mountView()
    expect(wrapper.get('[data-testid="page-updated"]').text()).toMatch(/^Updated \d\d:\d\d$/)
    wrapper.unmount()
  })
})
