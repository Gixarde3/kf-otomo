/* eslint-disable vue/one-component-per-file -- several small local stubs share this test file. */
import { mount, type VueWrapper } from '@vue/test-utils'
import { defineComponent, h } from 'vue'
import { describe, expect, it } from 'vitest'

import type { FormField } from '@/config/presentation'
import SchemaField from '@/config/SchemaField.vue'

/**
 * Nested objects as fieldsets (design/17, UI-25): each property is the same
 * field control, the object is emitted whole, and past the depth limit the
 * container is raw JSON again.
 */

const IonInputStub = defineComponent({
  name: 'IonInput',
  inheritAttrs: false,
  props: {
    modelValue: { type: [String, Number], default: '' },
  },
  emits: ['update:modelValue'],
  setup(props, { emit, attrs }) {
    return () =>
      h('input', {
        'aria-label': attrs['aria-label'] as string,
        value: props.modelValue,
        onInput: (event: Event) =>
          emit('update:modelValue', (event.target as HTMLInputElement).value),
      })
  },
})

const RawJsonEditorStub = defineComponent({
  name: 'RawJsonEditor',
  props: { modelValue: { type: String, default: '' } },
  setup(props) {
    return () => h('textarea', { 'data-testid': 'raw-editor', value: props.modelValue })
  },
})

const field: FormField = {
  name: 'limits',
  label: 'Limits',
  required: false,
  schema: {
    type: 'object',
    properties: {
      title: { type: 'string', title: 'Title' },
      cap: { type: 'integer', title: 'Cap' },
    },
  },
}

function mountField(value: unknown, depth = 0): VueWrapper {
  return mount(SchemaField, {
    props: { field, pointer: '/limits', value, depth },
    global: {
      stubs: {
        IonInput: IonInputStub,
        IonItem: { template: '<div><slot /></div>' },
        IonNote: true,
        IonText: { template: '<div><slot /></div>' },
        RawJsonEditor: RawJsonEditorStub,
      },
    },
  })
}

describe('SchemaField with an object', () => {
  it('draws one control per property inside a labelled fieldset', () => {
    const wrapper = mountField({ title: 'x', cap: 3 })
    // The label, with the raw key beside it on the same line.
    expect(wrapper.find('fieldset legend .field__label').text()).toBe('Limits')
    expect(wrapper.find('fieldset legend .field__key').text()).toBe('limits')
    expect(wrapper.find('input[aria-label="Title"]').exists()).toBe(true)
    expect(wrapper.find('input[aria-label="Cap"]').exists()).toBe(true)
  })

  it('emits the whole object with one property changed', async () => {
    const wrapper = mountField({ title: 'x', cap: 3 })
    await wrapper.find('input[aria-label="Title"]').setValue('y')
    expect(wrapper.emitted('update:value')?.[0]?.[0]).toEqual({ title: 'y', cap: 3 })
  })

  it('leaves an optional object out once its last property is emptied', async () => {
    const wrapper = mountField({ title: 'x' })
    await wrapper.find('input[aria-label="Title"]').setValue('')
    expect(wrapper.emitted('update:value')?.[0]?.[0]).toBeUndefined()
  })

  it('shows only the issues about the object itself, not its children', () => {
    const wrapper = mount(SchemaField, {
      props: {
        field,
        pointer: '/limits',
        value: {},
        issues: [
          { pointer: '/limits', message: 'has an unknown property' },
          { pointer: '/limits/cap', message: 'must be an integer' },
        ],
      },
      global: {
        stubs: {
          IonInput: IonInputStub,
          IonItem: { template: '<div><slot /></div>' },
          IonNote: true,
          IonText: { template: '<div class="text"><slot /></div>' },
          RawJsonEditor: RawJsonEditorStub,
        },
      },
    })
    const messages = wrapper.findAll('.field__message').map((node) => node.text())
    expect(messages.filter((text) => text.includes('unknown property'))).toHaveLength(1)
    expect(messages.filter((text) => text.includes('must be an integer'))).toHaveLength(1)
  })

  it('falls back to raw JSON past the depth limit', () => {
    const wrapper = mountField({ title: 'x' }, 4)
    expect(wrapper.find('fieldset').exists()).toBe(false)
    expect(wrapper.find('[data-testid="raw-editor"]').exists()).toBe(true)
  })
})
