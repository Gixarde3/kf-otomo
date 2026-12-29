import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { http, HttpResponse } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createMemoryHistory, createRouter } from 'vue-router'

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
 * The maintenance screen's window tools against the fixture API: the exemption picker
 * fed by the route-class registry, the zone-aware schedule, the per-class preview, and
 * what a save sends and shows afterwards.
 *
 * The fixture's rules (`src/mocks/opsgate.ts`) are an independent copy of the service's,
 * so a preview here is not the page agreeing with itself.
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

const OPS = '/api/admin/ops'

async function mountView(roles: string[]): Promise<VueWrapper> {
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
  await settle()
  return wrapper
}

/** Past the 350ms preview debounce and the mock round trip. */
async function settle(): Promise<void> {
  await flushPromises()
  await new Promise((resolve) => setTimeout(resolve, 600))
  await flushPromises()
}

function toasts(): string[] {
  return activeToasts().value.map((toast) => toast.message)
}

/** A record the page can adopt after a save. */
function saved(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    maintenance: {
      revision: 813,
      mode: 'hard',
      block_login: false,
      starts_at: null,
      ends_at: null,
      warn_lead_seconds: 0,
      exempt_classes: ['auth.refresh', 'patch.read'],
      notice_id: 'ntc_20261104_abc123',
      title: { en: 'Scheduled maintenance' },
      message: { en: 'Closed for an upgrade.' },
      updated_by: 'liveops@example.com',
      updated_at: '2026-11-04T12:00:00Z',
      ...overrides,
    },
  }
}

function outcome(wrapper: VueWrapper, name: string): string {
  return (
    wrapper.get(`[data-testid="outcome-${name}"] [data-decision]`).attributes('data-decision') ?? ''
  )
}

beforeEach(() => {
  resetClient()
  clearToasts()
})

