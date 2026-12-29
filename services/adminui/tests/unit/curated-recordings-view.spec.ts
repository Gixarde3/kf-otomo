import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { http, HttpResponse } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it } from 'vitest'
import { createMemoryHistory, createRouter } from 'vue-router'

import { resetClient } from '@/api/client'
import { server } from '@/mocks/server'
import { useSessionStore } from '@/stores/session'
import CuratedRecordingsView from '@/views/content/CuratedRecordingsView.vue'

/**
 * The Curated recordings page in each state it can be in: opt-in and empty, with rules and
 * live status, a viewer who can read but not edit, a deployment without the namespace, and
 * the staged-changes bar that saves through the Config draft.
 */

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: { template: '<button v-bind="$attrs"><slot /></button>' },
  IonModal: {
    props: ['isOpen'],
    template: '<div v-if="isOpen" class="modal"><slot /></div>',
  },
}

const DRAFT_URL = '/api/admin/config/namespaces/patch.curation/draft'

const RULE = {
  name: 'highlights',
  enabled: true,
  window: '6h',
  refresh: '3h',
  limit: 20,
  filters: [{ tag: { equals: 'featured' } }],
  order: { meta: 'score', direction: 'desc' },
}

function draftBody(lists: unknown[], revision = 4) {
  return {
    namespace: 'patch.curation',
    document: { lists },
    revision,
    base_version: 1,
    updated_by: 'usr_admin',
    updated_by_name: 'Ana Ruiz',
    updated_at: '2026-11-04T08:00:00Z',
  }
}

