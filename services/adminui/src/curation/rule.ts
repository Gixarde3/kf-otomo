/**
 * The `patch.curation` rule, in the wire spelling, and the builder that turns what the
 * editor holds into it.
 *
 * Everything here is generic. A tag is an opaque string, a metadata path is a dotted key
 * into an opaque object, an order is "this path, read as a number". Which tags, which
 * paths and which window mean anything is whatever the operator types; this module has no
 * list of them and no default for them.
 */

export const META_OPS = ['eq', 'ne', 'gt', 'gte', 'lt', 'lte', 'in', 'exists'] as const
export type MetaOp = (typeof META_OPS)[number]

export const DURATION_UNITS = ['m', 'h', 'd'] as const
export type DurationUnit = (typeof DURATION_UNITS)[number]

export type Scalar = string | number | boolean

export type WireFilter =
  | { tag: { equals: string } }
  | { tag: { prefix: string } }
  | { meta: { path: string; op: MetaOp; value: Scalar | Scalar[] } }

export interface WireOrder {
  meta: string
  direction: 'desc' | 'asc'
}

/** One rule as Patch's loader reads it (services/patch/internal/curation/rule.go). */
export interface WireRule {
  name: string
  enabled: boolean
  window: string
  refresh: string
  limit: number
  filters: WireFilter[]
  order?: WireOrder
}

/** The document: `{"lists": [ rule, ... ]}`. */
export interface CurationDocument {
  lists: WireRule[]
}

export const MAX_RULES = 32
export const MAX_FILTERS = 16
export const MAX_LIMIT = 500
export const NAMESPACE = 'patch.curation'

const NAME = /^[a-z][a-z0-9_.-]{0,63}$/
const TAG = /^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$/
const PATH = /^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+){0,7}$/

// ---------------------------------------------------------------------------
// Durations
// ---------------------------------------------------------------------------

export interface DurationDraft {
  amount: string
  unit: DurationUnit
}

const MINUTES: Record<DurationUnit, number> = { m: 1, h: 60, d: 1440 }

/** "6h" -> { amount: '6', unit: 'h' }. Anything else is shown as typed, in minutes. */
export function parseDuration(text: string): DurationDraft {
  const match = /^([1-9][0-9]{0,5})(m|h|d)$/.exec(text)
  if (match === null) return { amount: '', unit: 'h' }
  return { amount: match[1], unit: match[2] as DurationUnit }
}

export function durationText(d: DurationDraft): string | null {
  return /^[1-9][0-9]{0,5}$/.test(d.amount.trim()) ? `${d.amount.trim()}${d.unit}` : null
}

export function durationMinutes(text: string): number | null {
  const d = parseDuration(text)
  const text2 = durationText(d)
  return text2 === null ? null : Number(d.amount) * MINUTES[d.unit]
}

/** "6h" -> "6 hours", for tables. */
export function humanDuration(text: string): string {
  const d = parseDuration(text)
  if (d.amount === '') return text
  const word = { m: 'minute', h: 'hour', d: 'day' }[d.unit]
  return `${d.amount} ${word}${d.amount === '1' ? '' : 's'}`
}

// ---------------------------------------------------------------------------
// The editor's draft of a rule
// ---------------------------------------------------------------------------

export type FilterKind = 'tag-equals' | 'tag-prefix' | 'meta'
export type ValueType = 'number' | 'string' | 'boolean'

/**
 * One row of the filter builder: [tag equals | tag prefix | meta path] + operator + value.
 * Everything is text while it is being edited; `toRule` decides what it means.
 */
export interface FilterRow {
  id: number
  kind: FilterKind
  /** The tag, or the tag prefix. */
  text: string
  /** The dotted metadata path. */
  path: string
  op: MetaOp
  /** How to read `value` for eq, ne and in. gt..lte are always numbers, exists is a boolean. */
  valueType: ValueType
  /** The value as typed. For `in`, a comma-separated list. For `exists`, 'true' or 'false'. */
  value: string
}

export interface OrderDraft {
  enabled: boolean
  path: string
  direction: 'desc' | 'asc'
}

export interface RuleDraft {
  name: string
  enabled: boolean
  window: DurationDraft
  refresh: DurationDraft
  limit: string
  filters: FilterRow[]
  order: OrderDraft
}

let rowSeq = 0

export function newFilterRow(partial: Partial<FilterRow> = {}): FilterRow {
  rowSeq += 1
  return {
    id: rowSeq,
    kind: 'tag-equals',
    text: '',
    path: '',
    op: 'eq',
    valueType: 'number',
    value: '',
    ...partial,
  }
}

export function emptyDraft(): RuleDraft {
  return {
    name: '',
    enabled: false,
    window: { amount: '6', unit: 'h' },
    refresh: { amount: '3', unit: 'h' },
    limit: '20',
    filters: [],
    order: { enabled: false, path: '', direction: 'desc' },
  }
}

function typeOf(value: Scalar): ValueType {
  return typeof value === 'number' ? 'number' : typeof value === 'boolean' ? 'boolean' : 'string'
}

/** A published rule into the editor's draft. */
export function toDraft(rule: WireRule): RuleDraft {
  return {
    name: rule.name,
    enabled: rule.enabled,
    window: parseDuration(rule.window),
    refresh: parseDuration(rule.refresh),
    limit: String(rule.limit),
    filters: rule.filters.map((f): FilterRow => {
      if ('tag' in f) {
        return 'equals' in f.tag
          ? newFilterRow({ kind: 'tag-equals', text: f.tag.equals })
          : newFilterRow({ kind: 'tag-prefix', text: f.tag.prefix })
      }
      const { path, op, value } = f.meta
      if (Array.isArray(value)) {
        return newFilterRow({
          kind: 'meta',
          path,
          op,
          valueType: value.length > 0 ? typeOf(value[0]) : 'string',
          value: value.map(String).join(', '),
        })
      }
      return newFilterRow({
        kind: 'meta',
        path,
        op,
        valueType: typeOf(value),
        value: String(value),
      })
    }),
    order:
      rule.order === undefined
        ? { enabled: false, path: '', direction: 'desc' }
        : { enabled: true, path: rule.order.meta, direction: rule.order.direction },
  }
}

