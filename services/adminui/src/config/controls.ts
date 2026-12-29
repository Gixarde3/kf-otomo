import { isRecord } from '@/api/shape'

/**
 * Which control a schema fragment gets.
 *
 * This is the one place the SPA decides what a JSON Schema type MEANS to a
 * person, and it is deliberately small. Everything it does not understand falls
 * to the raw JSON editor, which can express any document at all: a schema the
 * form cannot lay out is then still editable, which is the property that keeps
 * this from being a limitation of the product rather than of one control.
 *
 * So the fallback is not `string`, and it is not `object`. A `type` this does
 * not recognise, an untyped property and a union all get the raw editor, because
 * guessing a control for any of them would write a value of the wrong shape into
 * the document.
 *
 * Two container shapes are not guesses, because their schema says exactly what
 * every key holds (design/17): an object that declares its `properties` is a
 * fieldset of the same controls, and an array whose `items` is such an object is
 * a table with one column per property. Anything less explicit than that, an
 * object with no `properties`, or a union anywhere in the container, stays raw.
 */

export type ControlKind =
  | 'enum'
  | 'boolean'
  | 'integer'
  | 'number'
  | 'date'
  | 'string'
  /**
   * A string holding the SHA-256 of an image Config stores (`x-otomo-image`,
   * design/17 UI-33): a thumbnail, and an upload control when editing.
   */
  | 'image'
  /** An array whose items are all scalars: a small repeater of one control. */
  | 'scalars'
  /** An object that declares its properties: a fieldset of one control each. */
  | 'object'
  /** An array of such objects: a grid with one typed column per property. */
  | 'table'
  /** Anything else: the raw JSON editor for this field alone. */
  | 'json'

const SCALAR_TYPES = new Set(['string', 'number', 'integer', 'boolean'])

/** The kinds a single input can edit, which is what a table cell edits in place. */
const INLINE_KINDS = new Set<ControlKind>([
  'enum',
  'boolean',
  'integer',
  'number',
  'date',
  'string',
  'image',
])

export function isInlineKind(kind: ControlKind): boolean {
  return INLINE_KINDS.has(kind)
}

/**
 * Keywords that make a schema mean "one of several shapes". A container carrying
 * any of them has no single set of properties to lay out, so it is not a fieldset
 * or a table, however much else it declares.
 */
const UNION_KEYWORDS = ['oneOf', 'anyOf', 'allOf', '$ref', 'if', 'not'] as const

function isUnion(schema: Record<string, unknown>): boolean {
  return UNION_KEYWORDS.some((keyword) => schema[keyword] !== undefined)
}

/**
 * An object schema that names its properties, and nothing that could change them.
 * `type` may be left out when `properties` is there, which is how most hand-written
 * schemas spell a record; a `type` other than `object` is a different value.
 */
export function isRecordSchema(schema: unknown): schema is Record<string, unknown> {
  if (!isRecord(schema) || isUnion(schema)) return false
  if (schema.type !== undefined && schema.type !== 'object') return false
  const properties = schema.properties
  return isRecord(properties) && Object.keys(properties).length > 0
}

/** Marks a string column as an image's hash (design/17 §2.1). */
export const IMAGE_KEYWORD = 'x-otomo-image'

export function isImageSchema(schema: Record<string, unknown>): boolean {
  return schema[IMAGE_KEYWORD] === true && schema.type === 'string' && !Array.isArray(schema.enum)
}

export function controlFor(schema: Record<string, unknown>): ControlKind {
  // An image column is still a string to the validator, so it is checked before
  // `type`. Only a plain string: on any other type the keyword is ignored, the
  // same way Config ignores it.
  if (isImageSchema(schema)) return 'image'

  // A closed set of choices is a better control than any text field, whatever
  // the underlying type, so it is checked before `type` is even read.
  if (Array.isArray(schema.enum)) return 'enum'

  switch (schema.type) {
    case 'boolean':
      return 'boolean'
    case 'integer':
      return 'integer'
    case 'number':
      return 'number'
    case 'string':
      // Only `date`. A `date-time` is an RFC 3339 string with an offset and a
      // native datetime-local input cannot produce one, so a control that
      // looked like the right one would quietly write a string the schema's
      // own `format` rejects.
      return schema.format === 'date' ? 'date' : 'string'
    case 'array': {
      const items = schema.items
      if (!isRecord(items)) return 'json'
      if (Array.isArray(items.enum)) return 'scalars'
      if (isRecordSchema(items) && !isUnion(schema)) return 'table'
      return typeof items.type === 'string' && SCALAR_TYPES.has(items.type) ? 'scalars' : 'json'
    }
    case 'object':
    case undefined:
      return isRecordSchema(schema) ? 'object' : 'json'
    default:
      return 'json'
  }
}

