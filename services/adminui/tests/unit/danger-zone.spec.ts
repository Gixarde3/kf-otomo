import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'

import DangerZone from '@/components/ui/DangerZone.vue'

describe('DangerZone', () => {
  it('is a labelled region with its own heading and the actions inside', () => {
    const wrapper = mount(DangerZone, {
      slots: { default: '<div data-testid="row">Restart</div>' },
    })
    const zone = wrapper.get('[data-testid="danger-zone"]')
    expect(zone.attributes('aria-labelledby')).toBe('danger-zone-title')
    expect(wrapper.get('#danger-zone-title').text()).toBe('Danger zone')
    expect(wrapper.get('[data-testid="row"]').text()).toBe('Restart')
  })

  it('takes a different title', () => {
    const wrapper = mount(DangerZone, { props: { title: 'Wipe data' } })
    expect(wrapper.get('#danger-zone-title').text()).toBe('Wipe data')
  })
})
