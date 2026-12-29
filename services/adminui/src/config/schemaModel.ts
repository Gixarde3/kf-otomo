import { isRecord } from '@/api/shape'
import { clone } from '@/config/document'
import { KEY_KEYWORD } from '@/config/table'

/**
 * The schema as the visual schema editor sees it.
 *
 * The schema page keeps one source of truth, the JSON text. The visual editor
 * reads the parsed text through `readFields`, and every edit is a pure function
 * from one schema to the next, which the page serialises back into that text. So
 * the two views cannot drift: there is no second model to reconcile.
 *
 * Every edit touches only the keywords it owns and leaves every other keyword
 * where it was (`title`, `description`, `format`, `readOnly`, `additionalProperties`,
 * anything a schema invents). A shape the editor does not model is a `custom`
 * field: it is listed, can be renamed, required or removed, and its own keywords
 * are edited in the JSON.
 *
 * Two levels are modelled, because that is the shape design/17 gives a table:
 * the document's own properties, and the columns of a table, an array of objects
 * that is a property of the root. A scope names the object schema that holds the
 * properties: `[]` is the root, `['properties', 'rows', 'items']` a table's row.
 */

export type FieldType = 'string' | 'integer' | 'number' | 'boolean' | 'table' | 'custom'

/** The types a person can pick. `custom` is only ever read, never chosen. */
export const ROOT_TYPES: Exclude<FieldType, 'custom'>[] = [
  'string',
  'integer',
  'number',
  'boolean',
  'table',
]
/** A table cell is a scalar (design/17 §2), so a column cannot itself be a table here. */
export const COLUMN_TYPES: Exclude<FieldType, 'custom' | 'table'>[] = [
  'string',
  'integer',
  'number',
  'boolean',
]

export const TYPE_LABELS: Record<FieldType, string> = {
  string: 'Text',
  integer: 'Whole number',
  number: 'Number',
  boolean: 'Yes / no',
  table: 'Table',
  custom: 'Custom',
}

export type Scope = string[]
export type Schema = Record<string, unknown>

export const ROOT_SCOPE: Scope = []

export function tableScope(table: string): Scope {
  return ['properties', table, 'items']
}

export interface FieldModel {
  name: string
  type: FieldType
  required: boolean
  /** The lower and upper bound, read from the keyword pair that fits the type. */
  min: number | null
  max: number | null
  /** The allowed values, or null when the field takes any value of its type. */
  enumValues: unknown[] | null
  /** The default, or `undefined` when there is none (null is a real default). */
  defaultValue: unknown
  /** A short description of a custom field's shape: "object", "list of text". */
  shape: string
}

export interface TableRef {
  namespace: string
  table: string
}

const SCALARS = new Set(['string', 'integer', 'number', 'boolean'])
const UNION_KEYWORDS = ['oneOf', 'anyOf', 'allOf', '$ref', 'if', 'not']

/**
 * Keywords a field keeps when its type changes. Everything else is about the
 * old type's values (bounds, enum, default, format, items) and would make the
 * new type invalid or unsatisfiable.
 */
const KEPT_ON_TYPE_CHANGE = [
  'title',
  'description',
  'readOnly',
  'writeOnly',
  'deprecated',
  '$comment',
]

/** The keyword pair a type is bounded by, or null when it has no bounds. */
export function boundKeywords(type: FieldType): [string, string] | null {
  switch (type) {
    case 'integer':
    case 'number':
      return ['minimum', 'maximum']
    case 'string':
      return ['minLength', 'maxLength']
    case 'table':
      return ['minItems', 'maxItems']
    default:
      return null
  }
}

/** Whether a bound is a count (a length or a number of rows), which is a whole number ≥ 0. */
export function boundIsCount(type: FieldType): boolean {
  return type === 'string' || type === 'table'
}

export function supportsEnum(type: FieldType): boolean {
  return type === 'string' || type === 'integer' || type === 'number'
}

export function supportsDefault(type: FieldType): boolean {
  return SCALARS.has(type)
}

/** `x-otomo-labels` is an open enum over an integer or string column (design/17 §2.1). */
export function supportsLabels(type: FieldType): boolean {
  return type === 'integer' || type === 'string'
}

/** `x-otomo-ref` points a scalar column at a row of another table. */
export function supportsRef(type: FieldType): boolean {
  return SCALARS.has(type)
}

function hasUnion(schema: Schema): boolean {
  return UNION_KEYWORDS.some((keyword) => schema[keyword] !== undefined)
}

