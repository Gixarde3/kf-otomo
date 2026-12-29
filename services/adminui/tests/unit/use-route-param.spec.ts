import { flushPromises, mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'
import { defineComponent, h } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'

import { useRouteParam } from '@/composables/useRouteParam'

describe('useRouteParam', () => {
  it('follows the parameter while it has a value and keeps it when the route moves on', async () => {
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [
        { path: '/players/:id', component: { template: '<div />' } },
        { path: '/economy/gifts', component: { template: '<div />' } },
      ],
    })
    await router.push('/players/a')
    await router.isReady()
    let seen: { value: string } | null = null
    const Probe = defineComponent({
      setup() {
        seen = useRouteParam('id')
        return () => h('div')
      },
    })
    mount(Probe, { global: { plugins: [router] } })
    expect(seen!.value).toBe('a')
    await router.push('/players/b')
    await flushPromises()
    expect(seen!.value).toBe('b')
    // A page kept alive in Ionic's stack sees the next page's route: the id must not turn empty.
    await router.push('/economy/gifts')
    await flushPromises()
    expect(seen!.value).toBe('b')
  })
})
