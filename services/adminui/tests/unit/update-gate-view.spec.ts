import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { http, HttpResponse } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'

import { resetClient } from '@/api/client'
import { activeToasts, clearToasts } from '@/composables/useToast'
import { server } from '@/mocks/server'
import {
  answerConfirmation,
  installMutationGate,
  resetMutationGate,
  waitingConfirmation,
} from '@/shell/mutationGate'
import { useEnvironmentStore } from '@/stores/environment'
import { useSessionStore } from '@/stores/session'
import UpdateGateView from '@/views/liveops/UpdateGateView.vue'

// These screens ask for a typed confirmation on LIVE. There is no default environment any more
// (src/api/env.ts), so the tests say which one they are.
vi.mock('@/api/env', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/env')>()
  return { ...actual, envConfig: () => ({ ...actual.envConfig(), environment: 'live' }) }
})
// These screens ask for a typed confirmation on LIVE. There is no default environment any more// (src/api/env.ts), so the tests say which one they are.vi.mock('@/api/env', async (importOriginal) => {  const actual = await importOriginal<typeof import('@/api/env')>()  return { ...actual, envConfig: () => ({ ...actual.envConfig(), environment: 'live' }) }})

/**
 * The update gate screen against the fixture API.
 *
 * What matters here is the contract with `ops`: the page reads the document and the
 * release each channel is serving, edits a copy of the list, and saves all of it. The
 * fixture (`src/mocks/handlers.ts`) enforces the same validation the service does, so a
 * save the form lets through that the service would refuse fails here too.
 *
 * The dialog's submit is triggered on the form rather than by clicking its button: the
 * button is a stub in these tests, and a stub click does not dispatch the submit event a
 * browser would (the same reason `maintenance-view.spec.ts` submits its form directly).
 *
 * The three cases worth naming: a viewer can neither save nor see controls that pretend
 * they can; a save that would start refusing players asks first; and a 403 shows the
 * refusal and nothing else — not the releases behind it, not the service's words.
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

const PATH = '/api/admin/ops/update-gate'

async function mountView(roles: string[]): Promise<{ wrapper: VueWrapper; router: Router }> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'

  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/liveops/update', component: UpdateGateView },
      { path: '/:pathMatch(.*)*', component: { template: '<div />' } },
    ],
  })
  await router.push('/liveops/update')
  await router.isReady()

  const wrapper = mount(UpdateGateView, {
    global: { plugins: [router, pinia], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return { wrapper, router }
}

function toasts(): string[] {
  return activeToasts().value.map((toast) => toast.message)
}

/** A document the page can adopt after a save, with the gates the body carried. */
function documentFrom(body: Record<string, unknown>, revision: number): Record<string, unknown> {
  return {
    update_gate: {
      revision,
      gates: body.gates,
      updated_by: 'liveops@example.com',
      updated_at: '2026-10-27T12:00:00Z',
    },
    cache: [],
  }
}

beforeEach(() => {
  resetClient()
  clearToasts()
})