async function mountPage(roles: string[]): Promise<VueWrapper> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'

  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/content/recordings', component: CuratedRecordingsView },
      { path: '/config/releases/:channel/compose', component: { template: '<div />' } },
    ],
  })
  await router.push('/content/recordings')
  await router.isReady()
  const wrapper = mount(CuratedRecordingsView, {
    attachTo: document.body,
    global: { plugins: [pinia, router], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return wrapper
}

function withDraft(lists: unknown[], revision = 4): void {
  server.use(http.get(DRAFT_URL, () => HttpResponse.json(draftBody(lists, revision))))
}

beforeEach(() => {
  resetClient()
  document.body.innerHTML = ''
})

describe('the opt-in empty state', () => {
  it('explains what curation does and how to start, and offers the first rule to an editor', async () => {
    withDraft([])
    const wrapper = await mountPage(['live_ops'])
    const empty = wrapper.get('[data-testid="curation-empty"]')
    expect(empty.text()).toContain('Curated recordings are off')
    expect(empty.text()).toContain('Nothing is computed until you add a rule')
    expect(empty.text()).toContain('Preview it')
    expect(wrapper.find('[data-testid="add-first-rule"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="staged-bar"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('tells a viewer how to start without offering to', async () => {
    withDraft([])
    const wrapper = await mountPage(['viewer'])
    expect(wrapper.get('[data-testid="curation-empty"]').text()).toContain('live ops role')
    expect(wrapper.find('[data-testid="add-first-rule"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('with rules', () => {
  it('lists each rule with its window, refresh, size and what live is doing', async () => {
    withDraft([
      RULE,
      { name: 'mode-a', enabled: false, window: '1d', refresh: '1h', limit: 10, filters: [] },
      { name: 'unpublished', enabled: true, window: '30m', refresh: '5m', limit: 5, filters: [] },
    ])
    const wrapper = await mountPage(['live_ops'])
    const rows = wrapper.findAll('tbody tr')
    expect(rows).toHaveLength(3)

    expect(rows[0].text()).toContain('highlights')
    expect(rows[0].text()).toContain('6 hours')
    expect(rows[0].text()).toContain('3 hours')
    expect(rows[0].text()).toContain('20')
    expect(rows[0].text()).toContain('Serving')
    // "Holds" is the live snapshot's size from the fixture status.
    expect(rows[0].findAll('td')[7].text()).toBe('3')
    expect(rows[0].findAll('td')[6].text()).not.toBe('-')

    expect(rows[1].text()).toContain('1 day')
    expect(rows[1].text()).toContain('Disabled')
    expect(rows[1].findAll('td')[6].text()).toBe('-')

    // In the draft but not on live.
    expect(rows[2].text()).toContain('30 minutes')
    expect(rows[2].text()).toContain('Not published')
    wrapper.unmount()
  })

  it('shows the enabled toggle as a switch with an accessible name', async () => {
    withDraft([RULE])
    const wrapper = await mountPage(['live_ops'])
    const toggle = wrapper.get('[data-testid="rule-toggle"]')
    expect(toggle.attributes('role')).toBe('switch')
    expect(toggle.attributes('aria-label')).toBe('Disable highlights')
    expect((toggle.element as HTMLInputElement).checked).toBe(true)
    wrapper.unmount()
  })

  it('stages a toggle as an unsaved change, and discards it', async () => {
    withDraft([RULE])
    const wrapper = await mountPage(['live_ops'])
    expect(wrapper.find('[data-testid="staged-bar"]').exists()).toBe(false)

    await wrapper.get('[data-testid="rule-toggle"]').setValue(false)
    expect(wrapper.get('[data-testid="staged-bar"]').text()).toContain('1 unsaved change')
    expect(wrapper.text()).toContain('Nothing is saved or published yet')

    await wrapper.get('[data-testid="discard-changes"]').trigger('click')
    expect(wrapper.find('[data-testid="staged-bar"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows a viewer the rules without any way to change them', async () => {
    withDraft([RULE])
    const wrapper = await mountPage(['viewer'])
    expect(wrapper.find('[data-testid="add-rule"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="rule-remove"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="rule-edit"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="rule-view"]').exists()).toBe(true)
    expect((wrapper.get('[data-testid="rule-toggle"]').element as HTMLInputElement).disabled).toBe(
      true,
    )
    wrapper.unmount()
  })

  it('says so when live status cannot be read, and still shows the draft', async () => {
    withDraft([RULE])
    server.use(
      http.get('/api/admin/patch/curation', () =>
        HttpResponse.json(
          { error: { code: 'internal', message: 'down', request_id: 'r1' } },
          { status: 500 },
        ),
      ),
    )
    const wrapper = await mountPage(['live_ops'])
    expect(wrapper.find('[data-testid="status-unavailable"]').exists()).toBe(true)
    expect(wrapper.findAll('tbody tr')).toHaveLength(1)
    expect(wrapper.text()).toContain('Not published')
    wrapper.unmount()
  })

  it('lists the rules Patch could not run, with their paths', async () => {
    withDraft([RULE])
    server.use(
      http.get('/api/admin/patch/curation', () =>
        HttpResponse.json({
          loaded: true,
          version: 2,
          load_error: null,
          rules: [
            {
              name: 'highlights',
              enabled: true,
              state: 'error',
              rule: RULE,
              errors: [
                {
                  path: 'lists[0].name',
                  message: '"highlights" is also a list in patch.curated; a list has one owner',
                },
              ],
              computed_at: null,
              size: null,
              next_refresh_at: null,
            },
          ],
        }),
      ),
    )
    const wrapper = await mountPage(['live_ops'])
    expect(wrapper.get('[data-testid="live-errors"]').text()).toContain('patch.curated')
    expect(wrapper.get('[data-testid="live-errors"]').text()).toContain('lists[0].name')
    expect(wrapper.findAll('tbody tr')[0].text()).toContain('Error')
    wrapper.unmount()
  })
})

describe('when the page cannot be shown', () => {
  it('names a deployment that has not been seeded', async () => {
    server.use(
      http.get(DRAFT_URL, () =>
        HttpResponse.json(
          { error: { code: 'not_found', message: 'no such namespace', request_id: 'r' } },
          { status: 404 },
        ),
      ),
    )
    const wrapper = await mountPage(['live_ops'])
    expect(wrapper.get('[data-testid="curation-missing"]').text()).toContain('config seed')
    wrapper.unmount()
  })

  it('shows a refusal as a refusal, never as an empty page', async () => {
    server.use(
      http.get(DRAFT_URL, () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'no', request_id: 'r' } },
          { status: 403 },
        ),
      ),
    )
    const wrapper = await mountPage(['viewer'])
    expect(wrapper.text()).toContain('do not have access')
    expect(wrapper.find('[data-testid="curation-empty"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows a failure with a retry', async () => {
    server.use(
      http.get(DRAFT_URL, () =>
        HttpResponse.json(
          { error: { code: 'internal', message: 'boom', request_id: 'r' } },
          { status: 500 },
        ),
      ),
    )
    const wrapper = await mountPage(['live_ops'])
    expect(wrapper.text()).toContain('Try again')
    wrapper.unmount()
  })
})

describe('saving', () => {
  it('saves a staged rule as a change set against the revision it read, then offers a version', async () => {
    withDraft([RULE], 7)
    let sent: { base_revision: number; changes: unknown[] } | null = null
    server.use(
      http.patch(DRAFT_URL, async ({ request }) => {
        sent = (await request.json()) as typeof sent
        return HttpResponse.json({
          ...draftBody([{ ...RULE, enabled: false }], 8),
          saves: [],
        })
      }),
    )
    const wrapper = await mountPage(['live_ops'])
    await wrapper.get('[data-testid="rule-toggle"]').setValue(false)
    await wrapper.get('[data-testid="save-draft"]').trigger('click')
    await flushPromises()
    await flushPromises()

    expect(sent).not.toBeNull()
    expect(sent!.base_revision).toBe(7)
    expect(sent!.changes).toEqual([
      { op: 'set', path: ['lists', 0, 'enabled'], was: true, value: false },
    ])
    expect(wrapper.find('[data-testid="staged-bar"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="publish-steps"]').text()).toContain('Draft saved')
    expect(wrapper.find('[data-testid="create-version"]').exists()).toBe(true)
    // Publishing is a later step, through the composer.
    expect(wrapper.find('[data-testid="publish-dev"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('does not save a draft Config refuses, and shows why', async () => {
    withDraft([RULE])
    server.use(
      http.post('/api/admin/config/namespaces/patch.curation/draft/validate', () =>
        HttpResponse.json({
          valid: false,
          errors: [{ pointer: '/lists/0/limit', message: 'must be <= 500' }],
        }),
      ),
    )
    let patched = false
    server.use(
      http.patch(DRAFT_URL, () => {
        patched = true
        return HttpResponse.json(draftBody([]))
      }),
    )
    const wrapper = await mountPage(['live_ops'])
    await wrapper.get('[data-testid="rule-toggle"]').setValue(false)
    await wrapper.get('[data-testid="save-draft"]').trigger('click')
    await flushPromises()
    expect(patched).toBe(false)
    expect(wrapper.get('[data-testid="staged-bar"]').text()).toContain('/lists/0/limit')
    wrapper.unmount()
  })

  it('opens the editor from a row and previews through the Patch route', async () => {
    withDraft([RULE])
    const wrapper = await mountPage(['live_ops'])
    await wrapper.get('[data-testid="rule-edit"]').trigger('click')
    await flushPromises()
    expect((wrapper.get('[data-testid="rule-name"]').element as HTMLInputElement).value).toBe(
      'highlights',
    )
    await wrapper.get('[data-testid="preview-button"]').trigger('click')
    await flushPromises()
    await flushPromises()
    expect(wrapper.get('[data-testid="preview-count"]').text()).toContain('4 recordings')
    const rows = wrapper.get('[data-testid="rule-preview"]').findAll('tbody tr')
    // The fourth featured recording has a text score, so it sorts after the numbered ones.
    expect(rows.map((r) => r.text().slice(0, 8))).toEqual([
      'rec-0001',
      'rec-0004',
      'rec-0002',
      'rec-0007',
    ])
    expect(rows[0].text()).toContain('featured')
    expect(rows[0].text()).toContain('score: 930')
    wrapper.unmount()
  })
})
