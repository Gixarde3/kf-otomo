import { mount, type VueWrapper } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'

import SchemaFieldList from '@/config/SchemaFieldList.vue'
import { COLUMN_TYPES, ROOT_TYPES, tableScope, type Schema, type Scope } from '@/config/schemaModel'

/**
 * Collapsing in the visual schema editor: a long list starts as a list of names, a
 * short one starts open, a collapsed row still says what its rules are and whether
 * any is broken, and a new field opens for its rules to be set.
 */

function columns(count: number): Record<string, unknown> {
  return Object.fromEntries(
    Array.from({ length: count }, (_, index) => [`c${index}`, { type: 'integer' }]),
  )
}

function units(columnCount: number): Schema {
  return {
    type: 'object',
    properties: {
      rows: {
        type: 'array',
        'x-otomo-key': 'c0',
        items: { type: 'object', properties: columns(columnCount) },
      },
    },
  }
}

function mountList(schema: Schema, scope: Scope, noun = 'column'): VueWrapper {
  return mount(SchemaFieldList, {
    props: {
      schema,
      scope,
      types: scope.length === 0 ? ROOT_TYPES : COLUMN_TYPES,
      readonly: false,
      noun,
    },
  })
}

function expanded(wrapper: VueWrapper): boolean[] {
  return wrapper
    .findAll('[data-testid="field-toggle"]')
    .map((toggle) => toggle.attributes('aria-expanded') === 'true')
}

describe('SchemaFieldList collapsing', () => {
  it('starts a long list collapsed and a short one open', () => {
    expect(expanded(mountList(units(6), tableScope('rows')))).toEqual(Array(6).fill(false))
    expect(expanded(mountList(units(3), tableScope('rows')))).toEqual(Array(3).fill(true))
  })

  it('opens and closes one row, and all of them', async () => {
    const wrapper = mountList(units(6), tableScope('rows'))

    await wrapper.findAll('[data-testid="field-toggle"]')[2].trigger('click')
    expect(expanded(wrapper)[2]).toBe(true)
    expect(
      wrapper.get('[data-testid="schema-field-c2"]').find('[data-testid="field-min"]').isVisible(),
    ).toBe(true)

    await wrapper.get('[data-testid="expand-all-columns"]').trigger('click')
    expect(expanded(wrapper).every(Boolean)).toBe(true)
    await wrapper.get('[data-testid="collapse-all-columns"]').trigger('click')
    expect(expanded(wrapper).some(Boolean)).toBe(false)
  })

  it('keeps the rules and any problem visible on a collapsed row', () => {
    const schema = units(6)
    const items = (schema.properties as Record<string, Record<string, Record<string, unknown>>>)
      .rows.items as { properties: Record<string, Record<string, unknown>> }
    // A range that no value fits: a problem the open row would list.
    items.properties.c1 = { type: 'integer', minimum: 10, maximum: 1, default: 3 }

    const wrapper = mountList(schema, tableScope('rows'))
    const row = wrapper.get('[data-testid="schema-field-c1"]')

    expect(row.get('[data-testid="field-summary"]').text()).toContain('10–1')
    expect(row.get('[data-testid="field-summary"]').text()).toContain('default 3')
    expect(row.get('[data-testid="field-problems"]').text()).toMatch(/problem/)
  })

  it('summarises a collapsed table by its columns and key', () => {
    const schema = units(2)
    const properties = schema.properties as Record<string, unknown>
    for (let index = 0; index < 5; index += 1) properties[`extra${index}`] = { type: 'string' }

    const wrapper = mountList(schema, [], 'field')

    expect(
      wrapper.get('[data-testid="schema-field-rows"]').get('[data-testid="field-summary"]').text(),
    ).toContain('2 columns · key c0')
  })

  it('opens a field that was just added', async () => {
    const wrapper = mountList(units(6), tableScope('rows'))

    await wrapper.get('[data-testid="add-column"]').trigger('submit')
    const next = wrapper.emitted('update')?.[0]?.[0] as Schema
    await wrapper.setProps({ schema: next })

    const added = wrapper.get('[data-testid="schema-field-column"]')
    expect(added.get('[data-testid="field-toggle"]').attributes('aria-expanded')).toBe('true')
    expect(expanded(wrapper).filter(Boolean)).toHaveLength(1)
  })
})
