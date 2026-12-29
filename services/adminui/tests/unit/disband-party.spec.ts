import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { http, HttpResponse } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'

import {
  currentMemberCount,
  disbandParty,
  disbandReasonProblem,
  isPartyGone,
  isStaleParty,
} from '@/api/players'
import { ApiError } from '@/api/errors'
import { resetClient } from '@/api/client'
import { activeToasts, clearToasts } from '@/composables/useToast'
import { resetPlayersEconomyMock } from '@/mocks/playersEconomy'
import { server } from '@/mocks/server'
import { useSessionStore } from '@/stores/session'
import PlayerDetailView from '@/views/players/PlayerDetailView.vue'
import PlayersView from '@/views/players/PlayersView.vue'

/**
 * Force-disband, from the player page and from a row of the list.
 *
 * What matters: the reason is required and at least eight characters, the dialog works from a
 * fresh read of the party and sends the member count it showed, a party that changed or is
 * already gone is handled rather than disbanded blind, the audit entry is shown after, and a
 * viewer is offered nothing. The fixture (`src/mocks/playersEconomy.ts`) enforces the rules
 * the service does, so a disband the dialog lets through that Session would refuse fails here.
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
const TOBIAS = '0a7e0000-0000-4000-8000-000000000006'
const DARA = '0a7e0000-0000-4000-8000-000000000008'
const REASON = 'Party stuck after a failed launch'

async function setup(
  roles: string[],
  component: typeof PlayerDetailView | typeof PlayersView,
  path: string,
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
      { path: '/players', component: PlayersView },
      { path: '/dashboard/audit', component: { template: '<div />' } },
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
  return { wrapper, router }
}

const detailPage = (roles: string[], id = MIKA) => setup(roles, PlayerDetailView, `/players/${id}`)

async function openDialog(wrapper: VueWrapper): Promise<void> {
  await wrapper.get('[data-testid="disband-open"]').trigger('click')
  await flushPromises()
  await flushPromises()
}

async function submit(wrapper: VueWrapper): Promise<void> {
  await wrapper.get('[data-testid="disband-submit"]').trigger('click')
  await flushPromises()
  await flushPromises()
}

beforeEach(() => {
  resetClient()
  clearToasts()
  resetPlayersEconomyMock()
  env.environment = 'dev'
})

describe('the disband dialog on the player page', () => {
  it('shows the party it will disband, and names the action with the number of players', async () => {
    const { wrapper } = await detailPage(['live_ops'])
    await openDialog(wrapper)

    const members = wrapper.get('[data-testid="disband-members"]').text()
    expect(members).toContain('Mika#0042')
    expect(members).toContain('Tobias#0051')
    expect(wrapper.get('[data-testid="disband-submit"]').text()).toBe('Disband party (2 players)')
    wrapper.unmount()
  })

  it('refuses a missing or short reason before anything is sent', async () => {
    let posts = 0
    server.events.on('request:start', ({ request }) => {
      if (request.method === 'POST' && request.url.includes('/disband')) posts += 1
    })
    const { wrapper } = await detailPage(['live_ops'])
    await openDialog(wrapper)

    await submit(wrapper)
    expect(wrapper.get('[data-testid="disband-dialog"]').text()).toContain('at least 8 characters')

    for (const reason of ['short', 'seven.7', '          ']) {
      await wrapper.get('[data-testid="disband-reason"]').setValue(reason)
      await submit(wrapper)
    }
    server.events.removeAllListeners()
    expect(wrapper.find('[data-testid="disband-result"]').exists()).toBe(false)
    expect(posts).toBe(0)
    wrapper.unmount()
  })

  it('disbands with the reason and the member count it showed, then shows the audit entry', async () => {
    let body: Record<string, unknown> = {}
    server.events.on('request:start', async ({ request }) => {
      if (request.method === 'POST' && request.url.includes('/disband')) {
        body = (await request.clone().json()) as Record<string, unknown>
      }
    })
    const { wrapper } = await detailPage(['live_ops'])
    await openDialog(wrapper)
    await wrapper.get('[data-testid="disband-reason"]').setValue(`  ${REASON}  `)
    await submit(wrapper)
    server.events.removeAllListeners()

    expect(body).toEqual({ reason: REASON, expected_member_count: 2 })
    expect(wrapper.get('[data-testid="disband-result"]').text()).toContain('2 players were told')
    const audit = wrapper.get('[data-testid="disband-audit"]')
    expect(audit.get('[data-testid="disband-audit-reason"]').text()).toBe(REASON)
    // The audit id is the one Session returned, and the entry is one click away.
    expect(audit.text()).toContain('901')
    expect(audit.get('[data-testid="disband-audit-link"]').text()).toContain('audit log')
    expect(
      activeToasts()
        .value.map((toast) => toast.message)
        .join(' '),
    ).toContain('Disbanded')
    wrapper.unmount()
  })

  it('refreshes the page behind the dialog: the party is gone and the timeline says so', async () => {
    const { wrapper } = await detailPage(['live_ops'])
    expect(wrapper.get('[data-testid="panel-profile"]').text()).toContain('Tobias#0051')
    await openDialog(wrapper)
    await wrapper.get('[data-testid="disband-reason"]').setValue(REASON)
    await submit(wrapper)

    await wrapper.get('[data-testid="disband-done"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="panel-profile"]').text()).toContain('Not in a party')
    expect(wrapper.find('[data-testid="disband-open"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('on LIVE waits for the word live, and a refusal there sends nothing', async () => {
    env.environment = 'live'
    let posts = 0
    server.events.on('request:start', ({ request }) => {
      if (request.method === 'POST' && request.url.includes('/disband')) posts += 1
    })
    const { wrapper } = await detailPage(['live_ops'])
    await openDialog(wrapper)
    await wrapper.get('[data-testid="disband-reason"]').setValue(REASON)

    const button = wrapper.get('[data-testid="disband-submit"]')
    expect(button.attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-testid="disband-live-gate"]').text()).toContain(
      'Type live to confirm',
    )
    await button.trigger('click')
    await flushPromises()
    expect(posts).toBe(0)

    await wrapper.get('[data-testid="disband-live-confirm"]').setValue('live')
    expect(wrapper.get('[data-testid="disband-submit"]').attributes('disabled')).toBeUndefined()
    await submit(wrapper)
    server.events.removeAllListeners()
    expect(posts).toBe(1)
    expect(wrapper.find('[data-testid="disband-result"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('has no live gate off live', async () => {
    const { wrapper } = await detailPage(['live_ops'])
    await openDialog(wrapper)
    expect(wrapper.find('[data-testid="disband-live-gate"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('says a party that changed is not the one reviewed, reloads it, and sends nothing blind', async () => {
    let attempts = 0
    server.use(
      http.post('/api/admin/session/parties/:partyId/disband', () => {
        attempts += 1
        return HttpResponse.json(
          {
            error: {
              code: 'stale_party',
              message: "the party's members have changed",
              request_id: 'req_stale',
              details: { current_member_count: 3 },
            },
          },
          { status: 409 },
        )
      }),
    )
    const { wrapper } = await detailPage(['live_ops'])
    await openDialog(wrapper)
    await wrapper.get('[data-testid="disband-reason"]').setValue(REASON)
    await submit(wrapper)

    const notice = wrapper.get('[data-testid="disband-notice"]').text()
    expect(notice).toContain('changed while you were reviewing it')
    expect(notice).toContain('3 members')
    // Back on the form with the party read again, not disbanded.
    expect(wrapper.find('[data-testid="disband-result"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="disband-submit"]').exists()).toBe(true)
    expect(attempts).toBe(1)
    wrapper.unmount()
  })

  it('treats a party that is already gone as nothing to do, not as a failure', async () => {
    const { wrapper } = await detailPage(['live_ops'])
    await openDialog(wrapper)
    await wrapper.get('[data-testid="disband-reason"]').setValue(REASON)
    // Someone else disbands it between the dialog opening and the press.
    await disbandParty('pty-01', { reason: REASON, expectedMemberCount: 2 })
    await submit(wrapper)

    expect(wrapper.get('[data-testid="disband-none"]').text()).toContain('not in a party')
    expect(wrapper.find('[data-testid="disband-failure"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows a refusal of the role as access, not as the service wording', async () => {
    server.use(
      http.post('/api/admin/session/parties/:partyId/disband', () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'live_ops required', request_id: 'r' } },
          { status: 403 },
        ),
      ),
    )
    const { wrapper } = await detailPage(['live_ops'])
    await openDialog(wrapper)
    await wrapper.get('[data-testid="disband-reason"]').setValue(REASON)
    await submit(wrapper)

    const failure = wrapper.get('[data-testid="disband-failure"]').text()
    expect(failure).toContain('does not have access')
    expect(failure).not.toContain('live_ops required')
    wrapper.unmount()
  })

  it('says so for a player in no party, and offers nothing to disband', async () => {
    const { wrapper } = await detailPage(['live_ops'], DARA)
    // No party, so the page has no button to open the dialog from.
    expect(wrapper.find('[data-testid="disband-open"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="panel-profile"]').text()).toContain('Not in a party')
    wrapper.unmount()
  })

  it('shows a viewer the party but a disabled button and the reason, and no dialog', async () => {
    const { wrapper } = await detailPage(['viewer'])
    const button = wrapper.get('[data-testid="disband-open"]')
    expect(button.attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-testid="disband-role-note"]').text()).toContain('live_ops')
    expect(wrapper.find('[data-testid="disband-dialog"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('notes that an offline player is still in their party', async () => {
    // Make Tobias offline in the detail the dialog reads.
    server.use(
      http.get(`/api/admin/session/players/${TOBIAS}`, () =>
        HttpResponse.json({
          player_id: TOBIAS,
          display_name: 'Tobias',
          discriminator: 51,
          created_at: '2026-09-01T00:00:00Z',
          name_changed_at: null,
          ext: {},
          status: 'offline',
          last_seen_at: null,
          session_started_at: null,
          party: {
            id: 'pty-01',
            state: 'idle',
            members: [
              { player_id: TOBIAS, display_name: 'Tobias', discriminator: 51, status: 'offline' },
              { player_id: MIKA, display_name: 'Mika', discriminator: 42, status: 'in_game' },
            ],
          },
          match: null,
          client_release: null,
        }),
      ),
    )
    const { wrapper } = await detailPage(['live_ops'], TOBIAS)
    await openDialog(wrapper)
    expect(wrapper.get('[data-testid="disband-offline"]').text()).toContain('offline')
    expect(wrapper.find('[data-testid="disband-submit"]').exists()).toBe(true)
    wrapper.unmount()
  })
})

describe('the row action on the player list', () => {
  const list = (roles: string[]) => setup(roles, PlayersView, '/players')

  function rowFor(wrapper: VueWrapper, name: string) {
    const row = wrapper.findAll('tbody tr').find((candidate) => candidate.text().includes(name))
    if (row === undefined) throw new Error(`no row for ${name}`)
    return row
  }

  it('offers Open to everyone and Disband party only to live_ops, only for a player in a party', async () => {
    const liveOps = await list(['live_ops'])
    expect(
      rowFor(liveOps.wrapper, 'Mika#0042').find('[data-testid="player-disband"]').exists(),
    ).toBe(true)
    expect(
      rowFor(liveOps.wrapper, 'Dara#0003').find('[data-testid="player-disband"]').exists(),
    ).toBe(false)
    expect(rowFor(liveOps.wrapper, 'Dara#0003').find('[data-testid="player-open"]').exists()).toBe(
      true,
    )
    liveOps.wrapper.unmount()

    const viewer = await list(['viewer'])
    expect(viewer.wrapper.find('[data-testid="player-disband"]').exists()).toBe(false)
    expect(viewer.wrapper.find('[data-testid="player-open"]').exists()).toBe(true)
    viewer.wrapper.unmount()
  })

  it('shows who is in a party', async () => {
    const { wrapper } = await list(['viewer'])
    expect(rowFor(wrapper, 'Mika#0042').text()).toContain('In a party')
    expect(rowFor(wrapper, 'Dara#0003').text()).not.toContain('In a party')
    wrapper.unmount()
  })

  it('disbands from the row, and the list stops showing the party', async () => {
    const { wrapper } = await list(['live_ops'])
    await rowFor(wrapper, 'Mika#0042').get('[data-testid="player-disband"]').trigger('click')
    await flushPromises()
    await flushPromises()
    await wrapper.get('[data-testid="disband-reason"]').setValue(REASON)
    await wrapper.get('[data-testid="disband-submit"]').trigger('click')
    await flushPromises()
    await flushPromises()

    expect(wrapper.find('[data-testid="disband-result"]').exists()).toBe(true)
    // The list is read again, so the row no longer shows a party.
    expect(rowFor(wrapper, 'Mika#0042').text()).not.toContain('In a party')
    expect(rowFor(wrapper, 'Mika#0042').find('[data-testid="player-disband"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('the disband call', () => {
  it('holds the reason to 8 to 500 characters, as Session does', () => {
    expect(disbandReasonProblem('')).toContain('at least 8')
    expect(disbandReasonProblem('1234567')).toContain('at least 8')
    expect(disbandReasonProblem('12345678')).toBeNull()
    expect(disbandReasonProblem('x'.repeat(500))).toBeNull()
    expect(disbandReasonProblem('x'.repeat(501))).toContain('500')
    // Counted in characters, not bytes, and not padded by spaces.
    expect(disbandReasonProblem('        ')).toContain('at least 8')
    expect(disbandReasonProblem('パーティーを解散する')).toBeNull()
  })

  it('reads the refusals it is asked about', () => {
    const stale = new ApiError({
      status: 409,
      code: 'stale_party',
      message: 'm',
      requestId: null,
      details: { current_member_count: 4 },
    })
    expect(isStaleParty(stale)).toBe(true)
    expect(currentMemberCount(stale)).toBe(4)
    const gone = new ApiError({
      status: 404,
      code: 'party_not_found',
      message: 'm',
      requestId: null,
    })
    expect(isPartyGone(gone)).toBe(true)
    expect(isStaleParty(gone)).toBe(false)
    expect(currentMemberCount(gone)).toBeNull()
  })

  it('refuses a second disband of the same party, as Session does', async () => {
    await disbandParty('pty-01', { reason: REASON, expectedMemberCount: 2 })
    await expect(
      disbandParty('pty-01', { reason: REASON, expectedMemberCount: 2 }),
    ).rejects.toMatchObject({ code: 'party_not_found' })
  })
})