/** Whether a schema is an object that holds named properties, empty or not. */
export function isObjectScope(schema: unknown): schema is Schema {
  if (!isRecord(schema) || hasUnion(schema)) return false
  if (schema.type !== undefined && schema.type !== 'object') return false
  return schema.properties === undefined || isRecord(schema.properties)
}

export function typeOf(schema: unknown): FieldType {
  if (!isRecord(schema) || hasUnion(schema)) return 'custom'
  if (typeof schema.type === 'string' && SCALARS.has(schema.type)) {
    return schema.type as FieldType
  }
  if (schema.type === 'array' && isObjectScope(schema.items) && isRecord(schema.items)) {
    return 'table'
  }
  return 'custom'
}

function shapeOf(schema: unknown): string {
  if (!isRecord(schema)) return 'any value'
  if (hasUnion(schema)) return 'one of several shapes'
  if (schema.type === 'object' || isRecord(schema.properties)) return 'object'
  if (schema.type === 'array') {
    const items = schema.items
    const inner = isRecord(items) && typeof items.type === 'string' ? items.type : null
    return inner !== null && inner in TYPE_LABELS
      ? `list of ${TYPE_LABELS[inner as FieldType].toLowerCase()}`
      : 'list'
  }
  if (Array.isArray(schema.type)) return schema.type.join(' or ')
  if (typeof schema.type === 'string') return schema.type
  if (Array.isArray(schema.enum)) return 'fixed values'
  return 'any value'
}

function finiteOrNull(value: unknown): number | null {
  return typeof value === 'number' && Number.isFinite(value) ? value : null
}

/** The object schema at a scope, or undefined when there is none. */
export function scopeSchema(root: unknown, scope: Scope): Schema | undefined {
  let node: unknown = root
  for (const segment of scope) {
    if (!isRecord(node)) return undefined
    node = node[segment]
  }
  return isObjectScope(node) ? node : undefined
}

function propertiesOf(scopeNode: Schema): Schema {
  return isRecord(scopeNode.properties) ? scopeNode.properties : {}
}

function requiredOf(scopeNode: Schema): string[] {
  return Array.isArray(scopeNode.required)
    ? scopeNode.required.filter((entry): entry is string => typeof entry === 'string')
    : []
}

/** The fields at a scope in schema order, or null when the scope is not an object schema. */
export function readFields(root: unknown, scope: Scope): FieldModel[] | null {
  const node = scopeSchema(root, scope)
  if (node === undefined) return null
  const required = new Set(requiredOf(node))
  return Object.entries(propertiesOf(node)).map(([name, schema]) => {
    const type = typeOf(schema)
    const record = isRecord(schema) ? schema : {}
    const bounds = boundKeywords(type)
    return {
      name,
      type,
      required: required.has(name),
      min: bounds === null ? null : finiteOrNull(record[bounds[0]]),
      max: bounds === null ? null : finiteOrNull(record[bounds[1]]),
      enumValues: Array.isArray(record.enum) ? [...(record.enum as unknown[])] : null,
      defaultValue: record.default,
      shape: type === 'custom' ? shapeOf(schema) : '',
    }
  })
}

/**
 * Applies `change` to a copy of the scope's object schema and returns the new
 * root. The original is never touched, so the page's "what did I start from"
 * snapshot stays intact.
 */
function editScope(root: unknown, scope: Scope, change: (node: Schema) => void): Schema {
  const next = clone(root) as Schema
  const node = scopeSchema(next, scope)
  if (node === undefined) return next
  change(node)
  return next
}

function editField(
  root: unknown,
  scope: Scope,
  name: string,
  change: (field: Schema, node: Schema) => void,
): Schema {
  return editScope(root, scope, (node) => {
    const properties = propertiesOf(node)
    const field = properties[name]
    if (!isRecord(field)) return
    change(field, node)
  })
}

/** Rebuilds `properties` with the same order, so a rename keeps the field where it was. */
function rebuildProperties(node: Schema, entries: [string, unknown][]): void {
  node.properties = Object.fromEntries(entries)
}

function setRequiredList(node: Schema, names: string[]): void {
  if (names.length === 0) delete node.required
  else node.required = names
}

/** What a new field of a type looks like. */
export function schemaForType(type: Exclude<FieldType, 'custom'>): Schema {
  if (type === 'table') {
    return { type: 'array', items: { type: 'object', properties: {} } }
  }
  return { type }
}

export type NameProblem = 'empty' | 'taken' | null

export function nameProblem(fields: FieldModel[], name: string, current?: string): NameProblem {
  if (name.trim() === '') return 'empty'
  if (name !== current && fields.some((field) => field.name === name)) return 'taken'
  return null
}