describe('the update gate screen', () => {
  it('shows the gates and the release each channel is serving', async () => {
    const { wrapper } = await mountView(['live_ops'])

    expect(wrapper.text()).toContain('revision 233')
    expect(wrapper.text()).toContain('2 gates')
    // The seeded document enforces one gate and only tells on the other.
    expect(wrapper.text()).toContain('1 enforced')
    expect(wrapper.text()).toContain('android')
    expect(wrapper.text()).toContain('ios')
    expect(wrapper.text()).toContain('1.4.0')
    expect(wrapper.get('[data-testid="gate-updated"]').text()).toContain('system')

    // The reconciler's cache: the release id and minimum the page does not edit.
    const live = wrapper.get('[data-testid="gate-cache-live"]').text()
    expect(live).toContain('118')
    expect(live).toContain('1.4.0')

    // The player-facing preview is the enforced gate's message.
    expect(wrapper.get('[data-testid="gate-preview"]').text()).toContain(
      'Please update to keep playing online.',
    )
    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('is read-only for a viewer, and saves nothing', async () => {
    const { wrapper } = await mountView(['viewer'])

    expect(wrapper.text()).toContain('read-only for your role')
    expect(wrapper.find('[data-testid="gate-save"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="apply-status"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="gate-add"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="gate-edit-live-ios"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="gate-remove-live-ios"]').exists()).toBe(false)
    // The gates themselves are still readable: a viewer may see the policy.
    expect(wrapper.text()).toContain('1.3.9')
    wrapper.unmount()
  })

  it('adds a gate and saves the whole list, revisions and all', async () => {
    const bodies: Record<string, unknown>[] = []
    server.use(
      http.put(PATH, async ({ request }) => {
        const body = (await request.json()) as Record<string, unknown>
        bodies.push(body)
        return HttpResponse.json(documentFrom(body, 234))
      }),
    )

    const { wrapper } = await mountView(['live_ops'])
    // Nothing to save until something changes.
    expect(wrapper.get('[data-testid="gate-save"]').attributes('disabled')).toBeDefined()

    await wrapper.get('[data-testid="gate-add"]').trigger('click')
    await wrapper.get('[data-testid="gate-channel"]').setValue('staging')
    await wrapper.get('[data-testid="gate-platform"]').setValue('windows')
    await wrapper.get('[data-testid="gate-min-version"]').setValue('1.5.0')
    await wrapper.get('[data-testid="gate-message"]').setValue('Please update from the store.')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    // The dialog closed and the row is in the list, but nothing has been sent.
    expect(bodies).toHaveLength(0)
    expect(wrapper.text()).toContain('windows')
    expect(wrapper.text()).toContain('3 gates')

    await wrapper.get('[data-testid="gate-reason"]').setValue('raising the floor for staging')
    await wrapper.get('[data-testid="gate-save"]').trigger('click')
    await flushPromises()

    expect(bodies).toHaveLength(1)
    const body = bodies[0] as { gates: Record<string, unknown>[]; reason?: string }
    expect(body.reason).toBe('raising the floor for staging')
    expect(body.gates).toHaveLength(3)
    const added = body.gates.find((gate) => gate.platform === 'windows') as Record<string, unknown>
    expect(added).toEqual({
      channel: 'staging',
      platform: 'windows',
      min_version: '1.5.0',
      store_url: null,
      message: { en: 'Please update from the store.' },
      enforce: false,
    })

    expect(wrapper.text()).toContain('revision 234')
    expect(toasts().join(' ')).toContain('revision 234')
    wrapper.unmount()
  })

  it('refuses a gate the service would refuse, before it sends anything', async () => {
    let puts = 0
    server.use(
      http.put(PATH, () => {
        puts += 1
        return HttpResponse.json({}, { status: 500 })
      }),
    )

    const { wrapper } = await mountView(['live_ops'])
    await wrapper.get('[data-testid="gate-add"]').trigger('click')
    await wrapper.get('[data-testid="gate-platform"]').setValue('Android Tablet')
    await wrapper.get('[data-testid="gate-min-version"]').setValue('1.4')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    // Both problems are shown at once, and the list is untouched.
    expect(wrapper.text()).toContain('Lower case letters')
    expect(wrapper.text()).toContain('Three numbers separated by dots')
    expect(wrapper.text()).toContain('2 gates')

    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(puts).toBe(0)
    wrapper.unmount()
  })

  it('asks before it starts refusing old clients', async () => {
    let puts = 0
    server.use(
      http.put(PATH, async ({ request }) => {
        puts += 1
        const body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json(documentFrom(body, 240))
      }),
    )

    const { wrapper } = await mountView(['live_ops'])
    // The seeded ios gate only tells. Turning enforcement on is a live change to a
    // player, so it asks first.
    await wrapper.get('[data-testid="gate-edit-live-ios"]').trigger('click')
    await wrapper.get('[data-testid="gate-enforce"]').setValue('yes')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    await wrapper.get('[data-testid="gate-save"]').trigger('click')
    await flushPromises()
    expect(puts).toBe(0)
    expect(wrapper.get('[data-testid="gate-confirm-list"]').text()).toContain('live/ios')
    expect(wrapper.get('[data-testid="gate-confirm-list"]').text()).toContain('1.3.9')

    // LIVE by default: the confirmation needs the word typed before it unlocks.
    expect(wrapper.get('[data-testid="gate-confirm"]').attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="confirm-dialog-typed"]').setValue('live')
    await wrapper.get('[data-testid="gate-confirm"]').trigger('click')
    await flushPromises()
    expect(puts).toBe(1)
    expect(toasts().join(' ')).toContain('2 gates refuse')
    wrapper.unmount()
  })

  it('follows a save to the enforcers, and shows nothing before one', async () => {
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
        return HttpResponse.json(documentFrom(body, 234))
      }),
    )
    const { wrapper } = await mountView(['live_ops'])
    expect(wrapper.find('[data-testid="apply-status"]').exists()).toBe(false)

    await wrapper.get('[data-testid="gate-add"]').trigger('click')
    await wrapper.get('[data-testid="gate-channel"]').setValue('staging')
    await wrapper.get('[data-testid="gate-platform"]').setValue('windows')
    await wrapper.get('[data-testid="gate-min-version"]').setValue('1.5.0')
    await wrapper.get('[data-testid="gate-message"]').setValue('Please update from the store.')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    await wrapper.get('[data-testid="gate-save"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="apply-status"]').attributes('data-phase')).toBe('pending')
    expect(wrapper.get('[data-testid="apply-status"]').text()).toContain('Saved, pending')
    wrapper.unmount()
  })

  it('keeps the locales the page does not show when it saves', async () => {
    const bodies: { gates: Record<string, unknown>[] }[] = []
    server.use(
      http.put(PATH, async ({ request }) => {
        const body = (await request.json()) as { gates: Record<string, unknown>[] }
        bodies.push(body)
        return HttpResponse.json(documentFrom(body as unknown as Record<string, unknown>, 241))
      }),
    )

    // The fixture seeds a `ja` message the form does not show on the android gate, so a
    // save that rebuilt the list from the form alone would drop it.
    const { wrapper } = await mountView(['live_ops'])
    await wrapper.get('[data-testid="gate-reason"]').setValue('checking the locales sail through')
    await wrapper.get('[data-testid="gate-save"]').trigger('click')
    await flushPromises()

    expect(bodies).toHaveLength(1)
    const android = bodies[0].gates.find((gate) => gate.platform === 'android') as Record<
      string,
      unknown
    >
    expect(android.message).toEqual({
      en: 'Please update to keep playing online.',
      ja: 'オンラインプレイには更新が必要です。',
    })
    wrapper.unmount()
  })

  it('drops a removed gate from the save, and puts it back when the edit is discarded', async () => {
    const bodies: { gates: Record<string, unknown>[] }[] = []
    server.use(
      http.put(PATH, async ({ request }) => {
        const body = (await request.json()) as { gates: Record<string, unknown>[] }
        bodies.push(body)
        return HttpResponse.json(documentFrom(body as unknown as Record<string, unknown>, 242))
      }),
    )

    const { wrapper } = await mountView(['live_ops'])
    expect(wrapper.text()).toContain('1.3.9')

    await wrapper.get('[data-testid="gate-remove-live-ios"]').trigger('click')
    await flushPromises()
    expect(wrapper.text()).not.toContain('1.3.9')

    await wrapper.get('[data-testid="gate-discard"]').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('1.3.9')
    expect(bodies).toHaveLength(0)

    // Removing it for real sends the list without it: a save replaces the document, so
    // an absent gate is a gate that is gone.
    await wrapper.get('[data-testid="gate-remove-live-ios"]').trigger('click')
    await wrapper.get('[data-testid="gate-save"]').trigger('click')
    await flushPromises()

    expect(bodies).toHaveLength(1)
    expect(bodies[0].gates.map((gate) => gate.platform)).toEqual(['android'])
    wrapper.unmount()
  })

  it('shows only the refusal when ops refuses the read', async () => {
    server.use(
      http.get(PATH, () =>
        HttpResponse.json(
          {
            error: {
              code: 'insufficient_role',
              message: 'the update gate needs live_ops to read',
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
    // The service's words, the document and the cache are all absent, and so is a retry.
    expect(wrapper.text()).not.toContain('needs live_ops to read')
    expect(wrapper.text()).not.toContain('1.4.0')
    expect(wrapper.find('[data-testid="gate-preview"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="gate-cache-live"]').exists()).toBe(false)
    expect(wrapper.findAll('button').map((button) => button.text())).not.toContain('Try again')
    wrapper.unmount()
  })

  it('turns a refused save into the same refusal, not a list that keeps offering', async () => {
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
    await wrapper.get('[data-testid="gate-reason"]').setValue('trying')
    await wrapper.get('[data-testid="gate-save"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('not for your role')
    wrapper.unmount()
  })

  it('says so when the document is empty, and offers the way forward to a live_ops', async () => {
    server.use(
      http.get(PATH, () =>
        HttpResponse.json({
          update_gate: {
            revision: 3,
            gates: [],
            updated_by: 'system',
            updated_at: '2026-10-26T09:00:00Z',
          },
          cache: [],
        }),
      ),
    )

    const { wrapper } = await mountView(['live_ops'])
    expect(wrapper.text()).toContain('No update gates yet')
    expect(wrapper.find('[data-testid="gate-add-first"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('No release is cached yet')
    wrapper.unmount()
  })
})

describe('saving on production', () => {
  it('asks for the environment word before a save that blocks nobody', async () => {
    const bodies: Record<string, unknown>[] = []
    server.use(
      http.put(PATH, async ({ request }) => {
        const body = (await request.json()) as Record<string, unknown>
        bodies.push(body)
        return HttpResponse.json(documentFrom(body, 235))
      }),
    )
    const { wrapper } = await mountView(['live_ops'])
    const env = useEnvironmentStore()
    env.choose(null)
    env.reported = { name: env.name, kind: 'production', label: 'Production' }
    env.verification = 'ok'
    resetMutationGate()
    installMutationGate()
    try {
      await wrapper.get('[data-testid="gate-add"]').trigger('click')
      await wrapper.get('[data-testid="gate-channel"]').setValue('staging')
      await wrapper.get('[data-testid="gate-platform"]').setValue('windows')
      await wrapper.get('[data-testid="gate-min-version"]').setValue('1.5.0')
      await wrapper.get('[data-testid="gate-message"]').setValue('Please update.')
      await wrapper.get('form').trigger('submit')
      await flushPromises()
      await wrapper.get('[data-testid="gate-save"]').trigger('click')
      await flushPromises()
      // A gate that does not enforce opens no dialog of its own, so the mutation gate must ask.
      expect(bodies).toHaveLength(0)
      expect(waitingConfirmation().value).not.toBeNull()
      answerConfirmation(true)
      await flushPromises()
      expect(bodies).toHaveLength(1)
    } finally {
      resetMutationGate()
    }
    wrapper.unmount()
  })
})
