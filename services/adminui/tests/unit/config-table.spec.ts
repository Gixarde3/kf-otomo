import { describe, expect, it } from 'vitest'

import balanceUnits from '@/mocks/fixtures/namespace-balance-units.json'
import {
  cellPointer,
  decodeSegment,
  dirtyMap,
  encodeSegment,
  issueRow,
  keyColumnOf,
  newRowFor,
  nextIntegerKey,
  rowName,
  rowPolicy,
  searchRows,
  tableColumns,
  withCell,
} from '@/config/table'
import type { TablePresentation } from '@/config/presentation'

/**
 * The table control's model (design/17, UI-21 to UI-23). The grid only draws
 * what these functions decide, so the decisions that could lose data or hide it
 * are tested here: which columns exist, what a new row holds, and which rows a
 * search or an unsaved change refers to.
 */

const schema = balanceUnits.schema.body.properties.rows as Record<string, unknown>
const rows = balanceUnits.draft.document.rows as unknown[]

const layout: TablePresentation = {
  label: 'name',
  columns: ['name', 'hp', 'nonsense'],
  frozen: ['id'],
  search: ['name'],
}

describe('tableColumns', () => {
  it('shows every column in schema order when nothing is said about the table', () => {
    const columns = tableColumns(schema, undefined)
    expect(columns.map((column) => column.field.name)).toEqual([
      'id',
      'name',
      'role',
      'hp',
      'speed',
      'flying',
      'released',
      'tags',
      'abilityId',
      'icon',
    ])
    expect(columns.every((column) => column.visible)).toBe(true)
  })

  it('orders and shows the named columns, ignores unknown ones, and keeps the rest choosable', () => {
    const columns = tableColumns(schema, layout)
    const names = columns.map((column) => column.field.name)
    // Frozen first, then named, then the rest: nothing the schema defines is gone.
    expect(names.slice(0, 3)).toEqual(['id', 'name', 'hp'])
    expect(names).toHaveLength(10)
    expect(names).not.toContain('nonsense')
    const visible = columns.filter((column) => column.visible).map((column) => column.field.name)
    expect(visible).toEqual(['id', 'name', 'hp'])
  })

  it('types each column, edits scalars in place and sends containers to the panel', () => {
    const byName = Object.fromEntries(tableColumns(schema, undefined).map((c) => [c.field.name, c]))
    expect(byName.role.kind).toBe('enum')
    expect(byName.flying.kind).toBe('boolean')
    expect(byName.released.kind).toBe('date')
    expect(byName.tags.inline).toBe(false)
    expect(byName.hp.inline).toBe(true)
    expect(byName.id.key).toBe(true)
    expect(byName.id.readOnly).toBe(true)
    expect(byName.name.field.required).toBe(true)
  })
})

describe('keys and new rows', () => {
  it('reads x-otomo-key only when the items define that property', () => {
    expect(keyColumnOf(schema)).toBe('id')
    expect(keyColumnOf({ ...schema, 'x-otomo-key': 'missing' })).toBeNull()
    expect(keyColumnOf({ ...schema, 'x-otomo-key': 3 })).toBeNull()
  })

  it('starts a row from defaults, then the layout, then the next free integer key', () => {
    const row = newRowFor(schema, { newRow: { role: 'support', unknown: 1 } }, rows)
    expect(row).toEqual({ id: 13, speed: 6, flying: false, role: 'support' })
  })

  it('leaves a column with no default and no layout value absent', () => {
    const row = newRowFor(schema, undefined, [])
    expect(row).not.toHaveProperty('name')
    expect(row.id).toBe(1)
  })

  it('ignores keys that are not positive integers when counting up', () => {
    expect(nextIntegerKey([{ id: 4 }, { id: 'x' }, { id: 2.5 }, null, { id: 9 }], 'id')).toBe(10)
  })
})

describe('rowPolicy', () => {
  it('follows the layout, bounded by minItems and maxItems', () => {
    expect(rowPolicy(schema, undefined, 5)).toEqual({ canAdd: true, canDelete: true })
    expect(rowPolicy(schema, undefined, 1).canDelete).toBe(false)
    expect(rowPolicy(schema, undefined, 200).canAdd).toBe(false)
    expect(rowPolicy(schema, { rows: { add: false } }, 5).canAdd).toBe(false)
    expect(rowPolicy(schema, { rows: { delete: false } }, 5).canDelete).toBe(false)
  })
})

describe('searchRows', () => {
  const columns = tableColumns(schema, layout)

  it('returns every row for an empty query', () => {
    expect(searchRows(rows, columns, layout, '  ')).toHaveLength(rows.length)
  })

  it('matches the named columns only, case-insensitively, in document order', () => {
    // Lancer, Mender, Arbiter, Courier, Harrier, Sapper, Drifter.
    expect(searchRows(rows, columns, layout, 'ER')).toEqual([1, 2, 5, 6, 8, 10, 11])
    // `role` is not a search column here, so "tank" finds nothing.
    expect(searchRows(rows, columns, layout, 'tank')).toEqual([])
  })

  it('searches every inline column when none is named', () => {
    const all = tableColumns(schema, undefined)
    expect(searchRows(rows, all, undefined, 'tank').length).toBeGreaterThan(0)
  })
})

describe('rowName', () => {
  it('prefers key and label, then either, then the row number', () => {
    expect(rowName(rows[0], 0, schema, layout)).toBe('1 · Warden')
    expect(rowName({ id: 7 }, 6, schema, layout)).toBe('7')
    expect(rowName({}, 2, {}, undefined)).toBe('Row 3')
  })
})

describe('pointers, changes and issues', () => {
  it('escapes column names as RFC 6901 segments, both ways', () => {
    expect(encodeSegment('a/b~c')).toBe('a~1b~0c')
    expect(decodeSegment('a~1b~0c')).toBe('a/b~c')
    expect(cellPointer('/rows', 3, 'a/b')).toBe('/rows/3/a~1b')
  })

  it('marks changed cells, and whole rows for a row-level change', () => {
    const dirty = dirtyMap(
      [
        { pointer: '/rows/2/hp', kind: 'changed', before: 1, after: 2 },
        { pointer: '/rows/5', kind: 'added', after: {} },
        { pointer: '/notes', kind: 'changed', before: 'a', after: 'b' },
        { pointer: '/rowsx/1/hp', kind: 'changed', before: 1, after: 2 },
      ],
      '/rows',
    )
    expect([...dirty.cells]).toEqual(['2/hp'])
    expect([...dirty.rows]).toEqual([5])
  })

  it('finds the row an issue is about, or none for the table itself', () => {
    expect(issueRow('/rows/4/name', '/rows')).toBe(4)
    expect(issueRow('/rows', '/rows')).toBeNull()
    expect(issueRow('/notes', '/rows')).toBeNull()
  })

  it('sets and removes a cell on a copy', () => {
    const row = { id: 1, hp: 10 }
    expect(withCell(row, 'hp', 12)).toEqual({ id: 1, hp: 12 })
    expect(withCell(row, 'hp', undefined)).toEqual({ id: 1 })
    expect(row).toEqual({ id: 1, hp: 10 })
  })
})
