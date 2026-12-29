import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it } from 'vitest'
import { createMemoryHistory, createRouter } from 'vue-router'

import { resetClient } from '@/api/client'
import { formatDifference, formatP, formatValue } from '@/api/experiments'
import ExperimentResultsView from '@/views/liveops/ExperimentResultsView.vue'
import ExperimentsView from '@/views/liveops/ExperimentsView.vue'

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: { template: '<button v-bind="$attrs"><slot /></button>' },
}

async function mountAt(path: string): Promise<VueWrapper> {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/liveops/experiments', component: ExperimentsView },
      { path: '/liveops/experiments/:id', component: ExperimentResultsView },
    ],
  })
  await router.push(path)
  await router.isReady()
  const component = path === '/liveops/experiments' ? ExperimentsView : ExperimentResultsView
  const wrapper = mount(component, {
    global: { plugins: [router], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return wrapper
}

beforeEach(() => {
  setActivePinia(createPinia())
  resetClient()
})

describe('the experiments list', () => {
  it('lists each experiment in the release with its status and links to its results', async () => {
    const wrapper = await mountAt('/liveops/experiments')
    const links = wrapper.findAll('[data-testid="experiment-link"]')
    expect(links.map((l) => l.attributes('href'))).toEqual([
      '/liveops/experiments/onboarding_tips',
      '/liveops/experiments/price_test',
    ])
    expect(wrapper.text()).toContain('control (50%), tips (50%)')
    expect(wrapper.text()).toContain('2026-12-01 to 2026-12-29')
    wrapper.unmount()
  })
})

describe('the results page', () => {
  it('shows the decision, the split check first, and each comparison as Session computed it', async () => {
    const wrapper = await mountAt('/liveops/experiments/onboarding_tips')
    expect(wrapper.get('[data-testid="experiment-decision"]').text()).toContain('Conclusive early')
    expect(wrapper.get('[data-testid="experiment-srm"]').text()).toContain(
      'The split matches the weights',
    )
    const metrics = wrapper.findAll('[data-testid="experiment-metric"]')
    expect(metrics).toHaveLength(2)
    expect(metrics[0].text()).toContain('+10.0 pts')
    expect(metrics[0].text()).toContain('+7.1 pts to +12.9 pts')
    expect(metrics[0].text()).toContain('(conclusive)')
    expect(wrapper.get('[data-testid="experiment-sample-size"]').text()).toContain(
      '1,374 per variant',
    )
    expect(metrics[1].text()).toContain('not for averages')
    expect(metrics[0].classes()).not.toContain('exp--greyed')
    wrapper.unmount()
  })

  it('warns before any metric when the split is broken and greys the metrics', async () => {
    const wrapper = await mountAt('/liveops/experiments/price_test')
    expect(wrapper.get('[data-testid="experiment-decision"]').text()).toContain('Do not read')
    expect(wrapper.get('[role="alert"]').text()).toContain('Mismatch')
    expect(wrapper.get('[data-testid="experiment-metric"]').classes()).toContain('exp--greyed')
    expect(wrapper.get('[data-testid="experiment-sample-size"]').text()).toContain('not reached')
    wrapper.unmount()
  })

  it('says so when the release has no such experiment', async () => {
    const wrapper = await mountAt('/liveops/experiments/missing')
    expect(wrapper.find('[data-testid="experiment-decision"]').exists()).toBe(false)
    expect(wrapper.text().length).toBeGreaterThan(0)
    wrapper.unmount()
  })
})

describe('formatting', () => {
  it('shows rates as percentages and differences in points, and never a p of zero', () => {
    expect(formatValue('proportion', 0.305)).toBe('30.5%')
    expect(formatValue('mean', 3.14159)).toBe('3.14')
    expect(formatDifference('proportion', -0.021)).toBe('-2.1 pts')
    expect(formatDifference('mean', 0.5)).toBe('+0.50')
    expect(formatP(0)).toBe('< 0.0001')
    expect(formatP(0.04321)).toBe('0.0432')
  })
})
