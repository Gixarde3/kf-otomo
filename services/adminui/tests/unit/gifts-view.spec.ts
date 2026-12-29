import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { http, HttpResponse } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createMemoryHistory, createRouter } from 'vue-router'

import { campaignProblems, parsePlayerIds, describeContents, openedShare } from '@/api/gifts'
import { resetClient } from '@/api/client'
import { clearToasts } from '@/composables/useToast'
import { resetGiftCampaignsMock } from '@/mocks/giftCampaigns'
import { server } from '@/mocks/server'
import { useSessionStore } from '@/stores/session'
import GiftsView from '@/views/economy/GiftsView.vue'

/**
 * The Gifts page: the campaign list, sending a gift to a list or to everyone, and cancelling one.
 * The environment is mocked because LIVE adds the type-to-confirm gate.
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

async function mountView(roles: string[], path = '/economy/gifts'): Promise<VueWrapper> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/economy/gifts', component: GiftsView },
      { path: '/:pathMatch(.*)*', component: { template: '<div />' } },
    ],
  })
  await router.push(path)
  await router.isReady()
  const wrapper = mount(GiftsView, {
    global: { plugins: [router, pinia], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return wrapper
}

beforeEach(() => {
  resetClient()
  clearToasts()
  resetGiftCampaignsMock()
  env.environment = 'dev'
})

describe('the gift helpers', () => {
  it('reads a pasted list of ids however it was pasted', () => {
    const parsed = parsePlayerIds(
      `"${MIKA}", ${MIKA.toUpperCase()}\n0a7e0000-0000-4000-8000-000000000002; not-an-id`,
    )
    expect(parsed.ids).toEqual([MIKA, '0a7e0000-0000-4000-8000-000000000002'])
    expect(parsed.duplicates).toBe(1)
    expect(parsed.invalid).toEqual(['not-an-id'])
  })

  it('names what the form still needs', () => {
    const now = Date.parse('2026-11-28T00:00:00Z')
    const base = {
      title: 'Thanks',
      message: '',
      kind: 'gift',
      class: 'gift.compensation.small',
      audience: 'all' as const,
      playerIds: [],
      existingOnly: true,
      startsAt: '',
      endsAt: '2026-11-29T00:00:00Z',
      reason: 'maintenance',
    }
    const none = parsePlayerIds('')
    expect(campaignProblems(base, none, now)).toEqual({})
    expect(campaignProblems({ ...base, title: ' ' }, none, now).title).toBeDefined()
    expect(campaignProblems({ ...base, reason: '' }, none, now).reason).toBeDefined()
    expect(campaignProblems({ ...base, endsAt: '2026-11-27T00:00:00Z' }, none, now).window).toBe(
      'The end is in the past.',
    )
    expect(
      campaignProblems({ ...base, endsAt: '2027-06-01T00:00:00Z' }, none, now).window,
    ).toContain('90 days')
    expect(campaignProblems({ ...base, audience: 'players' }, none, now).players).toBe(
      'Paste at least one player id.',
    )
    expect(
      campaignProblems({ ...base, audience: 'players' }, parsePlayerIds('nope'), now).players,
    ).toContain('not a player id')
  })

  it('describes contents and the opened share', () => {
    expect(describeContents([{ currency: '', item: 'resource.water_essence', amount: 20 }])).toBe(
      '20 Water essence',
    )
    expect(openedShare({ delivered: 0, opened: 0 })).toBeNull()
    expect(openedShare({ delivered: 412, opened: 377 })).toBe(92)
  })
})

describe('the gifts page', () => {
  it('lists the current campaigns with how far they got, and hides sending from a viewer', async () => {
    const wrapper = await mountView(['viewer'])
    const rows = wrapper.findAll('tbody tr')
    expect(rows).toHaveLength(1)
    expect(rows[0].text()).toContain('Thanks for waiting out the maintenance')
    expect(rows[0].text()).toContain('Everyone already playing')
    expect(rows[0].text()).toContain('412 / 377 (92%)')
    expect(rows[0].text()).toContain('Sending')
    expect(wrapper.find('[data-testid="gifts-send"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('sends a gift to everyone: preview, one-sentence review, then the new row', async () => {
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="gifts-send"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="gift-title"]').setValue('Sorry for the downtime')
    await wrapper.get('[data-testid="gift-message"]').setValue('Here are some essences.')
    expect(wrapper.get('[data-testid="gift-preview"]').text()).toContain('Sorry for the downtime')
    expect(wrapper.get('[data-testid="gift-preview"]').text()).toContain('Water essence')
    await wrapper.get('[data-testid="gift-review-open"]').trigger('click')
    await flushPromises()
    // The reason is required before the review opens.
    expect(wrapper.find('[data-testid="gift-review"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('A reason is required')
    await wrapper.get('[data-testid="gift-reason"]').setValue('maintenance ran long')
    await wrapper.get('[data-testid="gift-review-open"]').trigger('click')
    await flushPromises()
    const summary = wrapper.get('[data-testid="gift-review-summary"]').text()
    expect(summary).toContain('Every player who already had an account when it starts')
    expect(summary).toContain('"Sorry for the downtime"')
    expect(wrapper.find('[data-testid="gift-live-gate"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="gift-send"]').text()).toBe('Send to everyone')
    await wrapper.get('[data-testid="gift-send"]').trigger('click')
    await flushPromises()
    await flushPromises()
    const rows = wrapper.findAll('tbody tr')
    expect(rows).toHaveLength(2)
    expect(rows[0].text()).toContain('Sorry for the downtime')
    expect(wrapper.get('[data-testid="gift-detail"]').text()).toContain('maintenance ran long')
    wrapper.unmount()
  })

  it('opens with players from a player page and shows an unknown id as the server names it', async () => {
    const ghost = '0a7e0000-0000-4000-8000-0000000000ff'
    const wrapper = await mountView(['live_ops'], `/economy/gifts?players=${MIKA},${ghost}`)
    expect(
      (wrapper.get('[data-testid="gift-audience-players"]').element as HTMLInputElement).checked,
    ).toBe(true)
    expect((wrapper.get('[data-testid="gift-players"]').element as HTMLTextAreaElement).value).toBe(
      `${MIKA}\n${ghost}`,
    )
    await wrapper.get('[data-testid="gift-title"]').setValue('For you')
    await wrapper.get('[data-testid="gift-reason"]').setValue('ticket 12')
    await wrapper.get('[data-testid="gift-review-open"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="gift-review-summary"]').text()).toContain(
      '2 players you listed',
    )
    await wrapper.get('[data-testid="gift-send"]').trigger('click')
    await flushPromises()
    await flushPromises()
    expect(wrapper.get('[data-testid="gift-failure"]').text()).toContain(ghost)
    wrapper.unmount()
  })

  it('on LIVE waits for the environment word before sending', async () => {
    env.environment = 'live'
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="gifts-send"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="gift-title"]').setValue('Thanks')
    await wrapper.get('[data-testid="gift-reason"]').setValue('r')
    await wrapper.get('[data-testid="gift-review-open"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="gift-live-gate"]').text()).toContain('every player on live')
    expect(wrapper.get('[data-testid="gift-send"]').attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="gift-live-confirm"]').setValue('live')
    expect(wrapper.get('[data-testid="gift-send"]').attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('cancels a campaign with a reason and reports what was taken back', async () => {
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="gifts-row"]').trigger('click')
    await flushPromises()
    const submit = wrapper.get('[data-testid="gift-cancel-submit"]')
    expect(submit.attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="gift-cancel-reason"]').setValue('wrong class')
    await wrapper.get('[data-testid="gift-cancel-submit"]').trigger('click')
    await flushPromises()
    await flushPromises()
    const detail = wrapper.get('[data-testid="gift-detail"]').text()
    expect(detail).toContain('Cancelled')
    expect(detail).toContain('35 taken back')
    expect(wrapper.find('[data-testid="gift-cancel"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('explains how to configure a gift kind when there is none', async () => {
    server.use(http.get('/api/admin/economy/gift-options', () => HttpResponse.json({ kinds: [] })))
    const wrapper = await mountView(['live_ops'])
    expect(wrapper.get('[data-testid="gifts-no-kind"]').text()).toContain('player_claim')
    expect(wrapper.get('[data-testid="gifts-send"]').attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })
})
