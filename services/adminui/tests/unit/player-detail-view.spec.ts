import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { http, HttpResponse } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'

import { resetClient } from '@/api/client'
import { regrantPurchase } from '@/api/economy'
import { activeToasts, clearToasts } from '@/composables/useToast'
import { resetPlayersEconomyMock } from '@/mocks/playersEconomy'
import { server } from '@/mocks/server'
import { useSessionStore } from '@/stores/session'
import PlayerDetailView from '@/views/players/PlayerDetailView.vue'

/**
 * The player page: its tabs, the Grant control's role gate, and the grant itself.
 *
 * The dialog's environment is the one thing mocked, because LIVE adds the type-to-confirm
 * gate and the default environment in a unit test is `live`.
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
const REN = '0a7e0000-0000-4000-8000-000000000002'

async function mountView(
  roles: string[],
  path = `/players/${MIKA}`,
): Promise<{ wrapper: VueWrapper; router: Router }> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'

  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/players/:id', component: PlayerDetailView },
      { path: '/:pathMatch(.*)*', component: { template: '<div />' } },
    ],
  })
  await router.push(path)
  await router.isReady()
  const wrapper = mount(PlayerDetailView, {
    global: { plugins: [router, pinia], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return { wrapper, router }
}

async function openTab(wrapper: VueWrapper, id: string): Promise<void> {
  await wrapper.get(`[data-testid="player-tab-${id}"]`).trigger('click')
  await flushPromises()
  await flushPromises()
}

beforeEach(() => {
  resetClient()
  clearToasts()
  resetPlayersEconomyMock()
  env.environment = 'dev'
})

describe('the player page', () => {
  it('shows the profile first: name#tag, id, presence, party', async () => {
    const { wrapper } = await mountView(['viewer'])
    expect(wrapper.get('h1').text()).toBe('Mika#0042')
    const panel = wrapper.get('[data-testid="panel-profile"]')
    expect(panel.text()).toContain(MIKA)
    expect(panel.text()).toContain('In game')
    expect(panel.text()).toContain('Tobias#0051')
    // Session start has no source yet, and the page says so rather than leaving a blank.
    expect(panel.text()).toContain('Not reported')
    expect(wrapper.find('[data-testid="profile-unavailable"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows created, rename time and ext from the detail', async () => {
    const { wrapper } = await mountView(['viewer'])
    expect(wrapper.get('[data-testid="profile-created"]').attributes('datetime')).toMatch(
      /^2026-09-/,
    )
    expect(wrapper.get('[data-testid="profile-name-changed"]').attributes('datetime')).toBe(
      '2026-10-02T09:30:00Z',
    )
    const ext = JSON.parse(wrapper.get('[data-testid="profile-ext"]').text()) as unknown
    expect(ext).toEqual({ level: 12, title: 'Tail Wagger' })
    wrapper.unmount()
  })

  it('says a never-renamed player with no ext has neither', async () => {
    const { wrapper } = await mountView(['viewer'], `/players/${REN}`)
    expect(wrapper.get('[data-testid="profile-name-changed"]').text()).toBe('Never renamed')
    expect(wrapper.get('[data-testid="profile-ext-empty"]').text()).toContain('No extension')
    expect(wrapper.find('[data-testid="profile-ext"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('lists linked accounts with their hint, and says when they are unavailable', async () => {
    const { wrapper } = await mountView(['viewer'])
    expect(wrapper.get('[data-testid="linked-accounts"]').text()).toContain('Device')
    const steam = wrapper.get('[data-testid="linked-steam"]')
    expect(steam.text()).toContain('Steam')
    expect(steam.text()).toContain('76561197960287930')
    expect(wrapper.get('[data-testid="linked-device"]').text()).toContain('last signed in')
    wrapper.unmount()

    const none = await mountView(['viewer'], '/players/0a7e0000-0000-4000-8000-000000000003')
    expect(none.wrapper.text()).toContain('Nothing linked')
    none.wrapper.unmount()

    const unknown = await mountView(['viewer'], `/players/${REN}`)
    expect(unknown.wrapper.get('[data-testid="linked-unavailable"]').text()).toContain(
      'unavailable',
    )
    unknown.wrapper.unmount()
  })

  it('says a player in no party is in none', async () => {
    const { wrapper } = await mountView(['viewer'], `/players/${REN}`)
    expect(wrapper.text()).toContain('Not in a party')
    expect(wrapper.text()).toContain('Not online now')
    wrapper.unmount()
  })

  it('loads a tab only when it is opened', async () => {
    const seen: string[] = []
    server.use(
      http.get('/api/admin/economy/players/:id', ({ request }) => {
        seen.push(new URL(request.url).pathname)
        return HttpResponse.json({
          player_id: MIKA,
          balances: [],
          items: [],
          tracks: [],
          item_attrs: [],
        })
      }),
    )
    const { wrapper } = await mountView(['viewer'])
    expect(seen).toEqual([])
    await openTab(wrapper, 'economy')
    expect(seen).toHaveLength(1)
    wrapper.unmount()
  })

  it('shows the wallet with units, inventory with attrs, and tracks', async () => {
    const { wrapper, router } = await mountView(['viewer'])
    await openTab(wrapper, 'economy')
    expect(router.currentRoute.value.query.tab).toBe('economy')

    const wallet = wrapper.get('[data-testid="wallet"]').text()
    expect(wallet).toContain('coins')
    expect(wallet).toContain('4,200')
    expect(wallet).toContain('minor units')
    expect(wallet).toContain('gems')

    const text = wrapper.get('[data-testid="panel-economy"]').text()
    expect(text).toContain('sample_a')
    expect(text).toContain('token_fragment')
    expect(text).toContain('240')

    expect(text).toContain('weekly_wins')
    expect(text).toContain('Claimed')
    expect(text).toContain('Claimable')
    expect(text).toContain('Not reached')
    wrapper.unmount()
  })

  it("renders an item's attributes from the declared set, with bounds and relative time", async () => {
    const { wrapper } = await mountView(['viewer'], `/players/${MIKA}?tab=economy`)
    const rows = wrapper.findAll('[data-testid="panel-economy"] tbody tr')
    const byItem = (name: string) => rows.find((row) => row.text().startsWith(name))
    const a = byItem('sample_a')?.get('[data-testid="item-attrs"]').text() ?? ''
    expect(a).toContain('grade')
    expect(a).toContain('7')
    expect(a).toContain('min 0 · max 50')
    const box = byItem('box_daily')?.get('[data-testid="item-attrs"]').text() ?? ''
    expect(box).toContain('uses')
    expect(box).toContain('ready_at')
    expect(box).toContain('min 0')
    // The timestamp is a local date followed by how far away it is.
    expect(box).toMatch(/\d{4}.*\(.*(ago|in )/)
    // Nothing held, nothing printed.
    expect(byItem('token_fragment')?.text()).toContain('None set')
    // Neither the declared-but-unheld name nor a hardcoded one appears on an item that lacks it.
    expect(a).not.toContain('uses')
    expect(a).not.toContain('Level')
    wrapper.unmount()
  })

  it('lists every copy of an instanced item as its own row, with its ref and its own attributes', async () => {
    const { wrapper } = await mountView(['viewer'], `/players/${MIKA}?tab=economy`)
    const rows = wrapper.findAll('[data-testid="panel-economy"] tbody tr')
    const copies = rows.filter((row) => row.text().startsWith('sample_copy'))
    // Two copies of one item: keyed by the item alone they collided into one row.
    expect(copies).toHaveLength(2)
    expect(copies.map((row) => row.get('[data-testid="item-ref"]').text())).toEqual([
      'copy 9aa0t3m1x7pw',
      'copy k3f9a2c17d0q',
    ])
    expect(copies[0].get('[data-testid="item-attrs"]').text()).toContain('9')
    expect(copies[1].get('[data-testid="item-attrs"]').text()).toContain('3')
    // A plain row shows no ref.
    const plain = rows.find((row) => row.text().startsWith('sample_a'))
    expect(plain?.find('[data-testid="item-ref"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('marks an attribute an item holds but the instance no longer declares', async () => {
    const { wrapper } = await mountView(['viewer'], `/players/${MIKA}?tab=economy`)
    const rows = wrapper.findAll('[data-testid="panel-economy"] tbody tr')
    const retired = rows.find((row) => row.text().startsWith('sample_b'))
    expect(retired?.get('[data-testid="attr-undeclared"]').text()).toBe('(no longer declared)')
    expect(retired?.text()).toContain('retired_stat')
    expect(retired?.findAll('[data-testid="attr-undeclared"]')).toHaveLength(1)
    wrapper.unmount()
  })

  it('shows the empty wallet, inventory and tracks of a new player', async () => {
    const { wrapper } = await mountView(['viewer'], `/players/${REN}?tab=economy`)
    const text = wrapper.get('[data-testid="panel-economy"]').text()
    expect(text).toContain('120')
    expect(text).toContain('This player owns no items.')
    expect(text).toContain('No tracks')
    wrapper.unmount()
  })

  it('shows the ledger newest first with signed amounts, and no "more" when it all fits', async () => {
    const { wrapper } = await mountView(['viewer'], `/players/${MIKA}?tab=ledger`)
    const rows = wrapper.findAll('[data-testid="panel-ledger"] tbody tr')
    expect(rows).toHaveLength(6)
    expect(rows[0].text()).toContain('-800')
    expect(rows[1].text()).toContain('+250')
    expect(rows[2].text()).toContain('ticket 4821')
    expect(wrapper.find('[data-testid="ledger-more"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="ledger-count"]').text()).toContain('newest 6')
    wrapper.unmount()
  })

  it('pages the ledger by a larger limit when a full page came back', async () => {
    const limits: string[] = []
    server.use(
      http.get('/api/admin/economy/players/:id/ledger', ({ request }) => {
        const limit = Number(new URL(request.url).searchParams.get('limit'))
        limits.push(String(limit))
        const entries = Array.from({ length: limit }, (_, i) => ({
          id: `00000000-0000-4000-8000-${String(i).padStart(12, '0')}`,
          txn_id: `00000000-0000-4000-8000-${String(i + 5000).padStart(12, '0')}`,
          currency: 'coins',
          owner_kind: 'player',
          delta: 1,
          reason: `row ${i}`,
          created_at: '2026-11-01T00:00:00Z',
        }))
        return HttpResponse.json({ player_id: MIKA, entries })
      }),
    )
    const { wrapper } = await mountView(['viewer'], `/players/${MIKA}?tab=ledger`)
    expect(wrapper.findAll('[data-testid="panel-ledger"] tbody tr')).toHaveLength(100)
    await wrapper.get('[data-testid="ledger-more"]').trigger('click')
    await flushPromises()
    expect(limits).toEqual(['100', '200'])
    expect(wrapper.findAll('[data-testid="panel-ledger"] tbody tr')).toHaveLength(200)
    wrapper.unmount()
  })

  it('shows an empty ledger as empty', async () => {
    const { wrapper } = await mountView(['viewer'], `/players/${REN}?tab=ledger`)
    expect(wrapper.get('[data-testid="panel-ledger"]').text()).toContain('No ledger entries')
    wrapper.unmount()
  })

  it('shows the timeline, and explains an empty one', async () => {
    const { wrapper } = await mountView(['viewer'], `/players/${MIKA}?tab=timeline`)
    const text = wrapper.get('[data-testid="panel-timeline"]').text()
    expect(text).toContain('Match started')
    expect(text).toContain('party pty-01')
    expect(text).toContain('Presence changed')
    wrapper.unmount()

    const { wrapper: empty } = await mountView(['viewer'], `/players/${REN}?tab=timeline`)
    expect(empty.get('[data-testid="panel-timeline"]').text()).toContain('Nothing recent')
    empty.unmount()
  })

  it('refuses one tab on a 403 and leaves the others working', async () => {
    server.use(
      http.get('/api/admin/economy/players/:id', () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'leak', request_id: 'req_403' } },
          { status: 403 },
        ),
      ),
    )
    const { wrapper } = await mountView(['viewer'])
    await openTab(wrapper, 'economy')
    const panel = wrapper.get('[data-testid="panel-economy"]')
    expect(panel.find('[data-testid="state-forbidden"]').exists()).toBe(true)
    expect(panel.text()).not.toContain('leak')
    expect(panel.find('.data-table').exists()).toBe(false)
    // The profile is still there.
    await openTab(wrapper, 'profile')
    expect(wrapper.get('[data-testid="profile-name"]').text()).toBe('Mika#0042')
    wrapper.unmount()
  })

  it('shows a failing tab as a failure with a retry', async () => {
    server.use(
      http.get('/api/admin/economy/players/:id/ledger', () =>
        HttpResponse.json(
          { error: { code: 'internal_error', message: 'boom', request_id: 'req_500' } },
          { status: 500 },
        ),
      ),
    )
    const { wrapper } = await mountView(['viewer'], `/players/${MIKA}?tab=ledger`)
    expect(wrapper.get('[data-testid="panel-ledger"]').text()).toContain('That did not work.')
    expect(wrapper.findAll('button').map((b) => b.text())).toContain('Try again')
    wrapper.unmount()
  })

  it('says there is no such player on a 404', async () => {
    const { wrapper } = await mountView(['viewer'], '/players/0a7e0000-0000-4000-8000-0000000000ff')
    expect(wrapper.text()).toContain('There is no player with that id.')
    expect(wrapper.find('[data-testid="player-tab-economy"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('the Grant control by role', () => {
  it.each(['viewer', 'unknown'])('is disabled for %s, with the reason beside it', async (role) => {
    const { wrapper } = await mountView([role])
    const button = wrapper.get('[data-testid="grant-open"]')
    expect(button.attributes('disabled')).toBeDefined()
    expect(button.attributes('title')).toContain('live_ops')
    expect(wrapper.get('[data-testid="grant-role-note"]').text()).toContain('live_ops')
    await button.trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="grant-dialog"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="grant-reason"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it.each(['live_ops', 'admin'])('is enabled for %s, with no explanation needed', async (role) => {
    const { wrapper } = await mountView([role])
    expect(wrapper.get('[data-testid="grant-open"]').attributes('disabled')).toBeUndefined()
    expect(wrapper.find('[data-testid="grant-role-note"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('granting', () => {
  async function openDialog(wrapper: VueWrapper): Promise<void> {
    await wrapper.get('[data-testid="grant-open"]').trigger('click')
    await flushPromises()
    await flushPromises()
  }

  async function fill(
    wrapper: VueWrapper,
    values: { cls?: string; reason?: string; ref?: string },
  ) {
    if (values.cls !== undefined)
      await wrapper.get('[data-testid="grant-class"]').setValue(values.cls)
    if (values.reason !== undefined)
      await wrapper.get('[data-testid="grant-reason"]').setValue(values.reason)
    if (values.ref !== undefined)
      await wrapper.get('[data-testid="grant-ref"]').setValue(values.ref)
  }

  /** The form's Review button, then the review's confirm button: the two clicks a grant takes. */
  async function reviewAndSubmit(wrapper: VueWrapper): Promise<void> {
    await wrapper.get('[data-testid="grant-review-open"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="grant-submit"]').trigger('click')
    await flushPromises()
  }

  it('suggests the configured classes and has no amount field at all', async () => {
    const { wrapper } = await mountView(['live_ops'])
    await openDialog(wrapper)
    const options = wrapper
      .findAll('datalist#grant-classes option')
      .map((o) => o.attributes('value'))
    expect(options).toEqual([
      'compensation_small',
      'event_reward_s3',
      'starter_pack',
      'welcome_back',
    ])
    const dialog = wrapper.get('[data-testid="grant-dialog"]')
    expect(dialog.find('input[type="number"]').exists()).toBe(false)
    expect(
      dialog
        .findAll('label')
        .map((l) => l.text().toLowerCase())
        .join(' '),
    ).not.toContain('amount')
    wrapper.unmount()
  })

  it('requires a reason and a class before anything is sent', async () => {
    let posts = 0
    server.use(
      http.post('/api/admin/economy/grants', () => {
        posts += 1
        return HttpResponse.json({})
      }),
    )
    const { wrapper } = await mountView(['live_ops'])
    await openDialog(wrapper)
    await wrapper.get('[data-testid="grant-review-open"]').trigger('click')
    await flushPromises()
    const text = wrapper.get('[data-testid="grant-dialog"]').text()
    expect(text).toContain('Choose or type a reward class.')
    expect(text).toContain('A reason is required')
    expect(posts).toBe(0)

    await fill(wrapper, { cls: 'starter_pack', reason: '   ' })
    await wrapper.get('[data-testid="grant-review-open"]').trigger('click')
    await flushPromises()
    expect(posts).toBe(0)
    // A blank reason does not get past the form, so the review is never shown.
    expect(wrapper.find('[data-testid="grant-review"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('sends the class, the reason and a key, never an amount, and shows the result', async () => {
    let body: Record<string, unknown> = {}
    server.events.on('request:start', async ({ request }) => {
      if (request.method === 'POST' && request.url.endsWith('/economy/grants')) {
        body = (await request.clone().json()) as Record<string, unknown>
      }
    })
    const { wrapper } = await mountView(['live_ops'])
    await openDialog(wrapper)
    await fill(wrapper, {
      cls: 'starter_pack',
      reason: 'Compensation for the outage',
      ref: 'ticket 4821',
    })
    await reviewAndSubmit(wrapper)
    await flushPromises()
    await flushPromises()
    server.events.removeAllListeners()

    expect(Object.keys(body).sort()).toEqual(
      ['class', 'idempotency_key', 'player_id', 'reason', 'ref'].sort(),
    )
    expect(body.player_id).toBe(MIKA)
    expect(body.class).toBe('starter_pack')
    expect(String(body.idempotency_key)).toMatch(/^admin-grant-/)

    const result = wrapper.get('[data-testid="grant-result"]').text()
    expect(result).toContain('Granted starter_pack to Mika#0042')
    expect(wrapper.get('[data-testid="grant-balances"]').text()).toContain('7,200')
    expect(activeToasts().value.map((t) => t.message)).toContain(
      'Granted starter_pack to Mika#0042.',
    )
    wrapper.unmount()
  })

  it('refreshes the wallet behind the dialog after a grant', async () => {
    const { wrapper } = await mountView(['live_ops'], `/players/${MIKA}?tab=economy`)
    expect(wrapper.get('[data-testid="wallet"]').text()).toContain('4,200')
    await openDialog(wrapper)
    await fill(wrapper, { cls: 'starter_pack', reason: 'Compensation for the outage' })
    await reviewAndSubmit(wrapper)
    await flushPromises()
    await flushPromises()
    expect(wrapper.get('[data-testid="wallet"]').text()).toContain('7,200')
    wrapper.unmount()
  })

  it('keeps the dialog, the fields and the key when the server refuses, and retries safely', async () => {
    const keys: string[] = []
    let refuse = true
    server.use(
      http.post('/api/admin/economy/grants', async ({ request }) => {
        const body = (await request.json()) as { idempotency_key: string }
        keys.push(body.idempotency_key)
        return refuse
          ? HttpResponse.json(
              {
                error: {
                  code: 'unknown_reward_class',
                  message: 'the reward class is not configured',
                  request_id: 'req_422',
                },
              },
              { status: 422 },
            )
          : HttpResponse.json({
              replayed: false,
              player_id: MIKA,
              op: 'grant',
              key: body.idempotency_key,
              class: 'welcome_back',
              balances: [{ currency: 'gems', balance: 60 }],
              entries: [],
            })
      }),
    )
    const { wrapper } = await mountView(['live_ops'])
    await openDialog(wrapper)
    await fill(wrapper, { cls: 'welcome_bak', reason: 'Because they asked nicely' })
    await reviewAndSubmit(wrapper)

    const failure = wrapper.get('[data-testid="grant-failure"]')
    expect(failure.text()).toContain('That reward class is not configured.')
    expect(failure.text()).toContain('req_422')
    expect(wrapper.find('[data-testid="grant-result"]').exists()).toBe(false)

    // Back to the fields: nothing typed was lost, and the key is the same one.
    await wrapper.get('[data-testid="grant-back"]').trigger('click')
    expect((wrapper.get('[data-testid="grant-reason"]').element as HTMLTextAreaElement).value).toBe(
      'Because they asked nicely',
    )

    refuse = false
    await fill(wrapper, { cls: 'welcome_back' })
    await reviewAndSubmit(wrapper)
    await flushPromises()
    expect(keys).toHaveLength(2)
    expect(keys[0]).toBe(keys[1])
    expect(wrapper.find('[data-testid="grant-result"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('does not show the server wording on a 403', async () => {
    server.use(
      http.post('/api/admin/economy/grants', () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'live_ops required', request_id: 'r' } },
          { status: 403 },
        ),
      ),
    )
    const { wrapper } = await mountView(['live_ops'])
    await openDialog(wrapper)
    await fill(wrapper, { cls: 'starter_pack', reason: 'Because they asked nicely' })
    await reviewAndSubmit(wrapper)
    const failure = wrapper.get('[data-testid="grant-failure"]').text()
    expect(failure).toContain('does not have access')
    expect(failure).not.toContain('live_ops required')
    wrapper.unmount()
  })

  it('on LIVE waits for "live" to be typed, and names the action on the button', async () => {
    env.environment = 'live'
    let posts = 0
    server.events.on('request:start', ({ request }) => {
      if (request.method === 'POST' && request.url.endsWith('/economy/grants')) posts += 1
    })
    const { wrapper } = await mountView(['live_ops'])
    await openDialog(wrapper)
    await fill(wrapper, { cls: 'starter_pack', reason: 'Compensation for the outage' })

    // The form has no confirm button and no gate: both belong to the review.
    expect(wrapper.find('[data-testid="grant-live-gate"]').exists()).toBe(false)
    await wrapper.get('[data-testid="grant-review-open"]').trigger('click')
    await flushPromises()

    const submit = wrapper.get('[data-testid="grant-submit"]')
    expect(submit.text()).toBe('Grant starter_pack')
    expect(submit.text()).not.toBe('OK')
    expect(submit.attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-testid="grant-live-gate"]').text()).toContain('Type live to confirm')

    await submit.trigger('click')
    await flushPromises()
    expect(posts).toBe(0)

    await wrapper.get('[data-testid="grant-live-confirm"]').setValue('liv')
    expect(wrapper.get('[data-testid="grant-submit"]').attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="grant-live-confirm"]').setValue('live')
    expect(wrapper.get('[data-testid="grant-submit"]').attributes('disabled')).toBeUndefined()
    await wrapper.get('[data-testid="grant-submit"]').trigger('click')
    await flushPromises()
    await flushPromises()
    server.events.removeAllListeners()
    expect(posts).toBe(1)
    expect(wrapper.find('[data-testid="grant-result"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('has no live gate off live', async () => {
    const { wrapper } = await mountView(['live_ops'])
    await openDialog(wrapper)
    expect(wrapper.find('[data-testid="grant-live-gate"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('makes a new key for each attempt', async () => {
    const keys: string[] = []
    server.events.on('request:start', async ({ request }) => {
      if (request.method === 'POST' && request.url.endsWith('/economy/grants')) {
        keys.push(((await request.clone().json()) as { idempotency_key: string }).idempotency_key)
      }
    })
    const { wrapper } = await mountView(['live_ops'])
    for (let i = 0; i < 2; i++) {
      await openDialog(wrapper)
      await fill(wrapper, { cls: 'welcome_back', reason: 'Because they asked nicely' })
      await reviewAndSubmit(wrapper)
      await flushPromises()
      await wrapper.get('[data-testid="grant-done"]').trigger('click')
      await flushPromises()
    }
    server.events.removeAllListeners()
    expect(keys).toHaveLength(2)
    expect(keys[0]).not.toBe(keys[1])
    wrapper.unmount()
  })

  it('shows the grant for review before anything is sent: who, what, why and the wallet now', async () => {
    let posts = 0
    server.events.on('request:start', ({ request }) => {
      if (request.method === 'POST' && request.url.endsWith('/economy/grants')) posts += 1
    })
    const { wrapper } = await mountView(['live_ops'], `/players/${MIKA}?tab=economy`)
    await openDialog(wrapper)
    await fill(wrapper, {
      cls: 'starter_pack',
      reason: 'Compensation for the outage',
      ref: 'ticket 4821',
    })
    await wrapper.get('[data-testid="grant-review-open"]').trigger('click')
    await flushPromises()
    server.events.removeAllListeners()

    const review = wrapper.get('[data-testid="grant-review"]').text()
    expect(review).toContain('Mika#0042')
    expect(review).toContain('starter_pack')
    expect(review).toContain('Compensation for the outage')
    expect(review).toContain('ticket 4821')
    expect(wrapper.get('[data-testid="grant-review-wallet"]').text()).toContain('4,200')
    // Reviewing is not granting.
    expect(posts).toBe(0)
    expect(wrapper.find('[data-testid="grant-result"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows the wallet before and after even when the grant is started from the Profile tab', async () => {
    // The Economy tab was never opened, so nothing has read the wallet yet: opening the
    // dialog has to, or "Before" would say "not loaded" on the most common path.
    const { wrapper } = await mountView(['live_ops'])
    await openDialog(wrapper)
    await fill(wrapper, { cls: 'starter_pack', reason: 'Compensation for the outage' })
    await wrapper.get('[data-testid="grant-review-open"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="grant-review-wallet"]').text()).toContain('4,200')

    await wrapper.get('[data-testid="grant-submit"]').trigger('click')
    await flushPromises()
    await flushPromises()
    const table = wrapper.get('[data-testid="grant-balances"]')
    expect(table.text()).not.toContain('not loaded')
    expect(table.find('[data-testid="grant-before"]').text()).toContain('4,200')
    expect(table.find('[data-testid="grant-after"]').text()).toContain('7,200')
    wrapper.unmount()
  })

  it('shows the wallet before and after, both as the server reported them', async () => {
    const { wrapper } = await mountView(['live_ops'], `/players/${MIKA}?tab=economy`)
    await openDialog(wrapper)
    await fill(wrapper, { cls: 'starter_pack', reason: 'Compensation for the outage' })
    await reviewAndSubmit(wrapper)
    await flushPromises()

    const table = wrapper.get('[data-testid="grant-balances"]')
    expect(table.find('[data-testid="grant-before"]').text()).toContain('4,200')
    expect(table.find('[data-testid="grant-after"]').text()).toContain('7,200')
    wrapper.unmount()
  })

  it('shows the ledger entry the grant wrote as its audit record', async () => {
    const { wrapper } = await mountView(['live_ops'])
    await openDialog(wrapper)
    await fill(wrapper, {
      cls: 'starter_pack',
      reason: 'Compensation for the outage',
      ref: 'ticket 4821',
    })
    await reviewAndSubmit(wrapper)
    await flushPromises()

    const audit = wrapper.get('[data-testid="grant-audit"]')
    expect(audit.get('[data-testid="grant-audit-reason"]').text()).toBe(
      'Compensation for the outage',
    )
    // The account comes from the verified token on the server, not from anything typed.
    expect(audit.get('[data-testid="grant-audit-ref"]').text()).toMatch(/^staff:/)
    expect(audit.get('[data-testid="grant-audit-ref"]').text()).toContain('ticket 4821')
    wrapper.unmount()
  })

  it('takes you to the ledger from the result, and closes the dialog', async () => {
    const { wrapper, router } = await mountView(['live_ops'])
    await openDialog(wrapper)
    await fill(wrapper, { cls: 'starter_pack', reason: 'Compensation for the outage' })
    await reviewAndSubmit(wrapper)
    await flushPromises()

    await wrapper.get('[data-testid="grant-view-ledger"]').trigger('click')
    await flushPromises()
    await flushPromises()
    expect(router.currentRoute.value.query.tab).toBe('ledger')
    expect(wrapper.find('[data-testid="grant-dialog"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="panel-ledger"]').text()).toContain(
      'Compensation for the outage',
    )
    wrapper.unmount()
  })

  it('shows the newest ledger entries beside the wallet, and the new grant after one refresh', async () => {
    const { wrapper } = await mountView(['live_ops'], `/players/${MIKA}?tab=economy`)
    const recent = wrapper.get('[data-testid="recent-ledger"]')
    expect(recent.findAll('tbody tr').length).toBeLessThanOrEqual(5)
    expect(recent.text()).not.toContain('Compensation for the outage')

    await openDialog(wrapper)
    await fill(wrapper, { cls: 'starter_pack', reason: 'Compensation for the outage' })
    await reviewAndSubmit(wrapper)
    await flushPromises()
    await flushPromises()

    expect(wrapper.get('[data-testid="recent-ledger"]').text()).toContain(
      'Compensation for the outage',
    )
    expect(wrapper.get('[data-testid="wallet"]').text()).toContain('7,200')
    wrapper.unmount()
  })

  it('leads to the whole ledger from the recent entries', async () => {
    const { wrapper, router } = await mountView(['viewer'], `/players/${MIKA}?tab=economy`)
    await wrapper.get('[data-testid="recent-ledger-all"]').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.query.tab).toBe('ledger')
    wrapper.unmount()
  })

  it('opens an Entitlements tab with open rows first, and claimed ones on request', async () => {
    const { wrapper, router } = await mountView(['viewer'])
    await openTab(wrapper, 'entitlements')
    expect(router.currentRoute.value.query.tab).toBe('entitlements')
    let rows = wrapper.findAll('[data-testid="entitlement-row"]')
    expect(rows.map((row) => row.get('[data-testid="entitlement-kind"]').text())).toEqual([
      'daily_box',
      'daily_box',
      'event_mail',
    ])
    expect(rows.map((row) => row.attributes('data-state'))).toEqual(['open', 'open', 'available'])
    expect(rows[2].get('[data-testid="entitlement-status"]').text()).toBe('Available now')
    expect(rows[0].get('[data-testid="entitlement-price"]').text()).toBe('800 coins')
    expect(rows[2].find('[data-testid="entitlement-price"]').exists()).toBe(false)
    expect(rows[2].get('[data-testid="entitlement-meta"]').text()).toContain('subject')
    expect(rows[2].get('[data-testid="entitlement-meta"]').text()).toContain(
      'Maintenance make-good',
    )
    expect(wrapper.text()).not.toContain('season_chest')

    await wrapper.get('[data-testid="entitlements-toggle"]').trigger('click')
    await flushPromises()
    rows = wrapper.findAll('[data-testid="entitlement-row"]')
    expect(rows).toHaveLength(4)
    expect(rows[3].get('[data-testid="entitlement-status"]').text()).toBe('Claimed')
    expect(rows[3].attributes('data-state')).toBe('claimed')
    expect(rows[3].find('[data-testid="entitlement-claimed-at"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="entitlements-toggle"]').text()).toBe('Hide claimed')
    wrapper.unmount()
  })

  it('says so when nothing is owed, and what the toggle will show', async () => {
    const { wrapper } = await mountView(['viewer'], `/players/${REN}?tab=entitlements`)
    const text = wrapper.get('[data-testid="panel-entitlements"]').text()
    expect(text).toContain('Nothing owed')
    expect(text).toContain('Show claimed')
    expect(wrapper.find('[data-testid="entitlement-row"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows a refusal as a refusal, not as an empty list', async () => {
    server.use(
      http.get('/api/admin/economy/players/:id/entitlements', () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'no', request_id: 'req_x' } },
          { status: 403 },
        ),
      ),
    )
    const { wrapper } = await mountView(['viewer'], `/players/${MIKA}?tab=entitlements`)
    const text = wrapper.get('[data-testid="panel-entitlements"]').text()
    expect(text).not.toContain('Nothing owed')
    expect(wrapper.find('[data-testid="entitlement-row"]').exists()).toBe(false)
    expect(wrapper.find('[role="alert"], [data-testid="forbidden-state"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('shows a failure with a retry that loads the list', async () => {
    let calls = 0
    server.use(
      http.get('/api/admin/economy/players/:id/entitlements', () => {
        calls += 1
        return calls === 1
          ? HttpResponse.json(
              { error: { code: 'internal_error', message: 'boom', request_id: 'req_y' } },
              { status: 500 },
            )
          : HttpResponse.json({ player_id: MIKA, entitlements: [] })
      }),
    )
    const { wrapper } = await mountView(['viewer'], `/players/${MIKA}?tab=entitlements`)
    expect(wrapper.find('[data-testid="entitlement-row"]').exists()).toBe(false)
    const retry = wrapper.findAll('button').find((button) => /try again/i.test(button.text()))
    expect(retry).toBeDefined()
    await retry?.trigger('click')
    await flushPromises()
    expect(calls).toBe(2)
    expect(wrapper.get('[data-testid="panel-entitlements"]').text()).toContain('Nothing owed')
    wrapper.unmount()
  })

  it('shows a loading state before the list arrives', async () => {
    let release: () => void = () => undefined
    const gate = new Promise<void>((resolve) => {
      release = resolve
    })
    server.use(
      http.get('/api/admin/economy/players/:id/entitlements', async () => {
        await gate
        return HttpResponse.json({ player_id: MIKA, entitlements: [] })
      }),
    )
    const { wrapper } = await mountView(['viewer'], `/players/${MIKA}?tab=entitlements`)
    expect(wrapper.get('[data-testid="panel-entitlements"]').text()).toContain(
      'Loading the entitlements',
    )
    release()
    await flushPromises()
    wrapper.unmount()
  })
})

describe('the Purchases tab', () => {
  const GRANTED = '00000000-0000-4000-8000-0000000b0003'
  const HELD = '00000000-0000-4000-8000-0000000b0001'

  function rowOf(wrapper: VueWrapper, product: string) {
    const row = wrapper
      .findAll('[data-testid="purchase-row"]')
      .find((candidate) => candidate.get('[data-testid="purchase-product"]').text() === product)
    if (row === undefined) throw new Error(`no row for ${product}`)
    return row
  }

  async function act(wrapper: VueWrapper, product: string, action: 'refund' | 'regrant') {
    await rowOf(wrapper, product).get(`[data-testid="purchase-${action}"]`).trigger('click')
    await flushPromises()
  }

  async function submit(wrapper: VueWrapper): Promise<void> {
    await wrapper.get('[data-testid="purchase-action-submit"]').trigger('click')
    await flushPromises()
    await flushPromises()
    await flushPromises()
  }

  it('lists the purchases with state, store, transaction, price, grant, reversal, review and events', async () => {
    const { wrapper, router } = await mountView(['viewer'])
    await openTab(wrapper, 'purchases')
    expect(router.currentRoute.value.query.tab).toBe('purchases')
    const rows = wrapper.findAll('[data-testid="purchase-row"]')
    expect(rows.map((row) => row.attributes('data-state'))).toEqual(['granted', 'refunded', 'held'])

    const granted = rowOf(wrapper, 'gems.100')
    expect(granted.get('[data-testid="purchase-state"]').text()).toBe('Granted')
    expect(granted.get('[data-testid="purchase-store"]').text()).toContain('apple')
    expect(granted.get('[data-testid="purchase-transaction"]').text()).toContain('2000000812345678')
    expect(granted.get('[data-testid="purchase-price"]').text()).toContain('EUR 1.99')
    expect(granted.get('[data-testid="purchase-granted"]').text()).toBe('100 gems')
    expect(granted.find('[data-testid="purchase-review"]').exists()).toBe(false)
    expect(granted.find('[data-testid="purchase-reversal"]').exists()).toBe(false)
    expect(granted.findAll('[data-testid="purchase-event"]')).toHaveLength(2)

    const refunded = rowOf(wrapper, 'gems.500')
    expect(refunded.get('[data-testid="purchase-review"]').text()).toBe('Needs review')
    expect(refunded.get('[data-testid="purchase-taken"]').text()).toContain(
      '460 gems + 1 frame_gold',
    )
    expect(refunded.get('[data-testid="purchase-shortfall"]').text()).toContain('40 gems')
    expect(refunded.get('[data-testid="purchase-events"]').text()).toContain(
      'Refunded by the store',
    )

    const held = rowOf(wrapper, 'starter.bundle')
    expect(held.get('[data-testid="purchase-held"]').text()).toContain('minor spend limit')
    expect(held.get('[data-testid="purchase-price"]').text()).toContain('Not reported')
    wrapper.unmount()
  })

  it('shows a viewer no Refund or Regrant, and says why once', async () => {
    const { wrapper } = await mountView(['viewer'], `/players/${MIKA}?tab=purchases`)
    expect(wrapper.find('[data-testid="purchase-row"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="purchase-refund"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="purchase-regrant"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="purchase-role-note"]').text()).toContain('live_ops')
    expect(wrapper.find('[data-testid="purchase-action-dialog"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it.each(['live_ops', 'admin'])(
    'offers %s Refund on a granted purchase and Regrant on the others',
    async (role) => {
      const { wrapper } = await mountView([role], `/players/${MIKA}?tab=purchases`)
      expect(wrapper.find('[data-testid="purchase-role-note"]').exists()).toBe(false)
      const granted = rowOf(wrapper, 'gems.100')
      expect(granted.find('[data-testid="purchase-refund"]').exists()).toBe(true)
      expect(granted.find('[data-testid="purchase-regrant"]').exists()).toBe(false)
      for (const product of ['gems.500', 'starter.bundle']) {
        const row = rowOf(wrapper, product)
        expect(row.find('[data-testid="purchase-refund"]').exists()).toBe(false)
        expect(row.find('[data-testid="purchase-regrant"]').exists()).toBe(true)
      }
      wrapper.unmount()
    },
  )

  it('requires a reason before a refund is sent, and says no money moves at the store', async () => {
    let posts = 0
    server.events.on('request:start', ({ request }) => {
      if (request.method === 'POST' && request.url.includes('/economy/purchases/')) posts += 1
    })
    const { wrapper } = await mountView(['live_ops'], `/players/${MIKA}?tab=purchases`)
    await act(wrapper, 'gems.100', 'refund')
    const dialog = wrapper.get('[data-testid="purchase-action-dialog"]')
    expect(dialog.get('[data-testid="purchase-action-lead"]').text()).toContain(
      'does not refund any money',
    )
    expect(dialog.get('[data-testid="purchase-action-review"]').text()).toContain('gems.100')
    await submit(wrapper)
    expect(wrapper.get('[data-testid="purchase-action-dialog"]').text()).toContain(
      'A reason is required',
    )
    await wrapper.get('[data-testid="purchase-action-reason"]').setValue('   ')
    await submit(wrapper)
    server.events.removeAllListeners()
    expect(posts).toBe(0)
    wrapper.unmount()
  })

  it('refunds with the reason, shows the reversal and the audit record, and refreshes the list', async () => {
    let body: unknown = null
    server.events.on('request:start', async ({ request }) => {
      if (request.method === 'POST' && request.url.endsWith(`/purchases/${GRANTED}/refund`)) {
        body = await request.clone().json()
      }
    })
    const { wrapper } = await mountView(['live_ops'], `/players/${MIKA}?tab=purchases`)
    await act(wrapper, 'gems.100', 'refund')
    await wrapper.get('[data-testid="purchase-action-reason"]').setValue('Chargeback from the bank')
    expect(wrapper.get('[data-testid="purchase-action-submit"]').text()).toBe('Refund purchase')
    await submit(wrapper)
    server.events.removeAllListeners()

    expect(body).toEqual({ reason: 'Chargeback from the bank' })
    expect(wrapper.get('[data-testid="purchase-action-result"]').text()).toContain(
      'No money moved at the store',
    )
    expect(wrapper.get('[data-testid="purchase-action-state"]').text()).toBe('Revoked')
    expect(wrapper.get('[data-testid="purchase-action-taken"]').text()).toBe('35 gems')
    expect(wrapper.get('[data-testid="purchase-action-shortfall"]').text()).toBe('65 gems')
    expect(wrapper.get('[data-testid="purchase-action-debt"]').text()).toBe('65 gems')
    expect(wrapper.get('[data-testid="purchase-action-audit-reason"]').text()).toBe(
      'Chargeback from the bank',
    )
    expect(wrapper.get('[data-testid="purchase-action-audit-actor"]').text()).toBe(
      'staff:usr_liveops',
    )
    expect(activeToasts().value.map((t) => t.message)).toContain('Reversed gems.100 for Mika#0042.')

    await wrapper.get('[data-testid="purchase-action-done"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="purchase-action-dialog"]').exists()).toBe(false)
    const row = rowOf(wrapper, 'gems.100')
    expect(row.attributes('data-state')).toBe('revoked')
    expect(row.get('[data-testid="purchase-debt"]').text()).toContain('65 gems')
    expect(row.get('[data-testid="purchase-events"]').text()).toContain('Refunded by staff')
    expect(row.get('[data-testid="purchase-events"]').text()).toContain('Chargeback from the bank')
    expect(wrapper.get('[data-testid="purchase-debts"]').text()).toContain('65 gems')
    // Reversed now, so the row offers Regrant and no Refund.
    expect(row.find('[data-testid="purchase-refund"]').exists()).toBe(false)
    expect(row.find('[data-testid="purchase-regrant"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('regrants a held purchase', async () => {
    const { wrapper } = await mountView(['live_ops'], `/players/${MIKA}?tab=purchases`)
    await act(wrapper, 'starter.bundle', 'regrant')
    await wrapper
      .get('[data-testid="purchase-action-reason"]')
      .setValue('Guardian approved the purchase')
    expect(wrapper.get('[data-testid="purchase-action-submit"]').text()).toBe('Regrant purchase')
    await submit(wrapper)
    expect(wrapper.get('[data-testid="purchase-action-result"]').text()).toContain('Regranted')
    expect(wrapper.get('[data-testid="purchase-action-state"]').text()).toBe('Granted')
    await wrapper.get('[data-testid="purchase-action-done"]').trigger('click')
    await flushPromises()
    expect(rowOf(wrapper, 'starter.bundle').attributes('data-state')).toBe('granted')
    wrapper.unmount()
  })

  it('says there was nothing to do when the server answers changed: false', async () => {
    const { wrapper } = await mountView(['live_ops'], `/players/${MIKA}?tab=purchases`)
    // Another operator regranted it first: the list still shows it held, the server does not.
    await regrantPurchase(HELD, 'First operator')
    await act(wrapper, 'starter.bundle', 'regrant')
    await wrapper.get('[data-testid="purchase-action-reason"]').setValue('Approved')
    await submit(wrapper)
    expect(wrapper.get('[data-testid="purchase-action-result"]').text()).toContain(
      'already granted',
    )
    expect(wrapper.find('[data-testid="purchase-action-audit"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('keeps the dialog and the reason when the server refuses', async () => {
    server.use(
      http.post('/api/admin/economy/purchases/:id/regrant', () =>
        HttpResponse.json(
          { error: { code: 'instance_limit', message: 'too many copies', request_id: 'req_i' } },
          { status: 409 },
        ),
      ),
    )
    const { wrapper } = await mountView(['live_ops'], `/players/${MIKA}?tab=purchases`)
    await act(wrapper, 'starter.bundle', 'regrant')
    await wrapper.get('[data-testid="purchase-action-reason"]').setValue('Approved')
    await submit(wrapper)
    const failure = wrapper.get('[data-testid="purchase-action-failure"]').text()
    expect(failure).toContain('limit on copies')
    expect(failure).toContain('req_i')
    expect(
      (wrapper.get('[data-testid="purchase-action-reason"]').element as HTMLTextAreaElement).value,
    ).toBe('Approved')
    wrapper.unmount()
  })

  it('on LIVE waits for the environment word to be typed', async () => {
    env.environment = 'live'
    let posts = 0
    server.events.on('request:start', ({ request }) => {
      if (request.method === 'POST' && request.url.includes('/economy/purchases/')) posts += 1
    })
    const { wrapper } = await mountView(['live_ops'], `/players/${MIKA}?tab=purchases`)
    await act(wrapper, 'gems.100', 'refund')
    await wrapper.get('[data-testid="purchase-action-reason"]').setValue('Chargeback')
    expect(wrapper.get('[data-testid="purchase-action-live-gate"]').text()).toContain(
      'Type live to confirm',
    )
    const button = () => wrapper.get('[data-testid="purchase-action-submit"]')
    expect(button().attributes('disabled')).toBeDefined()
    await submit(wrapper)
    expect(posts).toBe(0)
    await wrapper.get('[data-testid="purchase-action-live-confirm"]').setValue('live')
    expect(button().attributes('disabled')).toBeUndefined()
    await submit(wrapper)
    server.events.removeAllListeners()
    expect(posts).toBe(1)
    expect(wrapper.find('[data-testid="purchase-action-result"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('says a player with no purchases has none', async () => {
    const { wrapper } = await mountView(['viewer'], `/players/${REN}?tab=purchases`)
    expect(wrapper.get('[data-testid="panel-purchases"]').text()).toContain('No purchases')
    expect(wrapper.find('[data-testid="purchase-row"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows a refusal as a refusal, not as an empty list', async () => {
    server.use(
      http.get('/api/admin/economy/players/:id/purchases', () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'no', request_id: 'req_x' } },
          { status: 403 },
        ),
      ),
    )
    const { wrapper } = await mountView(['viewer'], `/players/${MIKA}?tab=purchases`)
    expect(wrapper.get('[data-testid="panel-purchases"]').text()).not.toContain('No purchases')
    expect(wrapper.find('[data-testid="purchase-row"]').exists()).toBe(false)
    expect(wrapper.find('[role="alert"], [data-testid="forbidden-state"]').exists()).toBe(true)
    wrapper.unmount()
  })
})
