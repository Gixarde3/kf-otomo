import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { http, HttpResponse } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it } from 'vitest'
import { createMemoryHistory, createRouter } from 'vue-router'

import { resetClient } from '@/api/client'
import { clearToasts } from '@/composables/useToast'
import { server } from '@/mocks/server'
import { useSessionStore } from '@/stores/session'
import AnnouncementsView from '@/views/content/AnnouncementsView.vue'

/**
 * The announcements page against the fixture API.
 *
 * The fixture's `announcements` namespace holds one announcement in each state the page has
 * to draw (live, scheduled, expired, draft), with dates relative to when it loads. What is
 * pinned: the states and the player-like preview, who may edit, and the refusals the ticket
 * names: a body with markup, and a window that is already over.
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

async function mountView(roles: string[]): Promise<VueWrapper> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'

  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/content/announcements', component: AnnouncementsView },
      { path: '/:pathMatch(.*)*', component: { template: '<div />' } },
    ],
  })
  await router.push('/content/announcements')
  await router.isReady()

  const wrapper = mount(AnnouncementsView, {
    global: { plugins: [router, pinia], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return wrapper
}

beforeEach(() => {
  resetClient()
  clearToasts()
})

/** The table row whose title button reads `title`. */
function rowFor(wrapper: VueWrapper, title: string) {
  const row = wrapper.findAll('tbody tr').find((candidate) => candidate.text().includes(title))
  if (row === undefined) throw new Error(`no row for ${title}`)
  return row
}

async function openEditor(wrapper: VueWrapper): Promise<void> {
  await wrapper.get('[data-testid="add-announcement"]').trigger('click')
  await flushPromises()
}

async function fillEditor(
  wrapper: VueWrapper,
  fields: { id?: string; locale?: string; title?: string; body?: string },
): Promise<void> {
  if (fields.id !== undefined) await wrapper.get('[data-testid="ann-id"]').setValue(fields.id)
  if (fields.locale !== undefined) {
    await wrapper.get('[data-testid="ann-locale"]').setValue(fields.locale)
  }
  if (fields.title !== undefined) {
    await wrapper.get('[data-testid="ann-title"]').setValue(fields.title)
  }
  if (fields.body !== undefined) await wrapper.get('[data-testid="ann-body"]').setValue(fields.body)
}