/** A name that is not taken yet: `field`, `field_2`, `field_3`... */
export function freshName(fields: FieldModel[], base = 'field'): string {
  const taken = new Set(fields.map((field) => field.name))
  if (!taken.has(base)) return base
  let index = 2
  while (taken.has(`${base}_${index}`)) index += 1
  return `${base}_${index}`
}

export function addField(
  root: unknown,
  scope: Scope,
  name: string,
  type: Exclude<FieldType, 'custom'>,
): Schema {
  return editScope(root, scope, (node) => {
    const properties = propertiesOf(node)
    if (name in properties) return
    rebuildProperties(node, [...Object.entries(properties), [name, schemaForType(type)]])
  })
}

/** Removes a field, its `required` entry and a table key that named it. */
export function removeField(root: unknown, scope: Scope, name: string): Schema {
  const next = editScope(root, scope, (node) => {
    const properties = propertiesOf(node)
    if (!(name in properties)) return
    rebuildProperties(
      node,
      Object.entries(properties).filter(([key]) => key !== name),
    )
    setRequiredList(
      node,
      requiredOf(node).filter((entry) => entry !== name),
    )
  })
  return withTableKeyRenamed(next, scope, name, null)
}

/** Renames a field in place, with its `required` entry and a table key that named it. */
export function renameField(root: unknown, scope: Scope, from: string, to: string): Schema {
  if (from === to || to.trim() === '') return clone(root) as Schema
  const current = scopeSchema(root, scope)
  const taken = current === undefined ? {} : propertiesOf(current)
  // Refused as a whole: a row key must not follow a rename that did not happen.
  if (!(from in taken) || to in taken) return clone(root) as Schema
  const next = editScope(root, scope, (node) => {
    const properties = propertiesOf(node)
    rebuildProperties(
      node,
      Object.entries(properties).map(([key, value]) => [key === from ? to : key, value]),
    )
    setRequiredList(
      node,
      requiredOf(node).map((entry) => (entry === from ? to : entry)),
    )
  })
  return withTableKeyRenamed(next, scope, from, to)
}

/**
 * When a column of a table is renamed or removed, the table's `x-otomo-key`
 * follows it. A key naming a column that is gone would be a broken setting.
 */
function withTableKeyRenamed(root: Schema, scope: Scope, from: string, to: string | null): Schema {
  if (scope.length !== 3 || scope[0] !== 'properties' || scope[2] !== 'items') return root
  const table = scope[1]
  if (tableKeyOf(root, table) !== from) return root
  return setTableKey(root, table, to)
}

export function moveField(root: unknown, scope: Scope, name: string, offset: -1 | 1): Schema {
  return editScope(root, scope, (node) => {
    const entries = Object.entries(propertiesOf(node))
    const index = entries.findIndex(([key]) => key === name)
    const target = index + offset
    if (index === -1 || target < 0 || target >= entries.length) return
    const [moved] = entries.splice(index, 1)
    entries.splice(target, 0, moved)
    rebuildProperties(node, entries)
  })
}

export function setRequired(root: unknown, scope: Scope, name: string, required: boolean): Schema {
  return editScope(root, scope, (node) => {
    const list = requiredOf(node).filter((entry) => entry !== name)
    if (required) {
      // In property order, so the `required` array reads like the field list.
      const order = Object.keys(propertiesOf(node))
      list.push(name)
      list.sort((a, b) => order.indexOf(a) - order.indexOf(b))
    }
    setRequiredList(node, list)
  })
}

/**
 * Changes a field's type. The field keeps its descriptive keywords and loses
 * every keyword about the old type's values. A column that becomes a type its
 * labels or reference cannot describe loses those too.
 */
export function setFieldType(
  root: unknown,
  scope: Scope,
  name: string,
  type: Exclude<FieldType, 'custom'>,
): Schema {
  return editScope(root, scope, (node) => {
    const properties = propertiesOf(node)
    const old = properties[name]
    if (typeOf(old) === type) return
    const kept: Schema = {}
    if (isRecord(old)) {
      for (const keyword of KEPT_ON_TYPE_CHANGE) {
        if (old[keyword] !== undefined) kept[keyword] = old[keyword]
      }
      if (supportsLabels(type) && old['x-otomo-labels'] !== undefined) {
        kept['x-otomo-labels'] = old['x-otomo-labels']
      }
      if (supportsRef(type) && old['x-otomo-ref'] !== undefined) {
        kept['x-otomo-ref'] = old['x-otomo-ref']
      }
    }
    rebuildProperties(
      node,
      Object.entries(properties).map(([key, value]) =>
        key === name ? [key, { ...schemaForType(type), ...kept }] : [key, value],
      ),
    )
  })
}

