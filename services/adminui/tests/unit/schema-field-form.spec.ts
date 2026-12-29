import { mount } from '@vue/test-utils'
import { defineComponent, h } from 'vue'
import { describe, expect, it } from 'vitest'

import { helpFor, isReadOnly, labelAndUnit } from '@/config/controls'
import type { FormField } from '@/config/presentation'
import SchemaField from '@/config/SchemaField.vue'

/**
 * Principle 6, forms with many fields: a readable label with the raw key beside
 * it, units as a suffix, inline help, a marked edited value with "was / default",
 * and a read-only field that does not look editable.
 */

const IonInputStub = defineComponent({
  name: 'IonInput',
  inheritAttrs: false,
  props: { modelValue: { type: [String, Number], default: '' } },
  emits: ['update:modelValue'],
  setup(props, { emit, attrs, slots }) {
    return () =>
      h('div', { class: 'ion-input-stub' }, [
        h('input', {
          'aria-label': attrs['aria-label'] as string,
          readonly: attrs.readonly as boolean,
          value: props.modelValue,
          onInput: (event: Event) =>
            emit('update:modelValue', (event.target as HTMLInputElement).value),
        }),
        slots.default?.(),
      ])
  },
})

const STUBS = {
  IonInput: IonInputStub,
  IonNote: true,
  IonText: { template: '<div><slot /></div>' },
  IonSelect: true,
  IonSelectOption: true,
  IonToggle: true,
  IonButton: true,
}

function field(name: string, schema: Record<string, unknown>, required = false): FormField {
  return {
    name,
    label: typeof schema.title === 'string' ? schema.title : name,
    required,
    schema,
  }
}

function mountField(f: FormField, value: unknown, extra: Record<string, unknown> = {}) {
  return mount(SchemaField, {
    props: { field: f, pointer: `/${f.name}`, value, ...extra },
    global: { stubs: STUBS },
  })
}

describe('labelAndUnit', () => {
  it('reads x-unit, then unit, from the schema', () => {
    expect(labelAndUnit({ 'x-unit': 'ms' }, 'Delay')).toEqual({ label: 'Delay', unit: 'ms' })
    expect(labelAndUnit({ unit: 's' }, 'Cooldown')).toEqual({ label: 'Cooldown', unit: 's' })
  })

  it('takes a trailing (unit) from the title and strips it from the label', () => {
    expect(labelAndUnit({}, 'Range (m)')).toEqual({ label: 'Range', unit: 'm' })
  })

  it('leaves a long parenthesis alone: that is the title, not a unit', () => {
    expect(labelAndUnit({}, 'Mode (advanced settings)')).toEqual({
      label: 'Mode (advanced settings)',
      unit: null,
    })
  })

  it('has no unit when the schema gives none', () => {
    expect(labelAndUnit({}, 'Name')).toEqual({ label: 'Name', unit: null })
  })

  it('reads help and read-only from the schema', () => {
    expect(helpFor({ description: '  Rounds in a magazine. ' })).toBe('Rounds in a magazine.')
    expect(helpFor({ description: '' })).toBeNull()
    expect(isReadOnly({ readOnly: true })).toBe(true)
    expect(isReadOnly({})).toBe(false)
  })
})

describe('SchemaField, a scalar', () => {
  const range = field('range', {
    type: 'number',
    title: 'Range (m)',
    description: 'Effective range before damage falls off.',
    default: 20,
  })

  it('puts the label, then the raw key beside it, on one line', () => {
    const wrapper = mountField(field('moveSpeed', { type: 'number', title: 'Move speed' }), 1)
    const head = wrapper.get('.field__head')
    expect(head.get('.field__label').text()).toBe('Move speed')
    expect(head.get('.field__key').text()).toBe('moveSpeed')
  })

  it('does not repeat a key that is only the label in lower case', () => {
    const wrapper = mountField(field('name', { type: 'string', title: 'Name' }), 'x')
    expect(wrapper.find('.field__key').exists()).toBe(false)
  })

  it('shows the unit as a suffix and strips it from the label', () => {
    const wrapper = mountField(range, 18.5)
    expect(wrapper.get('.field__label').text()).toBe('Range')
    expect(wrapper.get('.field__suffix').text()).toBe('m')
  })

  it('shows the description as always-visible inline help', () => {
    const wrapper = mountField(range, 18.5)
    expect(wrapper.get('.field__help').text()).toBe('Effective range before damage falls off.')
    expect(wrapper.find('[title]').exists()).toBe(false)
  })

  it('does not mark an unchanged value', () => {
    const wrapper = mountField(range, 18.5, { compare: true, baseline: 18.5 })
    expect(wrapper.classes()).not.toContain('field--edited')
    expect(wrapper.find('[data-testid="field-was"]').exists()).toBe(false)
  })

  it('marks an edited value and says what it was and the default', () => {
    const wrapper = mountField(range, 25, { compare: true, baseline: 18.5 })
    expect(wrapper.classes()).toContain('field--edited')
    expect(wrapper.get('[data-testid="field-was"]').text()).toBe('was 18.5 · default 20')
  })

  it('says only "was" when the schema has no default', () => {
    const wrapper = mountField(field('name', { type: 'string' }), 'Ranger', {
      compare: true,
      baseline: 'Arc Rifle',
    })
    expect(wrapper.get('[data-testid="field-was"]').text()).toBe('was Arc Rifle')
  })

  it('says "not set" when the saved document did not have the field', () => {
    const wrapper = mountField(range, 5, { compare: true, baseline: undefined })
    expect(wrapper.get('[data-testid="field-was"]').text()).toContain('was not set')
  })

  it('compares nothing unless asked to (a cell editor has no saved value)', () => {
    const wrapper = mountField(range, 25, { baseline: 18.5 })
    expect(wrapper.classes()).not.toContain('field--edited')
  })

  it('marks a nested property of an object, comparing against its own saved value', () => {
    const limits = field('limits', {
      type: 'object',
      properties: { cap: { type: 'integer', title: 'Cap' } },
    })
    const wrapper = mountField(limits, { cap: 5 }, { compare: true, baseline: { cap: 3 } })
    expect(wrapper.get('.field--edited [data-testid="field-was"]').text()).toBe('was 3')
  })

  it('tags a read-only field and makes its input read-only', () => {
    const wrapper = mountField(
      field('id', { type: 'string', title: 'Weapon ID', readOnly: true }),
      'k1',
    )
    expect(wrapper.classes()).toContain('field--readonly')
    expect(wrapper.get('[data-testid="field-readonly"]').text()).toBe('read-only')
    expect(wrapper.get('input').attributes('readonly')).toBeDefined()
  })

  it('lays containers out full width and scalars as grid cells', () => {
    const table = field('rows', {
      type: 'array',
      items: { type: 'object', properties: { a: { type: 'string' } } },
    })
    expect(mountField(table, []).classes()).toContain('field--wide')
    expect(mountField(range, 1).classes()).not.toContain('field--wide')
  })
})