describe('the announcements table', () => {
  it('shows each announcement with its state', async () => {
    const wrapper = await mountView(['live_ops'])

    expect(rowFor(wrapper, 'Welcome back').text()).toContain('Live')
    expect(rowFor(wrapper, 'A new season starts soon').text()).toContain('Scheduled')
    expect(rowFor(wrapper, 'Weekend event is over').text()).toContain('Expired')
    expect(rowFor(wrapper, 'Our store page looks different').text()).toContain('Draft')
    wrapper.unmount()
  })

  it('is read-only for a viewer: nothing to add, publish or remove, and it says View', async () => {
    const wrapper = await mountView(['viewer'])

    expect(wrapper.find('[data-testid="add-announcement"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="announcement-publish"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="announcement-remove"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="announcement-view"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('shows only the refusal when the gateway refuses the read', async () => {
    server.use(
      http.get('/api/admin/config/namespaces/announcements/draft', () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'no', request_id: 'req_1' } },
          { status: 403 },
        ),
      ),
    )
    const wrapper = await mountView(['viewer'])
    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="announcements-preview"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('says so when the deployment has no announcements namespace', async () => {
    server.use(
      http.get('/api/admin/config/namespaces/announcements/draft', () =>
        HttpResponse.json(
          { error: { code: 'not_found', message: 'no such namespace', request_id: 'req_2' } },
          { status: 404 },
        ),
      ),
    )
    const wrapper = await mountView(['live_ops'])
    expect(wrapper.find('[data-testid="announcements-missing"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="add-announcement"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('the player-like preview', () => {
  it('shows what a player sees now, and not a draft, a scheduled row or an expired one', async () => {
    const wrapper = await mountView(['live_ops'])
    const feed = wrapper.get('[data-testid="preview-feed"]').text()

    expect(feed).toContain('Welcome back')
    expect(feed).not.toContain('A new season starts soon')
    expect(feed).not.toContain('Weekend event is over')
    expect(feed).not.toContain('Our store page looks different')
    wrapper.unmount()
  })

  it('says why each other row is not shown', async () => {
    const wrapper = await mountView(['live_ops'])
    const hidden = wrapper.get('[data-testid="preview-hidden"]').text()

    expect(hidden).toContain('has not started yet')
    expect(hidden).toContain('window is over')
    expect(hidden).toContain('draft')
    wrapper.unmount()
  })

  it("reads in the player's language, falling back to English", async () => {
    const wrapper = await mountView(['live_ops'])
    await wrapper.get('[data-testid="preview-locale"]').setValue('ja')
    expect(wrapper.get('[data-testid="preview-feed"]').text()).toContain('おかえりなさい')

    await wrapper.get('[data-testid="preview-locale"]').setValue('fr')
    expect(wrapper.get('[data-testid="preview-feed"]').text()).toContain('Welcome back')
    wrapper.unmount()
  })

  it('previews the moment a scheduled announcement starts, and shows it then', async () => {
    const wrapper = await mountView(['live_ops'])
    const options = wrapper.findAll('[data-testid="preview-moment"] option')
    const start = options.find(
      (option) =>
        option.text().includes('A new season starts soon') && option.text().includes('starts'),
    )
    expect(start).toBeDefined()

    await wrapper.get('[data-testid="preview-moment"]').setValue(start?.attributes('value'))
    expect(wrapper.get('[data-testid="preview-feed"]').text()).toContain('A new season starts soon')

    const end = options.find(
      (option) =>
        option.text().includes('A new season starts soon') && option.text().includes('ends'),
    )
    await wrapper.get('[data-testid="preview-moment"]').setValue(end?.attributes('value'))
    // At its end it is gone again, as the game treats an end as exclusive; the row with no
    // window is still there.
    const afterEnd = wrapper.get('[data-testid="preview-feed"]').text()
    expect(afterEnd).not.toContain('A new season starts soon')
    expect(afterEnd).toContain('Welcome back')
    wrapper.unmount()
  })
})

describe('composing', () => {
  it('stages a new announcement, then saves the draft and offers the release steps', async () => {
    const wrapper = await mountView(['live_ops'])
    await openEditor(wrapper)
    await fillEditor(wrapper, {
      id: 'patch-notes',
      title: 'Patch 1.5',
      body: 'Fixes and balance changes.',
    })
    await wrapper.get('[data-testid="ann-state"]').setValue('published')
    await wrapper.get('[data-testid="ann-done"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="announcement-editor"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="staged-bar"]').text()).toContain('1 unsaved change')
    expect(rowFor(wrapper, 'Patch 1.5').text()).toContain('Live')

    await wrapper.get('[data-testid="save-draft"]').trigger('click')
    await flushPromises()
    await flushPromises()

    expect(wrapper.find('[data-testid="staged-bar"]').exists()).toBe(false)
    const steps = wrapper.get('[data-testid="publish-steps"]')
    expect(steps.text()).toContain('Draft saved')
    expect(steps.find('[data-testid="create-version"]').exists()).toBe(true)
    // The audit entry is reachable from here.
    expect(wrapper.get('[data-testid="audit-link"]').text()).toContain('audit log')
    wrapper.unmount()
  })

  it('previews an HTML body live as the game draws it, and notes what the game drops', async () => {
    const wrapper = await mountView(['live_ops'])
    await openEditor(wrapper)
    await fillEditor(wrapper, {
      id: 'html-news',
      title: 'Patch 1.3.2',
      body: '<h2>New</h2><p><strong>Gift box</strong> and <a href="https://x.test/">notes</a></p><script>alert(1)</script><marquee>hi</marquee><p>Tags: patch, event</p>',
    })
    const card = wrapper.get(
      '[data-testid="announcement-editor"] [data-testid="announcement-card"]',
    )
    expect(card.find('h2').text()).toBe('New')
    expect(card.find('strong').text()).toBe('Gift box')
    expect(card.find('a').attributes('href')).toBe('https://x.test/')
    expect(card.find('a').attributes('rel')).toContain('noopener')
    expect(card.find('script').exists()).toBe(false)
    expect(card.text()).not.toContain('alert')
    expect(card.findAll('[data-testid="announcement-card-tag"]').map((t) => t.text())).toEqual([
      'patch',
      'event',
    ])
    const notes = wrapper.get('[data-testid="ann-body-notes"]').text()
    expect(notes).toContain('<script>')
    expect(notes).toContain('<marquee>')
    // Markup is not an error: Done stages it.
    await wrapper.get('[data-testid="ann-done"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="staged-bar"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('refuses the same language of one announcement twice', async () => {
    const wrapper = await mountView(['live_ops'])
    await openEditor(wrapper)
    await fillEditor(wrapper, { id: 'welcome-back', locale: 'en', title: 'Again', body: 'Again.' })
    await wrapper.get('[data-testid="ann-done"]').trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('already has a en row')
    expect(wrapper.find('[data-testid="staged-bar"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('refuses an end before the start, under the field', async () => {
    const wrapper = await mountView(['live_ops'])
    await openEditor(wrapper)
    await fillEditor(wrapper, { id: 'window', title: 'Window', body: 'Body.' })
    await wrapper.get('[data-testid="ann-zone"]').setValue('UTC')
    await wrapper.get('[data-testid="ann-starts"]').setValue('2099-01-02T10:00')
    await wrapper.get('[data-testid="ann-ends"]').setValue('2099-01-02T09:00')
    await wrapper.get('[data-testid="ann-done"]').trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('It must end after it starts.')
    wrapper.unmount()
  })

  it('shows an expired window as not shown, with the reason, before it is saved', async () => {
    const wrapper = await mountView(['live_ops'])
    await openEditor(wrapper)
    await fillEditor(wrapper, { id: 'over', title: 'Over', body: 'Body.' })
    await wrapper.get('[data-testid="ann-state"]').setValue('published')
    await wrapper.get('[data-testid="ann-zone"]').setValue('UTC')
    await wrapper.get('[data-testid="ann-starts"]').setValue('2020-01-01T10:00')
    await wrapper.get('[data-testid="ann-ends"]').setValue('2020-01-02T10:00')

    const outcome = wrapper.get('[data-testid="ann-outcome"]').text()
    expect(outcome).toContain('Not shown')
    expect(outcome).toContain('window is over')

    // At its start it would have been shown: the preview can be read at the scheduled time.
    await wrapper.get('[data-testid="ann-moment"]').setValue('start')
    expect(wrapper.get('[data-testid="ann-outcome"]').text()).toContain('Players see this.')
    wrapper.unmount()
  })

  it('shows the UTC value saved for a time typed in another zone', async () => {
    const wrapper = await mountView(['live_ops'])
    await openEditor(wrapper)
    await wrapper.get('[data-testid="ann-zone"]').setValue('Asia/Singapore')
    await wrapper.get('[data-testid="ann-starts"]').setValue('2099-01-02T10:00')
    expect(wrapper.get('[data-testid="ann-utc"]').text()).toContain('2099-01-02 02:00 UTC')
    wrapper.unmount()
  })

  it('draws a plain body as text with its line breaks', async () => {
    const wrapper = await mountView(['live_ops'])
    const body = wrapper.get('[data-testid="announcement-body"]')
    expect(body.classes()).toContain('abody--plain')
    expect(body.element.children).toHaveLength(0)
    wrapper.unmount()
  })
})

describe('publishing and unpublishing', () => {
  it('marks a live row as a draft in the draft, and says nothing is released yet', async () => {
    const wrapper = await mountView(['live_ops'])
    await rowFor(wrapper, 'Welcome back')
      .get('[data-testid="announcement-unpublish"]')
      .trigger('click')

    expect(rowFor(wrapper, 'Welcome back').text()).toContain('Draft')
    expect(wrapper.get('[data-testid="staged-bar"]').text()).toContain(
      'Nothing is saved or published',
    )
    // It is gone from the preview feed, but only the draft changed.
    expect(wrapper.text()).toContain('A change reaches players only after')
    wrapper.unmount()
  })

  it('publishes a draft row', async () => {
    const wrapper = await mountView(['live_ops'])
    await rowFor(wrapper, 'Our store page looks different')
      .get('[data-testid="announcement-publish"]')
      .trigger('click')
    expect(rowFor(wrapper, 'Our store page looks different').text()).toContain('Live')
    wrapper.unmount()
  })

  it('offers the release steps after a save, and Release to live only to an admin', async () => {
    for (const [roles, offersLive] of [
      [['live_ops'], false],
      [['admin'], true],
    ] as const) {
      const wrapper = await mountView([...roles])
      await wrapper.get('[data-testid="announcement-unpublish"]').trigger('click')
      await wrapper.get('[data-testid="save-draft"]').trigger('click')
      await flushPromises()
      await flushPromises()
      await wrapper.get('[data-testid="create-version"]').trigger('click')
      await flushPromises()
      await wrapper.get('[data-testid="create-version-message"]').setValue('Unpublish welcome')
      await wrapper.get('[data-testid="create-version-submit"]').trigger('click')
      await flushPromises()
      await flushPromises()

      expect(wrapper.find('[data-testid="publish-dev"]').exists(), roles.join()).toBe(true)
      expect(wrapper.find('[data-testid="publish-staging"]').exists(), roles.join()).toBe(true)
      expect(wrapper.find('[data-testid="publish-live"]').exists(), roles.join()).toBe(offersLive)
      wrapper.unmount()
    }
  })
})

describe('opening a row and closing it again', () => {
  it('stages nothing when a scheduled row is opened and Done is pressed without a change', async () => {
    const wrapper = await mountView(['live_ops'])
    await rowFor(wrapper, 'A new season starts soon')
      .get('[data-testid="announcement-edit"]')
      .trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="ann-done"]').trigger('click')
    await flushPromises()

    // The times are the same instants, so they are kept as stored (converting would rewrite
    // `...:00Z` as `...:00.000Z` and show two changes nobody made).
    expect(wrapper.find('[data-testid="staged-bar"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('changes only the title when only the title is edited, leaving the window untouched', async () => {
    const wrapper = await mountView(['live_ops'])
    await rowFor(wrapper, 'A new season starts soon')
      .get('[data-testid="announcement-edit"]')
      .trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="ann-title"]').setValue('A new season starts soon!')
    await wrapper.get('[data-testid="ann-done"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="staged-bar"]').text()).toContain('1 unsaved change')
    wrapper.unmount()
  })

  it('does stage a change when a time really is moved', async () => {
    const wrapper = await mountView(['live_ops'])
    await rowFor(wrapper, 'A new season starts soon')
      .get('[data-testid="announcement-edit"]')
      .trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="ann-zone"]').setValue('UTC')
    await wrapper.get('[data-testid="ann-ends"]').setValue('2099-01-01T00:00')
    await wrapper.get('[data-testid="ann-done"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="staged-bar"]').exists()).toBe(true)
    wrapper.unmount()
  })
})

describe('a saved row the rules refuse', () => {
  const BAD = {
    namespace: 'announcements',
    document: {
      announcements: [
        {
          id: 'hand-written',
          locale: 'EN',
          title: 'Written in the namespace editor',
          body: 'The language tag has a capital.',
          published: true,
          starts_at: null,
          ends_at: null,
          order: 10,
        },
      ],
    },
    revision: 7,
    base_version: 1,
    updated_by: 'seed',
    updated_by_name: 'seed',
    updated_at: '2026-10-27T00:00:00Z',
  }

  it('can be corrected: its language is editable, where a good row keeps it locked', async () => {
    server.use(
      http.get('/api/admin/config/namespaces/announcements/draft', () => HttpResponse.json(BAD)),
    )
    const wrapper = await mountView(['live_ops'])
    expect(wrapper.find('[data-testid="row-invalid"]').exists()).toBe(true)

    await wrapper.get('[data-testid="announcement-edit"]').trigger('click')
    await flushPromises()
    expect((wrapper.get('[data-testid="ann-locale"]').element as HTMLInputElement).disabled).toBe(
      false,
    )
    // The id is fine, so it stays locked.
    expect((wrapper.get('[data-testid="ann-id"]').element as HTMLInputElement).disabled).toBe(true)

    await wrapper.get('[data-testid="ann-locale"]').setValue('en')
    await wrapper.get('[data-testid="ann-done"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="row-invalid"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('keeps id and language locked on a good row', async () => {
    const wrapper = await mountView(['live_ops'])
    await rowFor(wrapper, 'Welcome back').get('[data-testid="announcement-edit"]').trigger('click')
    await flushPromises()
    expect((wrapper.get('[data-testid="ann-id"]').element as HTMLInputElement).disabled).toBe(true)
    expect((wrapper.get('[data-testid="ann-locale"]').element as HTMLInputElement).disabled).toBe(
      true,
    )
    wrapper.unmount()
  })
})
