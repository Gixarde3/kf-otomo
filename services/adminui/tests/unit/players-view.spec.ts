import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { http, HttpResponse } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it } from 'vitest'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'

import { resetClient } from '@/api/client'
import { server } from '@/mocks/server'
import PlayersView from '@/views/players/PlayersView.vue'

/**
 * The player list: every state it can be in, and the search.
 */

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: { template: '<button v-bind="$attrs"><slot /></button>' },
}

const MIKA = '0a7e0000-0000-4000-8000-000000000001'

async function mountView(path = '/players'): Promise<{ wrapper: VueWrapper; router: Router }> {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/players', component: PlayersView },
      { path: '/players/:id', component: { template: '<div />' } },
    ],
  })
  await router.push(path)
  await router.isReady()
  const wrapper = mount(PlayersView, {
    global: { plugins: [router], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return { wrapper, router }
}

function names(wrapper: VueWrapper): string[] {
  return wrapper.findAll('[data-testid="player-link"]').map((link) => link.text())
}

beforeEach(() => {
  setActivePinia(createPinia())
  resetClient()
})

describe('the players list', () => {
  it('lists the first page, with presence, and offers more', async () => {
    const { wrapper } = await mountView()
    expect(names(wrapper)).toHaveLength(50)
    expect(wrapper.find('[data-testid="players-more"]').exists()).toBe(true)
    const mika = wrapper.findAll('tr').find((row) => row.text().includes('Mika#0042'))
    expect(mika?.text()).toContain('In game')
    const dara = wrapper.findAll('tr').find((row) => row.text().includes('Dara#0003'))
    expect(dara?.text()).toContain('Offline')
    expect(dara?.text()).toContain('Not online now')
    // The link goes to the detail page.
    expect(wrapper.find(`a[href="/players/${MIKA}"]`).exists()).toBe(true)
    wrapper.unmount()
  })

  it('appends the next page on Load more and then stops offering it', async () => {
    const { wrapper } = await mountView()
    await wrapper.get('[data-testid="players-more"]').trigger('click')
    await flushPromises()
    expect(names(wrapper)).toHaveLength(57)
    expect(new Set(names(wrapper)).size).toBe(57)
    expect(wrapper.find('[data-testid="players-more"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('searches by the API query and keeps it in the URL', async () => {
    const { wrapper, router } = await mountView()
    await wrapper.get('[data-testid="players-search"]').setValue('mik')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    await flushPromises()
    expect(router.currentRoute.value.query).toEqual({ q: 'mik' })
    expect(names(wrapper)).toEqual(['Mika#0042'])
    wrapper.unmount()
  })

  it('filters by status', async () => {
    const { wrapper } = await mountView('/players?status=in_game')
    expect(names(wrapper)).toEqual(['Mika#0042'])
    wrapper.unmount()
  })

  it('opens the player when an id is searched for, instead of searching', async () => {
    const { wrapper, router } = await mountView()
    await wrapper.get('[data-testid="players-search"]').setValue(` ${MIKA} `)
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(router.currentRoute.value.path).toBe(`/players/${MIKA}`)
    wrapper.unmount()
  })

  it('shows the empty state for a search that matches nothing, with a way back', async () => {
    const { wrapper } = await mountView('/players?q=zzzz')
    expect(wrapper.text()).toContain('No players found')
    expect(wrapper.text()).toContain('Nothing matches this search')
    expect(wrapper.find('.data-table').exists()).toBe(false)
    expect(wrapper.findAll('button').map((b) => b.text())).toContain('Clear')
    wrapper.unmount()
  })

  it('says so when there are no players at all', async () => {
    server.use(
      http.get('/api/admin/session/players', () =>
        HttpResponse.json({ items: [], next_cursor: null }),
      ),
    )
    const { wrapper } = await mountView()
    expect(wrapper.text()).toContain('No player has signed in to this environment yet.')
    wrapper.unmount()
  })

  it('does not read a short, empty page with a cursor as the end of the list', async () => {
    server.use(
      http.get('/api/admin/session/players', () =>
        HttpResponse.json({ items: [], next_cursor: 'more' }),
      ),
    )
    const { wrapper } = await mountView('/players?status=away')
    expect(wrapper.find('[data-testid="players-short-page"]').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('No players found')
    expect(wrapper.find('[data-testid="players-more"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('shows only the refusal on a 403', async () => {
    server.use(
      http.get('/api/admin/session/players', () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'secret words', request_id: 'req_403' } },
          { status: 403 },
        ),
      ),
    )
    const { wrapper } = await mountView()
    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('secret words')
    expect(wrapper.text()).not.toContain('No players found')
    expect(wrapper.find('.data-table').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows a failure with a retry that works', async () => {
    let fail = true
    server.use(
      http.get('/api/admin/session/players', () =>
        fail
          ? HttpResponse.json(
              { error: { code: 'internal', message: 'boom', request_id: 'req_500' } },
              { status: 500 },
            )
          : HttpResponse.json({ items: [], next_cursor: null }),
      ),
    )
    const { wrapper } = await mountView()
    expect(wrapper.text()).toContain('That did not work.')
    expect(wrapper.text()).toContain('req_500')
    fail = false
    const retry = wrapper.findAll('button').find((b) => b.text() === 'Try again')
    await retry?.trigger('click')
    await flushPromises()
    expect(wrapper.text()).not.toContain('That did not work.')
    wrapper.unmount()
  })

  it('shows the loading state first', async () => {
    server.use(http.get('/api/admin/session/players', () => new Promise<Response>(() => undefined)))
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/players', component: PlayersView }],
    })
    await router.push('/players')
    await router.isReady()
    const wrapper = mount(PlayersView, {
      global: { plugins: [router], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
    })
    await flushPromises()
    expect(wrapper.find('[data-testid="state-loading"]').exists()).toBe(true)
    wrapper.unmount()
  })
})
