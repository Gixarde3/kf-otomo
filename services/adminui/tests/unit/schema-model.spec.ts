import { describe, expect, it } from 'vitest'

import {
  addField,
  fieldWarnings,
  freshName,
  labelsOf,
  moveField,
  parseBound,
  parseTyped,
  readFields,
  refOf,
  removeField,
  renameField,
  ROOT_SCOPE,
  setBound,
  setDefault,
  setEnum,
  setFieldType,
  setLabels,
  setRef,
  setRequired,
  setTableKey,
  tableKeyOf,
  tableScope,
} from '@/config/schemaModel'

/**
 * The visual schema editor's model: every edit is a pure function from one
 * schema to the next, touches only the keywords it owns, and keeps everything
 * else byte-for-byte.
 */

function units(): Record<string, unknown> {
  return {
    $schema: 'https://json-schema.org/draft/2020-12/schema',
    title: 'Units',
    type: 'object',
    additionalProperties: false,
    required: ['rows'],
    properties: {
      notes: { type: 'string', title: 'Notes', maxLength: 200 },
      rows: {
        type: 'array',
        title: 'Units',
        'x-otomo-key': 'id',
        minItems: 1,
        items: {
          type: 'object',
          required: ['id', 'role'],
          properties: {
            id: { type: 'integer', minimum: 1, readOnly: true },
            role: {
              type: 'string',
              enum: ['tank', 'striker'],
              enumNames: ['Tank', 'Striker'],
              default: 'tank',
            },
            kind: { type: 'integer', 'x-otomo-labels': { '1': 'Fire' } },
            tags: { type: 'array', items: { type: 'string' } },
          },
        },
      },
    },
  }
}

const ROWS = tableScope('rows')

describe('readFields', () => {
  it('reads root fields in order with the bounds that fit their type', () => {
    const fields = readFields(units(), ROOT_SCOPE)!
    expect(fields.map((field) => [field.name, field.type, field.required])).toEqual([
      ['notes', 'string', false],
      ['rows', 'table', true],
    ])
    expect(fields[0]).toMatchObject({ min: null, max: 200 })
    expect(fields[1]).toMatchObject({ min: 1, max: null })
  })

  it('reads table columns, and calls an unmodelled shape custom', () => {
    const columns = readFields(units(), ROWS)!
    expect(columns.map((column) => column.type)).toEqual(['integer', 'string', 'integer', 'custom'])
    expect(columns[1]).toMatchObject({ enumValues: ['tank', 'striker'], defaultValue: 'tank' })
    expect(columns[3].shape).toBe('list of text')
  })

  it('returns null for a root that is not an object of fields', () => {
    expect(readFields({ type: 'array' }, ROOT_SCOPE)).toBeNull()
    expect(readFields({ oneOf: [] }, ROOT_SCOPE)).toBeNull()
  })

  it('takes an object with no properties yet as an empty list', () => {
    expect(readFields({ type: 'object' }, ROOT_SCOPE)).toEqual([])
  })
})

