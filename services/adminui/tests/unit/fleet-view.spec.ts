import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { HttpResponse, http } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'

import { setAccessToken } from '@/api/client'
import { resetFleetMock } from '@/mocks/fleet'
import { server } from '@/mocks/server'
import { useSessionStore } from '@/stores/session'
import FleetView from '@/views/dashboard/FleetView.vue'

/**
 * The Fleet page against the fixture API: every region with its state in words, each node's status
 * chip and warnings, the single-region state on a control plane without the fleet service, and the
 * admin-only actions (a token shown once, a removal that asks for the region's id).
 */

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonButton: { template: '<button v-bind="$attrs"><slot /></button>' },
  IonSpinner: true,
  IonModal: { props: ['isOpen'], template: '<div v-if="isOpen"><slot /></div>' },
  IonTitle: true,
  IonButtons: true,
}

async function mountView(roles: string[]): Promise<VueWrapper> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'acct', name: 'Caller', roles }
  store.status = 'authenticated'
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/dashboard/fleet', name: 'dashboard-fleet', component: { template: '<div />' } },
    ],
  })
  await router.push('/dashboard/fleet')
  await router.isReady()
  const wrapper = mount(FleetView, {
    global: { plugins: [router, pinia], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return wrapper
}

beforeEach(() => {
  setAccessToken('test-token')
  resetFleetMock()
})

afterEach(() => {
  setAccessToken(null)
})

describe('FleetView', () => {
  it('shows the jurisdiction and every region with its state in words', async () => {
    const wrapper = await mountView(['viewer'])
    expect(wrapper.get('[data-testid="fleet-head"]').text()).toContain('Core')
    expect(wrapper.get('[data-testid="fleet-region-state-west-1"]').text()).toBe('Active')
    expect(wrapper.get('[data-testid="fleet-region-state-south-1"]').text()).toBe(
      'Not enrolled yet',
    )
    expect(wrapper.get('[data-testid="fleet-region-east-1"]').text()).toContain('region_offline')
    wrapper.unmount()
  })

  it('labels each node in words and lists its warnings, version drift included', async () => {
    const wrapper = await mountView(['viewer'])
    expect(wrapper.get('[data-testid="fleet-node-status-west-1-node-1"]').text()).toBe('Online')
    expect(wrapper.get('[data-testid="fleet-node-status-east-1-node-1"]').text()).toBe('Offline')
    const drift = wrapper.get('[data-testid="fleet-node-warnings-west-1-node-2"]').text()
    expect(drift).toContain('version_drift')
    expect(drift).toContain('v1.3.2')
    expect(wrapper.get('[data-testid="fleet-region-west-1"]').text()).toContain('1 busy, 3 ready')
    wrapper.unmount()
  })

  it('says "Single region" on a control plane without the fleet service', async () => {
    server.use(
      http.get('/api/admin/fleet', () =>
        HttpResponse.json(
          { error: { code: 'not_available', message: 'not here', request_id: 'x' } },
          { status: 404 },
        ),
      ),
    )
    const wrapper = await mountView(['admin'])
    expect(wrapper.get('[data-testid="fleet-single-region"]').text()).toContain('Single region')
    expect(wrapper.find('[data-testid="fleet-add-region"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('offers no admin action to a viewer', async () => {
    const wrapper = await mountView(['viewer'])
    expect(wrapper.find('[data-testid="fleet-mint-west-1"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="fleet-remove-west-1"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="fleet-add-region"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows a minted token once, with the warning, and forgets it when closed', async () => {
    const wrapper = await mountView(['admin'])
    await wrapper.get('[data-testid="fleet-mint-west-1"]').trigger('click')
    await flushPromises()
    const panel = wrapper.get('[data-testid="fleet-token"]')
    expect(panel.text()).toContain('otomo-enrol-1.')
    expect(wrapper.get('[data-testid="fleet-token-warning"]').text()).toContain('shown once')
    await wrapper.get('[data-testid="fleet-token-close"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="fleet-token"]').exists()).toBe(false)
    expect(wrapper.html()).not.toContain('otomo-enrol-1.')
    wrapper.unmount()
  })

  it('adds a region from the form and lists it as not enrolled yet', async () => {
    const wrapper = await mountView(['admin'])
    await wrapper.get('[data-testid="fleet-new-id"]').setValue('north-1')
    await wrapper.get('[data-testid="fleet-new-label"]').setValue('North 1')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    await flushPromises()
    expect(wrapper.get('[data-testid="fleet-region-state-north-1"]').text()).toBe(
      'Not enrolled yet',
    )
    wrapper.unmount()
  })
})
