import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { http, HttpResponse } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'

import { resetClient } from '@/api/client'
import { activeToasts, clearToasts } from '@/composables/useToast'
import { server } from '@/mocks/server'
import { useSessionStore } from '@/stores/session'
import MaintenanceView from '@/views/liveops/MaintenanceView.vue'

// These screens ask for a typed confirmation on LIVE. There is no default environment any more
// (src/api/env.ts), so the tests say which one they are.
vi.mock('@/api/env', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/env')>()
  return { ...actual, envConfig: () => ({ ...actual.envConfig(), environment: 'live' }) }
})
// These screens ask for a typed confirmation on LIVE. There is no default environment any more// (src/api/env.ts), so the tests say which one they are.vi.mock('@/api/env', async (importOriginal) => {  const actual = await importOriginal<typeof import('@/api/env')>()  return { ...actual, envConfig: () => ({ ...actual.envConfig(), environment: 'live' }) }})

/**
 * The maintenance screen against the fixture API.
 *
 * What matters here is the contract with `ops`: the page reads the record, saves the
 * whole of it, and a viewer can neither save nor see a form that pretends to. The
 * fixture (`src/mocks/handlers.ts`) enforces the same validation the service does, so
 * a save the form lets through that the service would refuse fails here too.
 */

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: { template: '<button v-bind="$attrs"><slot /></button>' },
  IonModal: { props: ['isOpen'], template: '<div v-if="isOpen"><slot /></div>' },
}

const PATH = '/api/admin/ops/maintenance'

