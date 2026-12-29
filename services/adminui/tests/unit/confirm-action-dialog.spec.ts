import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'

import ConfirmActionDialog from '@/admin/ConfirmActionDialog.vue'

/**
 * Friction scales with risk: a plain confirmation names the action on its button,
 * and a severe LIVE action adds type-to-confirm.
 */

const STUBS = {
  IonModal: { props: ['isOpen'], template: '<div v-if="isOpen"><slot /></div>' },
  IonHeader: true,
  IonToolbar: true,
  IonTitle: true,
  IonSpinner: true,
  IonButton: { template: '<button v-bind="$attrs"><slot /></button>' },
}

function mountDialog(props: Record<string, unknown> = {}) {
  return mount(ConfirmActionDialog, {
    props: {
      isOpen: true,
      title: 'Restart gateway on LIVE?',
      confirmLabel: 'Restart gateway',
      ...props,
    },
    global: { stubs: STUBS },
  })
}

describe('ConfirmActionDialog', () => {
  it('labels the confirm button with the action, never OK', () => {
    const wrapper = mountDialog({ message: 'Players are disconnected for about 10 seconds.' })
    expect(wrapper.get('[data-testid="confirm-dialog-confirm"]').text()).toBe('Restart gateway')
    expect(wrapper.text()).not.toMatch(/\bOK\b/)
    expect(wrapper.get('[data-testid="confirm-dialog-message"]').text()).toContain('disconnected')
  })

  it('has no typed gate unless asked for one', () => {
    const wrapper = mountDialog()
    expect(wrapper.find('[data-testid="confirm-dialog-typed"]').exists()).toBe(false)
    expect(
      wrapper.get('[data-testid="confirm-dialog-confirm"]').attributes('disabled'),
    ).toBeUndefined()
  })

  it('locks the action until the word is typed exactly', async () => {
    const wrapper = mountDialog({ requireText: 'live' })
    const confirm = wrapper.get('[data-testid="confirm-dialog-confirm"]')
    expect(wrapper.text()).toContain('Type live to confirm')
    expect(confirm.attributes('disabled')).toBeDefined()

    await wrapper.get('[data-testid="confirm-dialog-typed"]').setValue('liv')
    expect(confirm.attributes('disabled')).toBeDefined()
    await confirm.trigger('click')
    expect(wrapper.emitted('confirm')).toBeUndefined()

    await wrapper.get('[data-testid="confirm-dialog-typed"]').setValue('LIVE')
    expect(confirm.attributes('disabled')).toBeDefined()

    await wrapper.get('[data-testid="confirm-dialog-typed"]').setValue('live')
    expect(confirm.attributes('disabled')).toBeUndefined()
    await confirm.trigger('click')
    expect(wrapper.emitted('confirm')).toHaveLength(1)
  })

  it('starts locked again the next time it opens', async () => {
    const wrapper = mountDialog({ requireText: 'live' })
    await wrapper.get('[data-testid="confirm-dialog-typed"]').setValue('live')
    await wrapper.setProps({ isOpen: false })
    await wrapper.setProps({ isOpen: true })
    expect(
      (wrapper.get('[data-testid="confirm-dialog-typed"]').element as HTMLInputElement).value,
    ).toBe('')
    expect(
      wrapper.get('[data-testid="confirm-dialog-confirm"]').attributes('disabled'),
    ).toBeDefined()
  })

  it('does not confirm while a request is in flight', async () => {
    const wrapper = mountDialog({ pending: true })
    await wrapper.get('[data-testid="confirm-dialog-confirm"]').trigger('click')
    expect(wrapper.emitted('confirm')).toBeUndefined()
  })
})