export interface EnumOption {
  /** The member as JSON text: what the control carries, and what is parsed back. */
  token: string
  label: string
}

/**
 * The `enum` as options.
 *
 * The control carries the member's JSON TEXT rather than its index, so a
 * reordered or renamed option cannot silently change what a saved value means.
 * `enumNames` is JSON Schema's own vocabulary for the label and is used when it
 * is there and the same length; otherwise the member's own text is the label,
 * and `null` is spelled out because "null" as a label reads like the string.
 */
export function enumOptions(schema: Record<string, unknown>): EnumOption[] {
  const members = Array.isArray(schema.enum) ? schema.enum : []
  const names = Array.isArray(schema.enumNames) ? schema.enumNames : []
  return members.map((member, index) => {
    const named = names.length === members.length ? names[index] : undefined
    return {
      token: JSON.stringify(member ?? null) ?? 'null',
      label: typeof named === 'string' ? named : readableMember(member),
    }
  })
}

function readableMember(member: unknown): string {
  if (member === null) return 'null'
  if (typeof member === 'string') return member
  return JSON.stringify(member) ?? String(member)
}

/** The member a token stands for, or `undefined` if the token is not JSON. */
export function memberForToken(token: string): unknown {
  try {
    return JSON.parse(token)
  } catch {
    return undefined
  }
}

/** The token for a value in the document, so the control can select it. */
export function tokenForValue(value: unknown): string | undefined {
  if (value === undefined) return undefined
  return JSON.stringify(value ?? null) ?? undefined
}

/** What a scalar control shows for a value, without inventing one. */
export function textFor(value: unknown): string {
  if (value === undefined || value === null) return ''
  if (typeof value === 'string') return value
  if (typeof value === 'number' || typeof value === 'boolean') return String(value)
  return JSON.stringify(value) ?? ''
}

export type NumberOutcome =
  /** A value the document can hold. */
  | { kind: 'value'; value: number }
  /** The field was emptied, which removes the key. */
  | { kind: 'empty' }
  /**
   * Typed so far but not yet a number, or text JSON has no way to hold: `-`,
   * `1e`, `0x10`, `Infinity`. Not an error, yet, and deliberately not `empty`
   * either: the field keeps what was typed and writes nothing.
   */
  | { kind: 'incomplete' }

/**
 * A number field's text as a value.
 *
 * `incomplete` is the reason this returns three things instead of one. A person
 * typing `-12` passes through `-`, which is not a number, and a control that
 * treated that as "remove the field" would delete the value the moment they
 * typed a minus sign.
 */
export function numberFrom(text: string, integer: boolean): NumberOutcome {
  const trimmed = text.trim()
  if (trimmed === '') return { kind: 'empty' }

  // Number() accepts what JSON does not: `0x10`, `Infinity`, and whitespace it
  // has already trimmed. The pattern is the document's rule, not the form's.
  if (!/^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$/.test(trimmed)) return { kind: 'incomplete' }

  const value = Number(trimmed)
  if (!Number.isFinite(value)) return { kind: 'incomplete' }
  return { kind: 'value', value: integer ? Math.trunc(value) : value }
}

export interface LabelAndUnit {
  /** The title without a trailing "(unit)". */
  label: string
  /** The unit for an input suffix, or null when the schema gives none. */
  unit: string | null
}

/**
 * A field's readable label and, when it has one, its unit.
 *
 * A unit comes from the schema, never from the SPA: the keyword `x-unit` (or
 * `unit`) wins, and a project that only titled a field "Range (m)" still gets
 * "m" as a suffix. The suffix is stripped from the label so it is not said twice.
 * A parenthesis that is not a short unit ("Mode (advanced settings)") is left
 * alone: it is part of the title, not a unit.
 */
export function labelAndUnit(schema: Record<string, unknown>, title: string): LabelAndUnit {
  const declared = [schema['x-unit'], schema.unit].find(
    (candidate): candidate is string => typeof candidate === 'string' && candidate.trim() !== '',
  )
  const match = /^(.*\S)\s*\(([^()\s]{1,8})\)\s*$/.exec(title)
  if (declared !== undefined) {
    return { label: match === null ? title : match[1], unit: declared.trim() }
  }
  if (match === null) return { label: title, unit: null }
  return { label: match[1], unit: match[2] }
}

/** The schema's `description` as one inline help string, or null. */
export function helpFor(schema: Record<string, unknown>): string | null {
  return typeof schema.description === 'string' && schema.description.trim() !== ''
    ? schema.description.trim()
    : null
}

/** Whether the schema marks the field read-only (JSON Schema's own `readOnly`). */
export function isReadOnly(schema: Record<string, unknown>): boolean {
  return schema.readOnly === true
}
