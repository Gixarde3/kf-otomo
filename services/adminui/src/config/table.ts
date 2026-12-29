import { isRecord } from '@/api/shape'
import { controlFor, isInlineKind, isRecordSchema, type ControlKind } from '@/config/controls'
import type { DocumentChange } from '@/config/diff'
import {
  fieldFor,
  propertiesOf,
  requiredOf,
  type FormField,
  type TablePresentation,
} from '@/config/presentation'

/**
 * The table control's model: an array of records seen as rows and columns.
 *
 * Everything here is a pure function of the schema, the presentation entry and
 * the value, so the grid component only draws and dispatches. The rules it
 * encodes are design/17's:
 *
 *  - columns come from the item schema's `properties`. `tables.columns` picks and
 *    orders the visible ones, and every other property stays reachable from the
 *    column chooser, so no presentation entry can hide a column for good;
 *  - a row is identified by its `x-otomo-key` column when the array declares one,
 *    and by its index otherwise. Pointers always use the index, because that is
 *    what a validator reports;
 *  - a new row takes each column's `default`, then `tables.newRow`, then the next
 *    free integer key.
 */

export const KEY_KEYWORD = 'x-otomo-key'

export interface TableColumn {
  field: FormField
  kind: ControlKind
  /** Edited in the cell itself. Anything else opens the side panel. */
  inline: boolean
  visible: boolean
  frozen: boolean
  /** The column is the row key: shown read-only once a row has been saved. */
  key: boolean
  readOnly: boolean
}

export function itemSchemaOf(schema: Record<string, unknown>): Record<string, unknown> {
  return isRecordSchema(schema.items) ? schema.items : {}
}

export function keyColumnOf(schema: Record<string, unknown>): string | null {
  const key = schema[KEY_KEYWORD]
  if (typeof key !== 'string') return null
  return key in propertiesOf(itemSchemaOf(schema)) ? key : null
}

export function tableColumns(
  schema: Record<string, unknown>,
  presentation: TablePresentation | undefined,
): TableColumn[] {
  const items = itemSchemaOf(schema)
  const properties = propertiesOf(items)
  const required = requiredOf(items)
  const names = Object.keys(properties)
  const key = keyColumnOf(schema)

  // Named columns first, in the order named, then everything else in schema
  // order. Unknown names are skipped, which is the envelope's degradation rule.
  const named = (presentation?.columns ?? []).filter((name) => name in properties)
  const ordered = [...new Set([...named, ...names])]
  const visible = new Set(named.length > 0 ? named : names)
  const frozen = new Set((presentation?.frozen ?? []).filter((name) => name in properties))

  const columns = ordered.map((name): TableColumn => {
    const field = fieldFor(name, properties[name], required)
    const kind = controlFor(field.schema)
    return {
      field,
      kind,
      inline: isInlineKind(kind),
      visible: visible.has(name) || frozen.has(name),
      frozen: frozen.has(name),
      key: name === key,
      readOnly: field.schema.readOnly === true,
    }
  })

  // Frozen columns lead, in the order they were otherwise in, so a sticky column
  // is never drawn to the right of a scrolling one.
  return [...columns.filter((column) => column.frozen), ...columns.filter((c) => !c.frozen)]
}

export interface RowPolicy {
  canAdd: boolean
  canDelete: boolean
}

/** What the presentation allows, bounded by what the schema can still accept. */
export function rowPolicy(
  schema: Record<string, unknown>,
  presentation: TablePresentation | undefined,
  rowCount: number,
): RowPolicy {
  const min = typeof schema.minItems === 'number' ? schema.minItems : 0
  const max = typeof schema.maxItems === 'number' ? schema.maxItems : Number.POSITIVE_INFINITY
  return {
    canAdd: (presentation?.rows?.add ?? true) && rowCount < max,
    canDelete: (presentation?.rows?.delete ?? true) && rowCount > min,
  }
}