describe('field edits', () => {
  it('never changes the schema it was given', () => {
    const before = units()
    const snapshot = JSON.stringify(before)
    setRequired(before, ROOT_SCOPE, 'notes', true)
    renameField(before, ROWS, 'id', 'uid')
    expect(JSON.stringify(before)).toBe(snapshot)
  })

  it('adds a field at the end, and a table with an empty row', () => {
    const next = addField(units(), ROOT_SCOPE, 'drops', 'table') as {
      properties: Record<string, unknown>
    }
    expect(Object.keys(next.properties)).toEqual(['notes', 'rows', 'drops'])
    expect(next.properties.drops).toEqual({
      type: 'array',
      items: { type: 'object', properties: {} },
    })
  })

  it('adds a field to an object that had no properties', () => {
    expect(addField({ type: 'object' }, ROOT_SCOPE, 'a', 'boolean')).toEqual({
      type: 'object',
      properties: { a: { type: 'boolean' } },
    })
  })

  it('renames in place, with its required entry and a row key that named it', () => {
    const next = renameField(units(), ROWS, 'id', 'uid')
    const columns = readFields(next, ROWS)!
    expect(columns.map((column) => column.name)).toEqual(['uid', 'role', 'kind', 'tags'])
    expect(columns[0].required).toBe(true)
    expect(tableKeyOf(next, 'rows')).toBe('uid')
  })

  it('refuses a rename onto a taken name', () => {
    expect(renameField(units(), ROWS, 'id', 'role')).toEqual(units())
  })

  it('removes a field, its required entry and a row key that named it', () => {
    const next = removeField(units(), ROWS, 'id')
    expect(readFields(next, ROWS)!.map((column) => column.name)).toEqual(['role', 'kind', 'tags'])
    expect(tableKeyOf(next, 'rows')).toBeNull()
    expect(
      (next as { properties: { rows: { items: { required: string[] } } } }).properties.rows.items
        .required,
    ).toEqual(['role'])
  })

  it('drops an empty required list rather than writing []', () => {
    const next = setRequired(units(), ROOT_SCOPE, 'rows', false)
    expect('required' in next).toBe(false)
  })

  it('keeps required in field order', () => {
    const next = setRequired(units(), ROWS, 'kind', true)
    expect(
      readFields(next, ROWS)!
        .filter((c) => c.required)
        .map((c) => c.name),
    ).toEqual(['id', 'role', 'kind'])
  })

  it('moves a field within its scope and stops at the ends', () => {
    const next = moveField(units(), ROWS, 'role', -1)
    expect(readFields(next, ROWS)!.map((column) => column.name)).toEqual([
      'role',
      'id',
      'kind',
      'tags',
    ])
    expect(moveField(units(), ROWS, 'id', -1)).toEqual(units())
  })

  it('changes type keeping descriptive keywords and dropping value rules', () => {
    const next = setFieldType(units(), ROWS, 'id', 'string')
    expect(readFields(next, ROWS)![0]).toMatchObject({ type: 'string', min: null })
    const id = (next as { properties: { rows: { items: { properties: { id: unknown } } } } })
      .properties.rows.items.properties.id
    expect(id).toEqual({ type: 'string', readOnly: true })
  })

  it('keeps labels across integer and string, and drops them for a number', () => {
    expect(labelsOf(setFieldType(units(), ROWS, 'kind', 'string'), 'rows', 'kind')).not.toBeNull()
    expect(labelsOf(setFieldType(units(), ROWS, 'kind', 'number'), 'rows', 'kind')).toBeNull()
  })

  it('writes the bound keyword that fits the type, and removes it with null', () => {
    const withMax = setBound(units(), ROWS, 'id', 'max', 999)
    expect(readFields(withMax, ROWS)![0].max).toBe(999)
    const notes = setBound(units(), ROOT_SCOPE, 'notes', 'min', 3)
    expect((notes as { properties: { notes: unknown } }).properties.notes).toMatchObject({
      minLength: 3,
      maxLength: 200,
    })
    const cleared = setBound(units(), ROOT_SCOPE, 'notes', 'max', null)
    expect((cleared as { properties: { notes: object } }).properties.notes).not.toHaveProperty(
      'maxLength',
    )
  })

  it('keeps enumNames aligned by value when the enum changes', () => {
    const next = setEnum(units(), ROWS, 'role', ['striker', 'support'])
    const role = (next as { properties: { rows: { items: { properties: { role: unknown } } } } })
      .properties.rows.items.properties.role
    expect(role).toMatchObject({ enum: ['striker', 'support'], enumNames: ['Striker', 'support'] })
  })

  it('removes enum and enumNames together when the list empties', () => {
    const next = setEnum(units(), ROWS, 'role', [])
    expect(readFields(next, ROWS)![1].enumValues).toBeNull()
    const role = (next as { properties: { rows: { items: { properties: { role: object } } } } })
      .properties.rows.items.properties.role
    expect(role).not.toHaveProperty('enumNames')
  })

  it('sets and removes a default, keeping null as a real default', () => {
    expect(readFields(setDefault(units(), ROWS, 'kind', 3), ROWS)![2].defaultValue).toBe(3)
    expect(readFields(setDefault(units(), ROWS, 'role', undefined), ROWS)![1].defaultValue).toBe(
      undefined,
    )
  })
})

describe('typed input', () => {
  it('reads values by type', () => {
    expect(parseTyped('integer', '7')).toEqual({ value: 7, problem: null })
    expect(parseTyped('integer', '7.5').problem).not.toBeNull()
    expect(parseTyped('number', '7.5')).toEqual({ value: 7.5, problem: null })
    expect(parseTyped('string', ' a ')).toEqual({ value: ' a ', problem: null })
    expect(parseTyped('number', '')).toEqual({ value: undefined, problem: null })
  })

  it('reads counts as whole numbers from 0', () => {
    expect(parseBound('string', '-1').problem).not.toBeNull()
    expect(parseBound('table', '2.5').problem).not.toBeNull()
    expect(parseBound('number', '-2.5')).toEqual({ value: -2.5, problem: null })
    expect(parseBound('integer', '')).toEqual({ value: null, problem: null })
  })

  it('names a field that does not clash', () => {
    const fields = readFields(units(), ROOT_SCOPE)!
    expect(freshName(fields, 'notes')).toBe('notes_2')
    expect(freshName(fields)).toBe('field')
  })
})

describe('fieldWarnings', () => {
  it('flags bounds no value can meet and defaults that break their own rules', () => {
    const base = readFields(units(), ROWS)![0]
    expect(fieldWarnings({ ...base, min: 10, max: 1 })).toHaveLength(1)
    expect(fieldWarnings({ ...base, min: 5, defaultValue: 2 })[0]).toContain('below the minimum')
    expect(
      fieldWarnings({ ...readFields(units(), ROWS)![1], defaultValue: 'healer' })[0],
    ).toContain('not one of the allowed values')
    expect(fieldWarnings(base)).toEqual([])
  })
})

describe('table settings', () => {
  it('sets and clears the row key', () => {
    expect(tableKeyOf(setTableKey(units(), 'rows', 'role'), 'rows')).toBe('role')
    expect(tableKeyOf(setTableKey(units(), 'rows', null), 'rows')).toBeNull()
  })

  it('writes labels as an object, skipping empty values, and removes them when empty', () => {
    const next = setLabels(units(), 'rows', 'kind', [
      { value: '1', label: 'Fire' },
      { value: ' 2 ', label: 'Ice' },
      { value: '', label: 'ignored' },
    ])
    expect(labelsOf(next, 'rows', 'kind')).toEqual([
      { value: '1', label: 'Fire' },
      { value: '2', label: 'Ice' },
    ])
    expect(labelsOf(setLabels(units(), 'rows', 'kind', []), 'rows', 'kind')).toBeNull()
  })

  it('sets and clears a reference', () => {
    const ref = { namespace: 'balance.abilities', table: '/rows' }
    const next = setRef(units(), 'rows', 'kind', ref)
    expect(refOf(next, 'rows', 'kind')).toEqual(ref)
    expect(refOf(setRef(next, 'rows', 'kind', null), 'rows', 'kind')).toBeNull()
  })
})