export function setBound(
  root: unknown,
  scope: Scope,
  name: string,
  which: 'min' | 'max',
  value: number | null,
): Schema {
  return editField(root, scope, name, (field) => {
    const bounds = boundKeywords(typeOf(field))
    if (bounds === null) return
    const keyword = which === 'min' ? bounds[0] : bounds[1]
    if (value === null) delete field[keyword]
    else field[keyword] = value
  })
}

/**
 * Sets the allowed values. An empty list removes `enum`, because an empty enum
 * accepts nothing. `enumNames` is kept aligned by value, so a label survives its
 * value moving or a neighbour being removed; a new value is labelled with itself.
 */
export function setEnum(
  root: unknown,
  scope: Scope,
  name: string,
  values: unknown[] | null,
): Schema {
  return editField(root, scope, name, (field) => {
    const oldValues = Array.isArray(field.enum) ? (field.enum as unknown[]) : []
    const oldNames = Array.isArray(field.enumNames) ? (field.enumNames as unknown[]) : null
    if (values === null || values.length === 0) {
      delete field.enum
      delete field.enumNames
      return
    }
    field.enum = values
    if (oldNames !== null) {
      const named = new Map<string, unknown>()
      if (oldNames.length === oldValues.length) {
        oldValues.forEach((value, index) => named.set(JSON.stringify(value), oldNames[index]))
      }
      field.enumNames = values.map((value) => named.get(JSON.stringify(value)) ?? String(value))
    }
  })
}

export function setDefault(root: unknown, scope: Scope, name: string, value: unknown): Schema {
  return editField(root, scope, name, (field) => {
    if (value === undefined) delete field.default
    else field.default = value
  })
}

/**
 * Reads a typed value from what a person typed. `undefined` with no problem
 * means "no value" (an empty box); a problem means the text is not a value of
 * the type.
 */
export function parseTyped(
  type: FieldType,
  text: string,
): { value: unknown; problem: string | null } {
  const trimmed = text.trim()
  if (trimmed === '') return { value: undefined, problem: null }
  switch (type) {
    case 'integer': {
      const value = Number(trimmed)
      return Number.isInteger(value)
        ? { value, problem: null }
        : { value: undefined, problem: 'Enter a whole number.' }
    }
    case 'number': {
      const value = Number(trimmed)
      return Number.isFinite(value)
        ? { value, problem: null }
        : { value: undefined, problem: 'Enter a number.' }
    }
    case 'boolean':
      if (trimmed === 'true') return { value: true, problem: null }
      if (trimmed === 'false') return { value: false, problem: null }
      return { value: undefined, problem: 'Enter true or false.' }
    default:
      // Text is taken as typed, spaces included.
      return { value: text, problem: null }
  }
}

/** Reads a bound. Lengths and row counts are whole numbers from 0. */
export function parseBound(
  type: FieldType,
  text: string,
): { value: number | null; problem: string | null } {
  const trimmed = text.trim()
  if (trimmed === '') return { value: null, problem: null }
  const value = Number(trimmed)
  if (!Number.isFinite(value)) return { value: null, problem: 'Enter a number.' }
  if (boundIsCount(type) && (!Number.isInteger(value) || value < 0)) {
    return { value: null, problem: 'Enter a whole number, 0 or more.' }
  }
  if (type === 'integer' && !Number.isInteger(value)) {
    return { value: null, problem: 'Enter a whole number.' }
  }
  return { value, problem: null }
}

/** How a value is shown in a text box or a chip: strings as they are, the rest as JSON. */
export function displayValue(value: unknown): string {
  if (value === undefined) return ''
  return typeof value === 'string' ? value : (JSON.stringify(value) ?? '')
}

/**
 * Things about a field that are legal JSON Schema but almost certainly a
 * mistake, because no value can satisfy them or the default breaks its own
 * rules. They are warnings, not blocks: Config is the authority on validity.
 */