/**
 * A new row.
 *
 * Only what the schema or the project names enters it: a column with no
 * `default` and no `newRow` value is left absent, exactly as an untouched form
 * field is, so validation says what is still required instead of the row
 * silently holding an invented value.
 */
export function newRowFor(
  schema: Record<string, unknown>,
  presentation: TablePresentation | undefined,
  rows: unknown[],
): Record<string, unknown> {
  const properties = propertiesOf(itemSchemaOf(schema))
  const row: Record<string, unknown> = {}
  for (const [name, property] of Object.entries(properties)) {
    if (isRecord(property) && property.default !== undefined) {
      row[name] = structuredCopy(property.default)
    }
  }
  for (const [name, value] of Object.entries(presentation?.newRow ?? {})) {
    if (name in properties) row[name] = structuredCopy(value)
  }

  const key = keyColumnOf(schema)
  if (key !== null && isRecord(properties[key]) && properties[key].type === 'integer') {
    row[key] = nextIntegerKey(rows, key)
  }
  return row
}

function structuredCopy(value: unknown): unknown {
  return JSON.parse(JSON.stringify(value ?? null)) as unknown
}

export function nextIntegerKey(rows: unknown[], key: string): number {
  let max = 0
  for (const row of rows) {
    const value = isRecord(row) ? row[key] : undefined
    if (typeof value === 'number' && Number.isInteger(value) && value > max) max = value
  }
  return max + 1
}

/** A copy of the row with one cell set; `undefined` removes the key. */
export function withCell(row: unknown, column: string, value: unknown): Record<string, unknown> {
  const next: Record<string, unknown> = isRecord(row) ? { ...row } : {}
  if (value === undefined) delete next[column]
  else next[column] = value
  return next
}

export function cellOf(row: unknown, column: string): unknown {
  return isRecord(row) ? row[column] : undefined
}

/**
 * The indices of the rows a search matches, in document order.
 *
 * Matching is a case-insensitive substring over each searched column's text, so
 * an id, a name and an enum value are all found the way they are displayed.
 * With no columns named, every inline column is searched except image columns,
 * whose text is a hash nobody types.
 */
export function searchRows(
  rows: unknown[],
  columns: TableColumn[],
  presentation: TablePresentation | undefined,
  query: string,
): number[] {
  const all = rows.map((_, index) => index)
  const needle = query.trim().toLowerCase()
  if (needle === '') return all

  const named = new Set(presentation?.search ?? [])
  const searched = columns.filter((column) =>
    named.size > 0 ? named.has(column.field.name) : column.inline && column.kind !== 'image',
  )
  return all.filter((index) =>
    searched.some((column) =>
      cellText(cellOf(rows[index], column.field.name)).toLowerCase().includes(needle),
    ),
  )
}

export function cellText(value: unknown): string {
  if (value === undefined || value === null) return ''
  if (typeof value === 'string') return value
  if (typeof value === 'number' || typeof value === 'boolean') return String(value)
  return JSON.stringify(value) ?? ''
}

/**
 * The column whose image stands for the row (design/17 UI-33): the first
 * `x-otomo-image` column, in the table's column order. A row is drawn with it
 * wherever rows are listed by name, so a unit is recognised by its portrait before
 * its id is read. Null when the table has no image column.
 */
export function iconColumnOf(columns: TableColumn[]): string | null {
  return columns.find((column) => column.kind === 'image')?.field.name ?? null
}

/** The row's icon value, or undefined when the table has no icon column. */
export function rowIcon(row: unknown, iconColumn: string | null): unknown {
  return iconColumn === null ? undefined : cellOf(row, iconColumn)
}

