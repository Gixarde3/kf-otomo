import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it } from 'vitest'
import { createMemoryHistory, createRouter } from 'vue-router'

import { resetClient } from '@/api/client'
import { clearToasts } from '@/composables/useToast'
import { useSessionStore } from '@/stores/session'
import ClientUpdateView from '@/views/liveops/ClientUpdateView.vue'

/**
 * The client update page against the fixture API.
 *
 * The fixture seeds `live` with a real gate and `dev` with none, so one page is exercised
 * both ways. What is pinned: who can change what, that a bad form cannot be published,
 * and that the preview shows the operator a store button with nothing to open as the
 * dead end it is. The preview is debounced, so tests wait past it rather than faking
 * timers around the mock server.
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

async function mountView(roles: string[], channel: string): Promise<VueWrapper> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'

  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/liveops/client-update', component: ClientUpdateView },
      { path: '/:pathMatch(.*)*', component: { template: '<div />' } },
    ],
  })
  await router.push(`/liveops/client-update?channel=${channel}`)
  await router.isReady()

  const wrapper = mount(ClientUpdateView, {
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

beforeEach(() => {
  resetClient()
  clearToasts()
})

describe('the client update page', () => {
  it('shows the blocked card from the server preview, with the printed target', async () => {
    const wrapper = await mountView(['admin'], 'live')
    expect(wrapper.find('[data-testid="blocked-card"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="blocked-card-message"]').text()).not.toBe('')
    wrapper.unmount()
  })

  it('is read-only for a viewer: no publish controls, and it says so', async () => {
    const wrapper = await mountView(['viewer'], 'live')
    expect(wrapper.find('[data-testid="cu-readonly"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="cu-publish"]').exists()).toBe(false)
    // The rollback panel is shown so the viewer can see what exists, but cannot be used.
    expect(wrapper.find('[data-testid="cu-rollback"]').attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })

  it('lets live_ops edit the wording but locks the versions', async () => {
    const wrapper = await mountView(['live_ops'], 'live')
    expect(wrapper.find('[data-testid="cu-versions-locked"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="cu-publish"]').exists()).toBe(true)
    // Nothing changed yet, so nothing to publish.
    expect(wrapper.find('[data-testid="cu-publish"]').attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })

  it('does not let live_ops add the first gate to a channel with none', async () => {
    const wrapper = await mountView(['live_ops'], 'dev')
    expect(wrapper.find('[data-testid="cu-first-gate"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="cu-publish"]').attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })

  it('keeps Publish disabled while the form is invalid, and says why', async () => {
    const wrapper = await mountView(['admin'], 'live')
    await wrapper.get('[data-testid="cu-latest"]').setValue('not-a-version')
    await settle()
    expect(wrapper.find('[data-testid="cu-publish"]').attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-testid="cu-publish-hint"]').text()).toContain('Fix')
    expect(wrapper.find('[data-testid="cu-preview-invalid"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('warns when the button is a store link with nothing to open on the sample platform', async () => {
    const wrapper = await mountView(['admin'], 'live')
    await wrapper.get('[data-testid="cu-action-type"]').setValue('store')
    await settle()
    // The sample is a windows client, and the seeded gate has store links for ios and
    // android only, so the button has no target there.
    expect(wrapper.find('[data-testid="blocked-card-missing"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="blocked-card-nobutton"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('offers rollback to admins only, and says it moves the whole channel', async () => {
    const admin = await mountView(['admin'], 'live')
    expect(admin.find('[data-testid="cu-rollback"]').exists()).toBe(true)
    expect(admin.text()).toContain('moves the whole channel')
    admin.unmount()

    const liveOps = await mountView(['live_ops'], 'live')
    expect(liveOps.find('[data-testid="cu-rollback"]').attributes('disabled')).toBeDefined()
    liveOps.unmount()
  })
})

describe('switching channel with unsaved edits', () => {
  const channelOf = (wrapper: VueWrapper): unknown =>
    (wrapper.vm as unknown as { $route: { query: { channel?: string } } }).$route.query.channel

  it('asks before discarding them, and stays put when you cancel', async () => {
    const wrapper = await mountView(['admin'], 'live')
    await wrapper.get('[data-testid="cu-message-default"]').setValue('Edited, not published')
    await wrapper.get('[data-testid="cu-channel"]').setValue('staging')
    await flushPromises()

    expect(wrapper.find('[data-testid="cu-confirm-switch"]').exists()).toBe(true)
    expect(channelOf(wrapper)).toBe('live')

    await wrapper
      .findAll('button')
      .find((b) => b.text() === 'Cancel')
      ?.trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="cu-confirm-switch"]').exists()).toBe(false)
    expect(channelOf(wrapper)).toBe('live')
    expect(
      (wrapper.get('[data-testid="cu-message-default"]').element as HTMLTextAreaElement).value,
    ).toBe('Edited, not published')
    wrapper.unmount()
  })

  it('switches once the discard is confirmed', async () => {
    const wrapper = await mountView(['admin'], 'live')
    await wrapper.get('[data-testid="cu-message-default"]').setValue('Edited, not published')
    await wrapper.get('[data-testid="cu-channel"]').setValue('staging')
    await flushPromises()
    await wrapper.get('[data-testid="cu-confirm-switch"]').trigger('click')
    await settle()
    expect(channelOf(wrapper)).toBe('staging')
    wrapper.unmount()
  })

  it('switches straight away when there is nothing to lose', async () => {
    const wrapper = await mountView(['admin'], 'live')
    await wrapper.get('[data-testid="cu-channel"]').setValue('staging')
    await settle()
    expect(wrapper.find('[data-testid="cu-confirm-switch"]').exists()).toBe(false)
    expect(channelOf(wrapper)).toBe('staging')
    wrapper.unmount()
  })
})