describe('the exemption picker', () => {
  it('offers the registry classes a window can block, and lists the rest as always open', async () => {
    const wrapper = await mountView(['live_ops'])

    expect(wrapper.find('[data-testid="class-session.boot"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="class-match.start"]').exists()).toBe(true)
    // Never gated, so there is nothing to tick: they live under "Always open".
    expect(wrapper.find('[data-testid="class-patch.read"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="class-admin.read"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('Always open')
    wrapper.unmount()
  })

  it('keeps a write class locked for live_ops, with the reason, and open for an admin', async () => {
    const liveOps = await mountView(['live_ops'])
    const locked = liveOps.get('[data-testid="class-session.write"]').element as HTMLInputElement
    expect(locked.disabled).toBe(true)
    expect(liveOps.get('[data-testid="class-session.write-locked"]').text()).toContain('admin role')
    // A read class is not locked.
    expect(
      (liveOps.get('[data-testid="class-session.read"]').element as HTMLInputElement).disabled,
    ).toBe(false)
    liveOps.unmount()

    const admin = await mountView(['admin'])
    expect(
      (admin.get('[data-testid="class-session.write"]').element as HTMLInputElement).disabled,
    ).toBe(false)
    admin.unmount()
  })

  it('says so when the registry cannot be read, and still lets the rest be saved', async () => {
    server.use(http.get(`${OPS}/classes`, () => HttpResponse.json({}, { status: 503 })))
    const wrapper = await mountView(['live_ops'])

    expect(wrapper.find('[data-testid="maintenance-classes-failed"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="class-picker"]').exists()).toBe(false)
    // The record still loaded and can be edited.
    expect(wrapper.find('[data-testid="maintenance-message"]').exists()).toBe(true)
    wrapper.unmount()
  })
})

describe('the schedule', () => {
  it('shows the UTC instant that will be saved, and keeps it when the zone changes', async () => {
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-zone"]').setValue('Asia/Singapore')
    await wrapper.get('[data-testid="maintenance-starts"]').setValue('2099-01-02T10:00')
    await wrapper.get('[data-testid="maintenance-ends"]').setValue('2099-01-02T11:00')

    expect(wrapper.get('[data-testid="maintenance-utc"]').text()).toContain('2099-01-02 02:00 UTC')
    expect(wrapper.get('[data-testid="maintenance-utc"]').text()).toContain('2099-01-02 03:00 UTC')

    await wrapper.get('[data-testid="maintenance-zone"]').setValue('UTC')
    // The same instants, now written in UTC: the window did not move.
    expect(
      (wrapper.get('[data-testid="maintenance-starts"]').element as HTMLInputElement).value,
    ).toBe('2099-01-02T02:00')
    expect(wrapper.get('[data-testid="maintenance-utc"]').text()).toContain('2099-01-02 02:00 UTC')
    wrapper.unmount()
  })

  it('refuses an end before the start, and a window past a day, under the field', async () => {
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('hard')
    await wrapper.get('[data-testid="maintenance-zone"]').setValue('UTC')
    await wrapper.get('[data-testid="maintenance-starts"]').setValue('2099-01-02T10:00')
    await wrapper.get('[data-testid="maintenance-ends"]').setValue('2099-01-02T09:00')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(wrapper.text()).toContain('It must end after it starts.')

    await wrapper.get('[data-testid="maintenance-ends"]').setValue('2099-01-04T10:00')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(wrapper.text()).toContain('at most 24 hours')
    wrapper.unmount()
  })
})

describe('the preview', () => {
  it('shows each class allowed or denied under the window, from the service', async () => {
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('hard')
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Closed for an upgrade.')
    await wrapper.get('[data-testid="class-session.read"]').setValue(true)
    await settle()

    expect(wrapper.get('[data-testid="maintenance-preview-mode"]').text()).toContain('blocked')
    expect(outcome(wrapper, 'session.boot')).toBe('block')
    expect(outcome(wrapper, 'match.start')).toBe('block')
    // Ticked, so it stays open, with a warning.
    expect(outcome(wrapper, 'session.read')).toBe('warn')
    // Never gated.
    expect(outcome(wrapper, 'patch.read')).toBe('allow')
    expect(outcome(wrapper, 'auth.refresh')).toBe('allow')
    wrapper.unmount()
  })

  it('shows the login behaviour, which follows block_login and not the exemptions', async () => {
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('hard')
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Closed.')
    await settle()
    expect(wrapper.get('[data-testid="maintenance-preview-login"]').text()).toContain('still work')
    expect(outcome(wrapper, 'auth.login')).toBe('allow')

    await wrapper.get('[data-testid="maintenance-block-login"]').setValue('yes')
    await settle()
    expect(wrapper.get('[data-testid="maintenance-preview-login"]').text()).toContain('refused')
    expect(outcome(wrapper, 'auth.login')).toBe('block')
    wrapper.unmount()
  })

  it('previews a scheduled window at the moment chosen, not only now', async () => {
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('hard')
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Closed.')
    await wrapper.get('[data-testid="maintenance-zone"]').setValue('UTC')
    await wrapper.get('[data-testid="maintenance-starts"]').setValue('2099-01-02T10:00')
    await wrapper.get('[data-testid="maintenance-ends"]').setValue('2099-01-02T11:00')
    await settle()

    // Far in the future, so right now the game is open and nothing is denied.
    expect(wrapper.get('[data-testid="maintenance-preview-mode"]').text()).toContain('open')
    expect(outcome(wrapper, 'session.boot')).toBe('allow')
    expect(wrapper.find('[data-testid="maintenance-preview-unseen"]').exists()).toBe(true)

    await wrapper.get('[data-testid="maintenance-moment"]').setValue('start')
    await settle()
    expect(wrapper.get('[data-testid="maintenance-preview-mode"]').text()).toContain('blocked')
    expect(outcome(wrapper, 'session.boot')).toBe('block')

    await wrapper.get('[data-testid="maintenance-moment"]').setValue('end')
    await settle()
    expect(wrapper.get('[data-testid="maintenance-preview-mode"]').text()).toContain('open')
    wrapper.unmount()
  })

  it('does not draw a preview for an invalid form, and says why', async () => {
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('hard')
    await wrapper.get('[data-testid="maintenance-message"]').setValue('')
    await settle()

    expect(wrapper.find('[data-testid="maintenance-preview-idle"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="maintenance-classes"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('saving', () => {
  it('sends the revision it read and the preview that was shown when the save closes more', async () => {
    let headers: Headers | null = null
    let body: Record<string, unknown> = {}
    server.use(
      http.put(`${OPS}/maintenance`, async ({ request }) => {
        headers = request.headers
        body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json(saved())
      }),
    )
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('hard')
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Closed for an upgrade.')
    await settle()
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    await wrapper.get('[data-testid="confirm-dialog-typed"]').setValue('live')
    await wrapper.get('[data-testid="maintenance-confirm"]').trigger('click')
    await flushPromises()

    expect(headers).not.toBeNull()
    expect((headers as unknown as Headers).get('If-Match')).toBe('"812"')
    expect(body.preview_id).toMatch(/^sha256:/)
    wrapper.unmount()
  })

  it('waits for the preview before a save that closes more, and says it is waiting', async () => {
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('hard')
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Closed for an upgrade.')

    // Straight away, before the preview has landed.
    expect(wrapper.get('[data-testid="maintenance-save-hint"]').text()).toContain('preview')
    expect(wrapper.get('[data-testid="maintenance-save"]').attributes('disabled')).toBeDefined()

    await settle()
    expect(wrapper.find('[data-testid="maintenance-save-hint"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="maintenance-save"]').attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('does not hold up a save that opens the game, which needs no preview', async () => {
    server.use(
      http.get(`${OPS}/maintenance`, () =>
        HttpResponse.json(saved({ mode: 'hard', revision: 900 })),
      ),
    )
    let body: Record<string, unknown> = {}
    server.use(
      http.put(`${OPS}/maintenance`, async ({ request }) => {
        body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json(saved({ mode: 'off', revision: 901 }))
      }),
    )
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('off')
    // No wait: loosening is never slowed by a preview.
    expect(wrapper.get('[data-testid="maintenance-save"]').attributes('disabled')).toBeUndefined()
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(body.mode).toBe('off')
    expect(body.preview_id).toBeUndefined()
    wrapper.unmount()
  })

  it('shows when it takes effect and the audit entry the save wrote', async () => {
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('warning')
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Heads up.')
    await wrapper.get('[data-testid="maintenance-reason"]').setValue('Patch rehearsal')
    await settle()
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    await settle()

    const savedPanel = wrapper.get('[data-testid="maintenance-saved"]').text()
    expect(savedPanel).toContain('Players are warned')
    // The newest audit entry is the one this save wrote, marked and carrying the note.
    const entries = wrapper.findAll('[data-testid^="audit-"]')
    expect(entries[0].text()).toContain('just saved')
    expect(entries[0].text()).toContain('Patch rehearsal')
    wrapper.unmount()
  })

  it('words when a scheduled window takes effect in the zone it was typed in, not in UTC', async () => {
    // Stubbed, not saved through the fixture: a real save would leave the shared fixture
    // record closed and change what every later test starts from.
    server.use(
      http.put(`${OPS}/maintenance`, () =>
        HttpResponse.json(
          saved({
            mode: 'hard',
            revision: 950,
            starts_at: '2099-01-02T02:00:00Z',
            ends_at: '2099-01-02T04:00:00Z',
          }),
        ),
      ),
      http.get(`${OPS}/status`, () =>
        HttpResponse.json({
          snapshot: { revision: 950, built_at: '2026-11-05T00:00:00Z', age_seconds: 1 },
          maintenance: {
            mode: 'hard',
            revision: 950,
            effective_mode: 'off',
            effective_until: '2099-01-02T02:00:00Z',
            notice_id: 'ntc_20261105_abc123',
          },
          update: [],
        }),
      ),
    )
    const wrapper = await mountView(['admin'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('hard')
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Closed for an upgrade.')
    await wrapper.get('[data-testid="maintenance-zone"]').setValue('Asia/Singapore')
    await wrapper.get('[data-testid="maintenance-starts"]').setValue('2099-01-02T10:00')
    await wrapper.get('[data-testid="maintenance-ends"]').setValue('2099-01-02T12:00')
    await settle()
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    await wrapper.get('[data-testid="confirm-dialog-typed"]').setValue('live')
    await wrapper.get('[data-testid="maintenance-confirm"]').trigger('click')
    await flushPromises()
    await settle()

    const savedText = wrapper.get('[data-testid="maintenance-saved"]').text()
    // Saved far in the future, so right now the enforcers apply "off", and the line says when
    // that changes, in Singapore time like the lines above it: no UTC, no seconds.
    expect(savedText).toContain('It changes at 2099-01-02 10:00 Asia/Singapore')
    expect(savedText).not.toContain('UTC.')
    wrapper.unmount()
  })

  it('shows the notice id the service gave the window', async () => {
    server.use(http.get(`${OPS}/maintenance`, () => HttpResponse.json(saved())))
    const wrapper = await mountView(['viewer'])
    expect(wrapper.get('[data-testid="maintenance-notice-id"]').text()).toContain(
      'ntc_20261104_abc123',
    )
    wrapper.unmount()
  })

  it('treats a moved record as a banner with a reload, not a silent overwrite', async () => {
    server.use(
      http.put(`${OPS}/maintenance`, () =>
        HttpResponse.json(
          {
            error: {
              code: 'stale_revision',
              message: 'maintenance has moved to revision 813; reload it and try again',
              request_id: 'req_stale',
              details: { current_revision: 813 },
            },
          },
          { status: 409 },
        ),
      ),
    )
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Down for a fix.')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(wrapper.find('[data-testid="maintenance-stale"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="maintenance-reload"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="maintenance-save"]').attributes('disabled')).toBeDefined()
    expect(toasts().join(' ')).toContain('saved the maintenance record first')
    wrapper.unmount()
  })

  it('says why when the service refuses a write class to a role that may not exempt it', async () => {
    server.use(
      http.put(`${OPS}/maintenance`, () =>
        HttpResponse.json(
          {
            error: {
              code: 'forbidden',
              message: 'exempting a write class needs the admin key',
              request_id: 'req_403',
              details: { field: 'exempt_classes' },
            },
          },
          { status: 403 },
        ),
      ),
    )
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Down for a fix.')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    // A refusal about one field is not a refusal of the whole page.
    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(false)
    expect(toasts().join(' ')).toContain('needs the admin role')
    wrapper.unmount()
  })

  it('lets an admin save a write class as exempt, and carries it in the body', async () => {
    let body: Record<string, unknown> = {}
    server.use(
      http.put(`${OPS}/maintenance`, async ({ request }) => {
        body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json(saved())
      }),
    )
    const wrapper = await mountView(['admin'])
    await wrapper.get('[data-testid="maintenance-mode"]').setValue('hard')
    await wrapper.get('[data-testid="maintenance-message"]').setValue('Closed.')
    await wrapper.get('[data-testid="class-session.write"]').setValue(true)
    await settle()
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    await wrapper.get('[data-testid="confirm-dialog-typed"]').setValue('live')
    await wrapper.get('[data-testid="maintenance-confirm"]').trigger('click')
    await flushPromises()

    expect(body.exempt_classes).toContain('session.write')
    wrapper.unmount()
  })
})