async function mountView(roles: string[]): Promise<{ wrapper: VueWrapper; router: Router }> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'

  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/maintenance', component: MaintenanceView },
      { path: '/:pathMatch(.*)*', component: { template: '<div />' } },
    ],
  })
  await router.push('/maintenance')
  await router.isReady()

  const wrapper = mount(MaintenanceView, {
    global: { plugins: [router, pinia], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return { wrapper, router }
}

function toasts(): string[] {
  return activeToasts().value.map((toast) => toast.message)
}

/** Past the 350ms preview debounce and the mock round trip. */
async function settle(): Promise<void> {
  await flushPromises()
  await new Promise((resolve) => setTimeout(resolve, 600))
  await flushPromises()
}

function saveButton(wrapper: VueWrapper) {
  return wrapper.get('[data-testid="maintenance-save"]')
}

beforeEach(() => {
  resetClient()
  clearToasts()
})

describe('the maintenance screen', () => {
  it('shows the state ops holds, and what players would see', async () => {
    const { wrapper } = await mountView(['live_ops'])

    expect(wrapper.text()).toContain('The game is open')
    expect(wrapper.text()).toContain('revision 812')
    expect(wrapper.get('[data-testid="maintenance-updated"]').text()).toContain('system')
    expect(
      (wrapper.get('[data-testid="maintenance-message"]').element as HTMLTextAreaElement).value,
    ).toBe('We are updating the game servers and will be back shortly.')
    // The player-facing preview is the record's title and message.
    expect(wrapper.get('[data-testid="maintenance-preview"]').text()).toContain(
      'We are updating the game servers and will be back shortly.',
    )
    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('is read-only for a viewer, and saves nothing', async () => {
    const { wrapper } = await mountView(['viewer'])

    expect(wrapper.text()).toContain('read-only for your role')
    expect(wrapper.find('[data-testid="apply-status"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="maintenance-save"]').exists()).toBe(false)
    expect(
      (wrapper.get('[data-testid="maintenance-message"]').element as HTMLTextAreaElement).disabled,
    ).toBe(true)
    expect(
      (wrapper.get('[data-testid="maintenance-mode"]').element as HTMLSelectElement).disabled,
    ).toBe(true)
    wrapper.unmount()
  })

  it('saves the message and reports the revision it got back', async () => {
    const bodies: unknown[] = []
    server.use(
      http.put(PATH, async ({ request }) => {
        const body = await request.json()
        bodies.push(body)
        return HttpResponse.json({
          maintenance: {
            revision: 813,
            mode: 'off',
            block_login: false,
            starts_at: null,
            ends_at: null,
            warn_lead_seconds: 0,
            exempt_classes: ['auth.refresh', 'patch.read'],
            notice_id: null,
            title: { en: 'Scheduled maintenance' },
            message: { en: 'Down for a fix.' },
            updated_by: 'liveops@example.com',
            updated_at: '2026-10-27T12:00:00Z',
          },
        })
      }),
    )

    const { wrapper } = await mountView(['live_ops'])
    // Nothing to save until something changes.
    expect(saveButton(wrapper).attributes('disabled')).toBeDefined()

    await wrapper.get('[data-testid="maintenance-message"]').setValue('Down for a fix.')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(bodies).toHaveLength(1)
    const body = bodies[0] as Record<string, unknown>
    expect(body.mode).toBe('off')
    // The console's locale is replaced and the record's other locale rides along:
    // a save must not delete text this screen never showed.
    expect(body.message).toEqual({
      en: 'Down for a fix.',
      ja: 'サーバー更新のため、しばらくご利用いただけません。',
    })
    // The service replaces the record, so every field is sent, including the ones
    // this page does not edit.
    expect(body.exempt_classes).toEqual(['auth.refresh', 'patch.read'])
    expect(body.title).toEqual({ en: 'Scheduled maintenance', ja: 'メンテナンスのお知らせ' })
    expect(body.starts_at).toBeNull()
    expect(body.block_login).toBe(false)
    expect(body.warn_lead_seconds).toBe(0)

    expect(wrapper.text()).toContain('revision 813')
    expect(toasts().join(' ')).toContain('revision 813')
    wrapper.unmount()
  })

  it('shows a save as pending with the enforcers behind, and nothing before any save', async () => {
    // Ops has moved to revision 900 and the gateway still holds 899.
    server.use(
      http.get('/api/admin/ops/status', () =>
        HttpResponse.json({
          snapshot: { revision: 900, built_at: '2026-10-27T12:00:00Z', age_seconds: 1 },
          maintenance: { mode: 'off', revision: 900, effective_mode: 'off', notice_id: null },
          update: [],
          snapshot_revision: 900,
          applied: false,
          applied_reason: 'enforcers_behind',
          expected_apply_seconds: 65,
          enforcers: [
            {
              role: 'gateway',
              instance: 'gw-1',
              held_revision: 899,
              last_seen: 't',
              age_seconds: 2,
            },
            {
              role: 'session',
              instance: 'sess-1',
              held_revision: 900,
              last_seen: 't',
              age_seconds: 1,
            },
          ],
        }),
      ),
    )
    server.use(
      http.put(PATH, async ({ request }) => {
        const body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json({
          maintenance: {
            revision: 900,
            mode: body.mode,
            block_login: body.block_login,
            starts_at: null,
            ends_at: null,
            warn_lead_seconds: 0,
            exempt_classes: [],
            notice_id: null,
            title: {},
            message: body.message,
            updated_by: 'liveops@example.com',
            updated_at: '2026-10-27T12:00:00Z',
          },
        })
      }),
    )
    const { wrapper } = await mountView(['live_ops'])
    expect(wrapper.find('[data-testid="apply-status"]').exists()).toBe(false)

    await wrapper.get('[data-testid="maintenance-message"]').setValue('Down for a fix.')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    const panel = wrapper.get('[data-testid="apply-status"]')
    expect(panel.attributes('data-phase')).toBe('pending')
    expect(panel.text()).toContain('Saved, pending')
    expect(panel.text()).toContain('about 65 s')
    expect(wrapper.get('[data-testid="apply-countdown"]').text()).toContain('to go')
    const rows = wrapper.get('[data-testid="apply-enforcers"]')
    expect(rows.text()).toContain('gw-1')
    expect(rows.text()).toContain('sess-1')
    expect(wrapper.get('[data-testid="apply-row-gateway-gw-1"]').text()).toContain('behind')
    expect(wrapper.get('[data-testid="apply-row-session-sess-1"]').text()).not.toContain('behind')
    wrapper.unmount()
  })

  it('says when an enforcer is ahead of ops, before any save', async () => {
    // The enforcers fetched revision 49 from a hand-written row; ops now serves 48, which
    // they refuse as older. The policy on the page is not the one in force.
    server.use(
      http.get('/api/admin/ops/status', () =>
        HttpResponse.json({
          snapshot: { revision: 48, built_at: '2026-10-27T12:00:00Z', age_seconds: 1 },
          maintenance: { mode: 'hard', revision: 48, effective_mode: 'hard', notice_id: null },
          update: [],
          snapshot_revision: 48,
          applied: false,
          applied_reason: 'enforcers_ahead',
          expected_apply_seconds: 65,
          enforcers: [
            {
              role: 'gateway',
              instance: 'gw-1',
              held_revision: 49,
              last_seen: 't',
              age_seconds: 2,
              ahead: true,
            },
            {
              role: 'session',
              instance: 'sess-1',
              held_revision: 48,
              last_seen: 't',
              age_seconds: 1,
              ahead: false,
            },
          ],
        }),
      ),
    )
    const { wrapper } = await mountView(['live_ops'])
    await flushPromises()

    const panel = wrapper.get('[data-testid="apply-status"]')
    expect(panel.attributes('data-phase')).toBe('idle')
    expect(wrapper.find('[data-testid="apply-timeout"]').exists()).toBe(false)
    const ahead = wrapper.get('[data-testid="apply-ahead"]')
    expect(ahead.text()).toContain('gateway (gw-1)')
    expect(ahead.text()).not.toContain('sess-1')
    expect(ahead.text()).toContain('refusing the')
    expect(wrapper.get('[data-testid="apply-row-gateway-gw-1"]').text()).toContain(
      'ahead of ops: refusing the current policy',
    )
    expect(wrapper.get('[data-testid="apply-row-session-sess-1"]').text()).not.toContain('ahead')
    wrapper.unmount()
  })

  it('asks before it closes the game, and saves when confirmed', async () => {
    let puts = 0
    server.use(
      http.put(PATH, async ({ request }) => {
        puts += 1
        const body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json({
          maintenance: {
            revision: 900,
            mode: body.mode,
            block_login: body.block_login,
            starts_at: null,
            ends_at: null,
            warn_lead_seconds: 0,
            exempt_classes: [],
            notice_id: null,
            title: {},
            message: body.message,
            updated_by: 'liveops@example.com',
            updated_at: '2026-10-27T12:00:00Z',
          },
        })
      }),
    )

    const { wrapper } = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('hard')
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Closed for an upgrade.')
    // Closing the game needs its preview first, so the save waits for it to land.
    await settle()
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    // A confirmation, not a save: closing the game blocks everyone at once.
    expect(puts).toBe(0)
    expect(wrapper.find('[data-testid="maintenance-confirm"]').exists()).toBe(true)

    // The deployment is LIVE by default, so the confirm button stays locked until
    // the word is typed: closing the game reaches every player.
    expect(wrapper.get('[data-testid="maintenance-confirm"]').attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="confirm-dialog-typed"]').setValue('live')
    await wrapper.get('[data-testid="maintenance-confirm"]').trigger('click')
    await flushPromises()
    expect(puts).toBe(1)
    expect(wrapper.text()).toContain('Maintenance is ON')
    expect(wrapper.text()).toContain('revision 900')
    wrapper.unmount()
  })

  it('refuses to save a gate that is on with no message', async () => {
    let puts = 0
    server.use(
      http.put(PATH, () => {
        puts += 1
        return HttpResponse.json({}, { status: 500 })
      }),
    )

    const { wrapper } = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('hard')
    await wrapper.get('[data-testid="maintenance-message"]').setValue('   ')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(wrapper.text()).toContain('Say something: players see this while the game is closed.')
    expect(puts).toBe(0)
    expect(toasts().join(' ')).toContain('Fix the highlighted fields')
    wrapper.unmount()
  })

  it('shows only the refusal when ops refuses the read', async () => {
    server.use(
      http.get(PATH, () =>
        HttpResponse.json(
          {
            error: {
              code: 'insufficient_role',
              message: 'the maintenance gate needs live_ops to read',
              request_id: 'req_forbidden',
            },
          },
          { status: 403 },
        ),
      ),
    )

    const { wrapper } = await mountView(['viewer'])
    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('You do not have access to this')
    // The service's words, the record and any retry are all absent.
    expect(wrapper.text()).not.toContain('needs live_ops to read')
    expect(wrapper.text()).not.toContain('We are updating the game servers')
    expect(wrapper.find('[data-testid="maintenance-preview"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="apply-status"]').exists()).toBe(false)
    expect(wrapper.findAll('button').map((button) => button.text())).not.toContain('Try again')
    wrapper.unmount()
  })

  it('turns a refused save into the same refusal, not a form that keeps offering', async () => {
    server.use(
      http.put(PATH, () =>
        HttpResponse.json(
          {
            error: { code: 'insufficient_role', message: 'not for your role', request_id: 'req_9' },
          },
          { status: 403 },
        ),
      ),
    )

    const { wrapper } = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Down for a fix.')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('not for your role')
    wrapper.unmount()
  })

  it('offers a retry when the read fails for any other reason', async () => {
    server.use(
      http.get(PATH, () =>
        HttpResponse.json(
          { error: { code: 'internal', message: 'postgres is down', request_id: 'req_500' } },
          { status: 500 },
        ),
      ),
    )

    const { wrapper } = await mountView(['live_ops'])
    expect(wrapper.text()).toContain('That did not work.')
    expect(wrapper.text()).toContain('postgres is down')

    // The retry goes through the fixture's own handler again, once this one is gone.
    server.resetHandlers()
    const retry = wrapper.findAll('button').find((button) => button.text() === 'Try again')
    await retry?.trigger('click')
    await flushPromises()
    await flushPromises()

    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="maintenance-message"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('keeps the other locales the record holds when it saves', async () => {
    const bodies: Record<string, unknown>[] = []
    server.use(
      http.put(PATH, async ({ request }) => {
        const body = (await request.json()) as Record<string, unknown>
        bodies.push(body)
        return HttpResponse.json({
          maintenance: {
            revision: 813,
            mode: body.mode,
            block_login: body.block_login,
            starts_at: null,
            ends_at: null,
            warn_lead_seconds: 0,
            exempt_classes: [],
            notice_id: null,
            title: body.title,
            message: body.message,
            updated_by: 'liveops@example.com',
            updated_at: '2026-10-27T12:00:00Z',
          },
        })
      }),
    )
    // The fixture seeds a `ja` message the form does not show, so a save that rebuilt
    // the record from the form alone would drop it.
    const { wrapper } = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Down for a fix.')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(bodies).toHaveLength(1)
    expect(bodies[0].message).toEqual({
      en: 'Down for a fix.',
      ja: 'サーバー更新のため、しばらくご利用いただけません。',
    })
    wrapper.unmount()
  })
})