/** The text a person would use to name a row: its label column, else key, else number. */
export function rowName(
  row: unknown,
  index: number,
  schema: Record<string, unknown>,
  presentation: TablePresentation | undefined,
): string {
  const label = presentation?.label
  const key = keyColumnOf(schema)
  const labelText = label === undefined ? '' : cellText(cellOf(row, label))
  const keyText = key === null ? '' : cellText(cellOf(row, key))
  if (labelText !== '' && keyText !== '') return `${keyText} · ${labelText}`
  if (labelText !== '') return labelText
  if (keyText !== '') return keyText
  return `Row ${index + 1}`
}

/**
 * Which rows and cells differ from what was loaded.
 *
 * A change at `/rows/3/hp` marks that cell. A change at `/rows/3` itself, or at
 * the array, means the row as a whole was added, removed or replaced, which marks
 * every cell in it: after a row is deleted every later index shifts, and the
 * honest statement is that those rows moved.
 */
export interface DirtyMap {
  rows: Set<number>
  cells: Set<string>
}

export function dirtyMap(changes: DocumentChange[], pointer: string): DirtyMap {
  const rows = new Set<number>()
  const cells = new Set<string>()
  const prefix = `${pointer}/`
  for (const change of changes) {
    if (!change.pointer.startsWith(prefix)) continue
    const [index, column] = change.pointer.slice(prefix.length).split('/')
    const row = Number(index)
    if (!Number.isInteger(row)) continue
    if (column === undefined) rows.add(row)
    else cells.add(`${row}/${decodeSegment(column)}`)
  }
  return { rows, cells }
}

/** RFC 6901: `~1` is `/` and `~0` is `~`, in that order. */
export function decodeSegment(segment: string): string {
  return segment.replaceAll('~1', '/').replaceAll('~0', '~')
}

export function encodeSegment(segment: string): string {
  return segment.replaceAll('~', '~0').replaceAll('/', '~1')
}

export function cellPointer(pointer: string, row: number, column: string): string {
  return `${pointer}/${row}/${encodeSegment(column)}`
}

/** The row an issue under this table points at, or null for one about the table. */
export function issueRow(issuePointer: string, pointer: string): number | null {
  if (!issuePointer.startsWith(`${pointer}/`)) return null
  const row = Number(issuePointer.slice(pointer.length + 1).split('/')[0])
  return Number.isInteger(row) ? row : null
}

export interface KeyIssue {
  pointer: string
  message: string
}

/**
 * Repeated `x-otomo-key` values in the document's own tables, live (design/17
 * UI-28). The same rule Config refuses a version for (CFG-F2), and worded the
 * same, so the editor and the server agree: each repeat is reported on its cell,
 * naming the row that used the key first. Only tables that are a property of the
 * document root are checked here, which is the shape the table editor draws;
 * Config also checks nested ones when a version is created.
 *
 * Keys compare by type and value, so `1` and `"1"` differ, as they do in Config.
 * Rows without the key, or with a value that cannot be a key, are skipped: the
 * schema reports those.
 */
export function keyIssues(schema: unknown, document: unknown): KeyIssue[] {
  if (!isRecord(schema) || !isRecord(document)) return []
  const issues: KeyIssue[] = []
  for (const [name, property] of Object.entries(propertiesOf(schema))) {
    if (!isRecord(property) || property.type !== 'array') continue
    const key = keyColumnOf(property)
    const rows = document[name]
    if (key === null || !Array.isArray(rows)) continue
    const pointer = `/${encodeSegment(name)}`
    const first = new Map<string, number>()
    rows.forEach((row, index) => {
      if (!isRecord(row)) return
      const value = row[key]
      const identity =
        typeof value === 'string'
          ? `s:${value}`
          : typeof value === 'number' && Number.isInteger(value)
            ? `n:${value}`
            : null
      if (identity === null) return
      const earlier = first.get(identity)
      if (earlier === undefined) {
        first.set(identity, index)
        return
      }
      issues.push({
        pointer: cellPointer(pointer, index, key),
        message: `${key} ${typeof value === 'string' ? JSON.stringify(value) : String(value)} is already used by ${pointer}/${earlier}`,
      })
    })
  }
  return issues
}