export interface RuleProblem {
  /** A path in the editor's own vocabulary: `name`, `filters[1].value`. */
  path: string
  message: string
}

function readScalar(text: string, type: ValueType): Scalar | null {
  const t = text.trim()
  if (type === 'string') return t === '' ? null : t
  if (type === 'boolean') return t === 'true' ? true : t === 'false' ? false : null
  if (t === '' || !Number.isFinite(Number(t))) return null
  return Number(t)
}

/**
 * The editor's draft as a wire rule, or the reasons it is not one yet.
 *
 * These are hints so the person sees a problem next to the field; Patch and Config
 * validate again and are the authority.
 */
export function toRule(draft: RuleDraft): { rule: WireRule | null; problems: RuleProblem[] } {
  const problems: RuleProblem[] = []
  const add = (path: string, message: string): void => {
    problems.push({ path, message })
  }

  const name = draft.name.trim()
  if (!NAME.test(name)) {
    add('name', 'Lowercase letters, digits and . _ -, starting with a letter, at most 64.')
  }
  const window = durationText(draft.window)
  if (window === null) add('window', 'A whole number of minutes, hours or days.')
  const refresh = durationText(draft.refresh)
  if (refresh === null) add('refresh', 'A whole number of minutes, hours or days.')
  else if ((durationMinutes(refresh) ?? 0) < 1) add('refresh', 'At least 1 minute.')
  const limit = Number(draft.limit)
  if (!Number.isInteger(limit) || limit < 1 || limit > MAX_LIMIT) {
    add('limit', `A whole number from 1 to ${MAX_LIMIT}.`)
  }
  if (draft.filters.length > MAX_FILTERS) add('filters', `At most ${MAX_FILTERS} filters.`)

  const filters: WireFilter[] = []
  draft.filters.forEach((row, i) => {
    const at = (field: string): string => `filters[${i}].${field}`
    if (row.kind === 'tag-equals' || row.kind === 'tag-prefix') {
      const text = row.text.trim()
      if (!TAG.test(text)) {
        add(at('text'), 'Letters, digits and . _ : -, starting with a letter or digit, at most 64.')
        return
      }
      filters.push(
        row.kind === 'tag-equals' ? { tag: { equals: text } } : { tag: { prefix: text } },
      )
      return
    }

    const path = row.path.trim()
    if (!PATH.test(path)) {
      add(at('path'), 'A dotted path such as score or stats.total (letters, digits, _ and -).')
      return
    }
    if (row.op === 'exists') {
      filters.push({ meta: { path, op: 'exists', value: row.value.trim() !== 'false' } })
      return
    }
    if (row.op === 'in') {
      const parts = row.value
        .split(',')
        .map((p) => p.trim())
        .filter((p) => p !== '')
      const values = parts.map((p) => readScalar(p, row.valueType))
      if (parts.length === 0 || parts.length > 64 || values.some((v) => v === null)) {
        add(at('value'), 'One to 64 values separated by commas, all of the chosen type.')
        return
      }
      filters.push({ meta: { path, op: 'in', value: values as Scalar[] } })
      return
    }
    const numeric = row.op === 'gt' || row.op === 'gte' || row.op === 'lt' || row.op === 'lte'
    const value = readScalar(row.value, numeric ? 'number' : row.valueType)
    if (value === null) {
      add(
        at('value'),
        numeric
          ? 'A number.'
          : `A ${row.valueType === 'boolean' ? 'true or false' : row.valueType}.`,
      )
      return
    }
    filters.push({ meta: { path, op: row.op, value } })
  })

  let order: WireOrder | undefined
  if (draft.order.enabled) {
    const path = draft.order.path.trim()
    if (!PATH.test(path)) add('order.path', 'A dotted path to a number in the metadata.')
    else order = { meta: path, direction: draft.order.direction }
  }

  if (problems.length > 0 || window === null || refresh === null) return { rule: null, problems }
  const rule: WireRule = { name, enabled: draft.enabled, window, refresh, limit, filters }
  if (order !== undefined) rule.order = order
  return { rule, problems }
}

// ---------------------------------------------------------------------------
// The document
// ---------------------------------------------------------------------------

/** Read the draft document defensively: the namespace is the operator's, and may be anything. */
export function rulesOf(document: unknown): WireRule[] {
  if (typeof document !== 'object' || document === null) return []
  const lists = (document as { lists?: unknown }).lists
  return Array.isArray(lists) ? (lists as WireRule[]) : []
}

export function withRules(rules: WireRule[]): CurationDocument {
  return { lists: rules }
}

/** A sentence for a rule, for the table and the review: what it will do, in plain words. */
export function describeRule(rule: WireRule): string {
  const parts = [`up to ${rule.limit} from the last ${humanDuration(rule.window)}`]
  if (rule.filters.length > 0) {
    parts.push(`${rule.filters.length} filter${rule.filters.length === 1 ? '' : 's'}`)
  }
  if (rule.order !== undefined) {
    parts.push(`${rule.order.direction === 'desc' ? 'highest' : 'lowest'} ${rule.order.meta} first`)
  }
  return `${parts.join(', ')}; refreshed every ${humanDuration(rule.refresh)}`
}
