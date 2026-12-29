import { mount } from '@vue/test-utils'
import { h } from 'vue'
import { describe, expect, it } from 'vitest'

import { Dialog, FormField, SelectInput, StatusBadge, TextArea, TextInput } from '@/components/ui'

/**
 * The shared form pieces and the badge. What is worth pinning is the contract a
 * page relies on without looking: the label points at the control, a hint and an
 * error are announced with it, `v-model` works on every control, a status always
 * has text, and a dialog cannot be dismissed while a request is in flight.
 */

describe('StatusBadge', () => {
  it('renders its text, so the status never rests on colour alone', () => {
    const wrapper = mount(StatusBadge, { props: { status: 'warn' }, slots: { default: 'draft' } })
    expect(wrapper.text()).toBe('draft')
    expect(wrapper.classes()).toContain('badge--warn')
  })

  it('is neutral unless told otherwise, and can be small', () => {
    const wrapper = mount(StatusBadge, { props: { small: true }, slots: { default: 'root' } })
    expect(wrapper.classes()).toContain('badge--neutral')
    expect(wrapper.classes()).toContain('badge--small')
  })

  it.each(['ok', 'warn', 'danger', 'info', 'neutral'] as const)('has a %s variant', (status) => {
    const wrapper = mount(StatusBadge, { props: { status }, slots: { default: status } })
    expect(wrapper.classes()).toContain(`badge--${status}`)
  })
})

describe('FormField', () => {
  function field(props: Record<string, unknown>) {
    return mount(FormField, {
      props: { label: 'Reason', ...props },
      slots: {
        default: (slot: { id: string; describedBy?: string; invalid: boolean }) =>
          h('input', {
            id: slot.id,
            'aria-describedby': slot.describedBy,
            'aria-invalid': slot.invalid ? 'true' : undefined,
          }),
      },
    })
  }

  it('points the label at the control', () => {
    const wrapper = field({})
    const input = wrapper.get('input')
    expect(input.attributes('id')).toBeTruthy()
    expect(wrapper.get('label').attributes('for')).toBe(input.attributes('id'))
  })

  it('announces the hint with the control', () => {
    const wrapper = field({ hint: 'Shown in the audit log.' })
    const hint = wrapper.get('.field__hint')
    expect(wrapper.get('input').attributes('aria-describedby')).toBe(hint.attributes('id'))
    expect(hint.text()).toBe('Shown in the audit log.')
  })

  it('announces an error as well as the hint, and marks the control invalid', () => {
    const wrapper = field({ hint: 'Why it matters.', error: 'A reason is required.' })
    const input = wrapper.get('input')

    const described = (input.attributes('aria-describedby') ?? '').split(' ')
    expect(described).toContain(wrapper.get('.field__hint').attributes('id'))
    expect(described).toContain(wrapper.get('.field__error').attributes('id'))
    expect(input.attributes('aria-invalid')).toBe('true')
    expect(wrapper.get('.field__error').text()).toBe('A reason is required.')
    expect(wrapper.get('.field__error').attributes('aria-live')).toBe('polite')
  })

  it('shows no error, and no invalid mark, for an empty or null error', () => {
    for (const error of [undefined, null, '']) {
      const wrapper = field({ error })
      expect(wrapper.find('.field__error').exists()).toBe(false)
      expect(wrapper.get('input').attributes('aria-invalid')).toBeUndefined()
      expect(wrapper.get('input').attributes('aria-describedby')).toBeUndefined()
    }
  })

  it('says a field is required to everyone, not only to those who see the asterisk', () => {
    const wrapper = field({ required: true })
    expect(wrapper.get('.field__required').attributes('aria-hidden')).toBe('true')
    expect(wrapper.text()).toContain('(required)')
  })

  it('gives each field in a page its own ids', () => {
    // ids are counted per app, so two fields have to share one to be compared.
    const Page = {
      components: { FormField },
      template: `
        <div>
          <FormField label="One" v-slot="{ id }"><input :id="id" /></FormField>
          <FormField label="Two" v-slot="{ id }"><input :id="id" /></FormField>
        </div>`,
    }
    const inputs = mount(Page).findAll('input')
    expect(inputs).toHaveLength(2)
    expect(inputs[0].attributes('id')).not.toBe(inputs[1].attributes('id'))
  })
})