export function fieldWarnings(field: FieldModel): string[] {
  const warnings: string[] = []
  if (field.min !== null && field.max !== null && field.min > field.max) {
    warnings.push(
      `The minimum (${field.min}) is above the maximum (${field.max}), so no value fits.`,
    )
  }
  const value = field.defaultValue
  if (value !== undefined) {
    if (
      field.enumValues !== null &&
      !field.enumValues.some((member) => JSON.stringify(member) === JSON.stringify(value))
    ) {
      warnings.push('The default is not one of the allowed values.')
    }
    const measure =
      typeof value === 'number' && (field.type === 'integer' || field.type === 'number')
        ? value
        : typeof value === 'string' && field.type === 'string'
          ? value.length
          : null
    if (measure !== null) {
      const unit = field.type === 'string' ? ' characters' : ''
      if (field.min !== null && measure < field.min) {
        warnings.push(`The default is below the minimum of ${field.min}${unit}.`)
      } else if (field.max !== null && measure > field.max) {
        warnings.push(`The default is above the maximum of ${field.max}${unit}.`)
      }
    }
  }
  return warnings
}

// ---------------------------------------------------------------------------
// Table settings: x-otomo-key on the table, x-otomo-labels and x-otomo-ref on
// its columns (design/17 §2.1).
// ---------------------------------------------------------------------------

export const LABELS_KEYWORD = 'x-otomo-labels'
export const REF_KEYWORD = 'x-otomo-ref'

function tableSchema(root: unknown, table: string): Schema | undefined {
  const node = scopeSchema(root, ROOT_SCOPE)
  if (node === undefined) return undefined
  const schema = propertiesOf(node)[table]
  return typeOf(schema) === 'table' ? (schema as Schema) : undefined
}

export function tableKeyOf(root: unknown, table: string): string | null {
  const key = tableSchema(root, table)?.[KEY_KEYWORD]
  return typeof key === 'string' ? key : null
}

export function setTableKey(root: unknown, table: string, column: string | null): Schema {
  return editField(root, ROOT_SCOPE, table, (field) => {
    if (typeOf(field) !== 'table') return
    if (column === null) delete field[KEY_KEYWORD]
    else field[KEY_KEYWORD] = column
  })
}

/** The columns that can identify a row: text and whole numbers. */
export function keyCandidates(columns: FieldModel[]): FieldModel[] {
  return columns.filter((column) => column.type === 'string' || column.type === 'integer')
}

function columnSchema(root: unknown, table: string, column: string): Schema | undefined {
  const node = scopeSchema(root, tableScope(table))
  if (node === undefined) return undefined
  const schema = propertiesOf(node)[column]
  return isRecord(schema) ? schema : undefined
}

export interface LabelEntry {
  value: string
  label: string
}

export function labelsOf(root: unknown, table: string, column: string): LabelEntry[] | null {
  const labels = columnSchema(root, table, column)?.[LABELS_KEYWORD]
  if (!isRecord(labels)) return null
  return Object.entries(labels).map(([value, label]) => ({
    value,
    label: typeof label === 'string' ? label : displayValue(label),
  }))
}

/**
 * Sets a column's labels. An empty list removes the keyword. Entries with an
 * empty value are skipped; a repeated value keeps its last label, as a JSON
 * object would.
 */
export function setLabels(
  root: unknown,
  table: string,
  column: string,
  entries: LabelEntry[] | null,
): Schema {
  return editField(root, tableScope(table), column, (field) => {
    const kept = (entries ?? []).filter((entry) => entry.value.trim() !== '')
    if (kept.length === 0) {
      delete field[LABELS_KEYWORD]
      return
    }
    field[LABELS_KEYWORD] = Object.fromEntries(
      kept.map((entry) => [entry.value.trim(), entry.label]),
    )
  })
}

/** A label's value must read as the column's type: a whole number for an integer column. */
export function labelValueProblem(type: FieldType, value: string): string | null {
  if (value.trim() === '') return 'Enter a value.'
  if (type === 'integer' && !/^-?\d+$/.test(value.trim())) return 'Enter a whole number.'
  return null
}

export function refOf(root: unknown, table: string, column: string): TableRef | null {
  const ref = columnSchema(root, table, column)?.[REF_KEYWORD]
  if (!isRecord(ref)) return null
  return {
    namespace: typeof ref.namespace === 'string' ? ref.namespace : '',
    table: typeof ref.table === 'string' ? ref.table : '',
  }
}

export function setRef(root: unknown, table: string, column: string, ref: TableRef | null): Schema {
  return editField(root, tableScope(table), column, (field) => {
    if (ref === null) delete field[REF_KEYWORD]
    else field[REF_KEYWORD] = { namespace: ref.namespace, table: ref.table }
  })
}

/** The table pointer is a JSON Pointer from the target document's root (design/17 §2.1). */
export function refTableProblem(table: string): string | null {
  if (table === '') return 'Enter the table, such as /rows.'
  if (!table.startsWith('/')) return 'Start the table with /, such as /rows.'
  return null
}
