import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'
import { HttpResponse, http } from 'msw'
import { describe, expect, it } from 'vitest'

import { server } from '@/mocks/server'
import { useSessionStore } from '@/stores/session'
import NamespaceListView from '@/views/config/NamespaceListView.vue'

/**
 * The namespace list's role gating and its URL-backed search.
 *
 * Ionic is stubbed: the interesting logic is which cells are links and which
 * controls exist for a role, and the browser rendering is the e2e suite's job.
 * The rows come from the shared fixture API, so the names are the real ones.
 */

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: true,
}

async function mountList(
  roles: string[],
  extraStubs: Record<string, unknown> = {},
): Promise<{ wrapper: VueWrapper; router: Router }> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'

  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/config', name: 'config-namespaces', component: NamespaceListView },
      {
        path: '/config/namespaces/:namespace',
        name: 'config-namespace-editor',
        component: { template: '<div />' },
      },
      {
        path: '/config/namespaces/:name/schema',
        name: 'config-namespace-schema',
        component: { template: '<div />' },
      },
    ],
  })
  await router.push('/config')
  await router.isReady()

  const wrapper = mount(NamespaceListView, {
    global: {
      plugins: [router, pinia],
      stubs: { ...IONIC_STUBS, CreateNamespaceDialog: true, ...extraStubs },
      renderStubDefaultSlot: true,
    },
  })
  await flushPromises()
  return { wrapper, router }
}

function rows(wrapper: VueWrapper) {
  return wrapper.findAll('.data-table__row')
}