describe('TextInput, TextArea and SelectInput', () => {
  it('bind v-model and carry the shared control class', async () => {
    const input = mount(TextInput, { props: { modelValue: 'a' } })
    expect(input.get('input').classes()).toContain('ds-control')
    expect(input.get('input').element.value).toBe('a')
    await input.get('input').setValue('b')
    expect(input.emitted('update:modelValue')?.at(-1)).toEqual(['b'])

    const area = mount(TextArea, { props: { modelValue: 'x' } })
    expect(area.get('textarea').classes()).toContain('ds-control')
    await area.get('textarea').setValue('y')
    expect(area.emitted('update:modelValue')?.at(-1)).toEqual(['y'])

    const select = mount(SelectInput, {
      props: { modelValue: 'dev' },
      slots: {
        default: () => [
          h('option', { value: 'dev' }, 'dev'),
          h('option', { value: 'live' }, 'live'),
        ],
      },
    })
    expect(select.get('select').classes()).toContain('ds-control')
    await select.get('select').setValue('live')
    expect(select.emitted('update:modelValue')?.at(-1)).toEqual(['live'])
  })

  it('pass native attributes through to the element', () => {
    const input = mount(TextInput, {
      props: { modelValue: '' },
      attrs: { type: 'email', placeholder: 'you@example.com', 'data-testid': 'email' },
    })
    const element = input.get('input')
    expect(element.attributes('type')).toBe('email')
    expect(element.attributes('placeholder')).toBe('you@example.com')
    expect(element.attributes('data-testid')).toBe('email')
  })
})

describe('Dialog', () => {
  const IonModal = {
    props: ['isOpen', 'backdropDismiss', 'keyboardClose'],
    emits: ['didDismiss'],
    template:
      '<div class="modal" :data-open="isOpen" :data-backdrop="backdropDismiss" :data-keyboard="keyboardClose"><slot /></div>',
  }
  const stubs = { IonModal, IonHeader: true, IonToolbar: true, IonTitle: true }

  function dialog(props: Record<string, unknown>, slots: Record<string, unknown> = {}) {
    return mount(Dialog, {
      props: { open: true, title: 'Roll back', ...props },
      slots: { default: () => h('p', 'Body'), ...slots } as never,
      global: { stubs: { ...stubs }, renderStubDefaultSlot: true },
    })
  }

  it('renders its body and an actions row only when it has actions', () => {
    const plain = dialog({})
    expect(plain.text()).toContain('Body')
    expect(plain.find('.ds-dialog__footer').exists()).toBe(false)

    const withActions = dialog({}, { actions: () => h('button', 'Confirm') })
    expect(withActions.get('.ds-dialog__footer').text()).toBe('Confirm')
  })

  it('takes its size from a class the stylesheet sets the width from', () => {
    expect(dialog({}).classes()).toContain('ds-dialog--md')
    expect(dialog({ size: 'sm' }).classes()).toContain('ds-dialog--sm')
    expect(dialog({ size: 'lg' }).classes()).toContain('ds-dialog--lg')
  })

  it('can be dismissed by the backdrop and Escape when idle', () => {
    const wrapper = dialog({})
    expect(wrapper.get('.modal').attributes('data-backdrop')).toBe('true')
    expect(wrapper.get('.modal').attributes('data-keyboard')).toBe('true')
  })

  it('cannot be dismissed while a request is in flight', () => {
    const wrapper = dialog({ busy: true })
    expect(wrapper.get('.modal').attributes('data-backdrop')).toBe('false')
    expect(wrapper.get('.modal').attributes('data-keyboard')).toBe('false')
  })

  it('asks to close when Ionic dismisses it, and leaves the decision to the page', async () => {
    const wrapper = dialog({})
    await wrapper.getComponent(IonModal).vm.$emit('didDismiss')
    expect(wrapper.emitted('close')).toHaveLength(1)
  })
})