describe('NamespaceListView role gating', () => {
  it('lets a viewer read the list, with the editor link, but no Create', async () => {
    const { wrapper } = await mountList(['viewer'])

    expect(rows(wrapper).length).toBeGreaterThan(0)
    // The editor route is `viewer`: a viewer follows the name to a read-only
    // editor, so the link is rendered for them too.
    expect(wrapper.findAll('a.namespaces__name').length).toBeGreaterThan(0)
    // The viewer-read schema page is linked as well.
    expect(wrapper.findAll('a.namespaces__schema').length).toBeGreaterThan(0)
    // Creating a namespace is an admin write, so it stays hidden.
    expect(wrapper.find('[data-testid="create-namespace"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('opens the schema page from its link, not the editor the row click goes to', async () => {
    const { wrapper, router } = await mountList(['viewer'])

    await wrapper.get('a.namespaces__schema').trigger('click')
    await flushPromises()

    expect(router.currentRoute.value.name).toBe('config-namespace-schema')
    wrapper.unmount()
  })

  it('shows an admin the editor link and the Create control', async () => {
    const { wrapper } = await mountList(['admin'])

    expect(wrapper.findAll('a.namespaces__name').length).toBeGreaterThan(0)
    expect(wrapper.find('[data-testid="create-namespace"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('shows live_ops the editor link but not Create', async () => {
    const { wrapper } = await mountList(['live_ops'])

    expect(wrapper.findAll('a.namespaces__name').length).toBeGreaterThan(0)
    expect(wrapper.find('[data-testid="create-namespace"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('NamespaceListView search', () => {
  it('filters by name and keeps the term in the URL', async () => {
    const { wrapper, router } = await mountList(['admin'])
    const before = rows(wrapper).length

    await wrapper.get('[data-testid="namespace-search"]').setValue('presentation')
    await flushPromises()

    expect(router.currentRoute.value.query.q).toBe('presentation')
    const filtered = rows(wrapper)
    expect(filtered.length).toBeGreaterThan(0)
    expect(filtered.length).toBeLessThan(before)
    expect(filtered.every((row) => row.text().includes('presentation'))).toBe(true)
    wrapper.unmount()
  })

  it('reads the term back out of the URL on the way in', async () => {
    const pinia = createPinia()
    setActivePinia(pinia)
    const store = useSessionStore()
    store.user = { id: 'usr_test', name: 'Test Operator', roles: ['admin'] }
    store.status = 'authenticated'

    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/config', name: 'config-namespaces', component: NamespaceListView }],
    })
    await router.push('/config?q=weapons')
    await router.isReady()

    const wrapper = mount(NamespaceListView, {
      global: {
        plugins: [router, pinia],
        stubs: { ...IONIC_STUBS, CreateNamespaceDialog: true },
        renderStubDefaultSlot: true,
      },
    })
    await flushPromises()

    expect(wrapper.get<HTMLInputElement>('[data-testid="namespace-search"]').element.value).toBe(
      'weapons',
    )
    expect(rows(wrapper).every((row) => row.text().includes('weapons'))).toBe(true)
    wrapper.unmount()
  })
})

describe('NamespaceListView archiving', () => {
  // The confirm dialog is a real component here: its modal renders its slot when open and
  // its buttons are plain buttons, so the confirm and cancel clicks reach the page.
  const DIALOG_STUBS = {
    IonModal: { props: ['isOpen'], template: '<div v-if="isOpen"><slot /></div>' },
    IonButton: { template: '<button v-bind="$attrs"><slot /></button>' },
  }
  const mountAdmin = (roles: string[]) => mountList(roles, DIALOG_STUBS)

  /** Clicks the stubbed IonButton by its test id. */
  async function click(wrapper: VueWrapper, testId: string): Promise<void> {
    await wrapper.get(`[data-testid="${testId}"]`).trigger('click')
    await flushPromises()
  }

  it('offers Archive to an admin only, and never to a viewer or live_ops', async () => {
    for (const roles of [['viewer'], ['live_ops']]) {
      const { wrapper } = await mountList(roles)
      expect(wrapper.find('[data-testid^="archive-namespace-"]').exists()).toBe(false)
      expect(wrapper.text()).not.toContain('Actions')
      wrapper.unmount()
    }

    const { wrapper } = await mountAdmin(['admin'])
    expect(wrapper.find('[data-testid="archive-namespace-balance.weapons"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('Actions')
    wrapper.unmount()
  })

  it('shows the Archived toggle to everyone, and asks the server for archived rows with it', async () => {
    const { wrapper } = await mountList(['viewer'])
    const toggle = wrapper.get<HTMLInputElement>('[data-testid="show-archived"]')
    expect(toggle.element.checked).toBe(false)
    expect(wrapper.find('[data-testid="namespace-archived-badge"]').exists()).toBe(false)
    wrapper.unmount()

    // An archived namespace exists, the default list hides it, the toggle reveals it.
    const { wrapper: admin, router } = await mountAdmin(['admin'])
    await click(admin, 'archive-namespace-balance.units')
    await admin.get('[data-testid="namespace-action-reason"]').setValue('sample data')
    await click(admin, 'namespace-action-confirm')
    expect(admin.find('[data-testid="archive-namespace-balance.units"]').exists()).toBe(false)
    expect(admin.text()).not.toContain('balance.units')

    await admin.get('[data-testid="show-archived"]').setValue(true)
    await flushPromises()
    expect(admin.find('[data-testid="namespace-archived-badge"]').exists()).toBe(true)
    expect(admin.get('[data-testid="namespace-archive-reason"]').text()).toContain('sample data')
    expect(admin.find('[data-testid="unarchive-namespace-balance.units"]').exists()).toBe(true)
    expect(router.currentRoute.value.query.archived).toBe('1')

    // Put it back so the rest of the file sees the original world.
    await click(admin, 'unarchive-namespace-balance.units')
    await click(admin, 'namespace-action-confirm')
    expect(admin.find('[data-testid="archive-namespace-balance.units"]').exists()).toBe(true)
    await admin.get('[data-testid="show-archived"]').setValue(false)
    await flushPromises()
    expect(router.currentRoute.value.query.archived).toBeUndefined()
    admin.unmount()
  })

  it('asks before archiving, and cancelling changes nothing', async () => {
    const { wrapper } = await mountAdmin(['admin'])
    await click(wrapper, 'archive-namespace-balance.units')

    expect(wrapper.get('[data-testid="confirm-dialog-message"]').text()).toContain('balance.units')
    const cancel = wrapper.findAll('button').find((button) => button.text() === 'Cancel')
    await cancel?.trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="confirm-dialog"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="archive-namespace-balance.units"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('keeps the dialog open and says why when the server refuses', async () => {
    server.use(
      http.post('/api/admin/config/namespaces/:ns/archive', () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'no', request_id: 'r1' } },
          { status: 403 },
        ),
      ),
    )
    const { wrapper } = await mountAdmin(['admin'])
    await click(wrapper, 'archive-namespace-balance.units')
    await click(wrapper, 'namespace-action-confirm')

    expect(wrapper.find('[data-testid="confirm-dialog"]').exists()).toBe(true)
    expect(wrapper.get('[role="alert"]').text()).not.toBe('')
    wrapper.unmount()
  })
})
