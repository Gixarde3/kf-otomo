import { request } from '@/api/client'
import { ApiError } from '@/api/errors'
import { arrayIn, bool, isRecord, nullableNum, nullableStr, num, objectIn, str } from '@/api/shape'
import type { WireFilter, WireOrder, WireRule } from '@/curation/rule'

/**
 * The Patch staff client: rule status, a rule preview, and the recordings browse the rule
 * editor suggests from.
 *
 * The paths and bodies are the ones services/patch answers (internal/curation and
 * internal/api/curation.go); gateway_dev forwards `/api/admin/patch/` unstripped. Editing
 * a rule is not here: it is the Config draft, version and publish flow, through
 * `@/api/config`.
 */

const BASE = '/api/admin/patch'

/** Where a rule is, as Patch reports it. */
export type RuleState = 'serving' | 'pending' | 'disabled' | 'error'

export interface FieldIssue {
  /** A path in the document's own spelling: `lists[2].filters[0].meta.op`. */
  path: string
  message: string
}

export interface RuleStatus {
  name: string
  enabled: boolean
  state: RuleState
  rule: WireRule
  errors: FieldIssue[]
  /** ISO time of the last computation, null when there is none. */
  computedAt: string | null
  size: number | null
  nextRefreshAt: string | null
}

export interface CurationStatus {
  /** False until Patch has read the live release once. */
  loaded: boolean
  /** The published `patch.curation` version the live release pins, 0 when it carries none. */
  version: number
  /** Why the last reload failed; the rules shown are then the last good ones. */
  loadError: string | null
  rules: RuleStatus[]
}

export interface RecordingRow {
  recordingId: string
  createdAt: string
  tags: string[]
  /** An excerpt: top-level scalar values plus the values at the paths the rule reads. */
  meta: Record<string, string | number | boolean>
}

export interface Counted {
  value: string
  count: number
}

export interface MetaKey extends Counted {
  /** The JSON types seen under the key: number, string, boolean, object, array, null. */
  types: string[]
}

export interface RecordingKeys {
  sampled: number
  tagPrefixes: Counted[]
  tags: Counted[]
  metaKeys: MetaKey[]
}

const STATES = new Set<RuleState>(['serving', 'pending', 'disabled', 'error'])

function issuesIn(value: unknown): FieldIssue[] {
  if (!Array.isArray(value)) return []
  return value.filter(isRecord).map((e) => ({ path: str(e.path), message: str(e.message) }))
}

/** A rule as echoed back: kept as written, with the optional order left absent when absent. */
function ruleIn(value: unknown): WireRule {
  const r = isRecord(value) ? value : {}
  const rule: WireRule = {
    name: str(r.name),
    enabled: bool(r.enabled),
    window: str(r.window),
    refresh: str(r.refresh),
    limit: num(r.limit),
    filters: Array.isArray(r.filters) ? (r.filters as WireFilter[]) : [],
  }
  if (isRecord(r.order)) rule.order = r.order as unknown as WireOrder
  return rule
}

export async function getCurationStatus(signal?: AbortSignal): Promise<CurationStatus> {
  const path = `${BASE}/curation`
  const body = objectIn(await request<unknown>(path, { signal }), path)
  return {
    loaded: bool(body.loaded),
    version: num(body.version),
    loadError: nullableStr(body.load_error),
    rules: arrayIn(body, 'rules', path)
      .filter(isRecord)
      .map((row) => {
        const state = str(row.state) as RuleState
        return {
          name: str(row.name),
          enabled: bool(row.enabled),
          state: STATES.has(state) ? state : 'error',
          rule: ruleIn(row.rule),
          errors: issuesIn(row.errors),
          computedAt: nullableStr(row.computed_at),
          size: nullableNum(row.size),
          nextRefreshAt: nullableStr(row.next_refresh_at),
        }
      }),
  }
}

function rowsIn(body: Record<string, unknown>, path: string): RecordingRow[] {
  return arrayIn(body, 'recordings', path)
    .filter(isRecord)
    .map((row) => {
      const meta: RecordingRow['meta'] = {}
      if (isRecord(row.meta)) {
        for (const [key, value] of Object.entries(row.meta)) {
          if (
            typeof value === 'string' ||
            typeof value === 'number' ||
            typeof value === 'boolean'
          ) {
            meta[key] = value
          }
        }
      }
      return {
        recordingId: str(row.recording_id),
        createdAt: str(row.created_at),
        tags: Array.isArray(row.tags)
          ? row.tags.filter((t): t is string => typeof t === 'string')
          : [],
        meta,
      }
    })
}

/**
 * Evaluates one rule now and stores nothing. A rule Patch refuses is `400
 * validation_failed`, whose `details.fields` `previewIssues` reads; a rule too costly to
 * evaluate is `422 rule_too_expensive`.
 */
export async function previewRule(rule: WireRule, signal?: AbortSignal): Promise<RecordingRow[]> {
  const path = `${BASE}/curation/preview`
  const body = objectIn(
    await request<unknown>(path, { method: 'POST', body: rule, signal, mutates: false }),
    path,
  )
  return rowsIn(body, path)
}

/** The per-field faults of a refused preview, or null when the error is something else. */
export function previewIssues(error: unknown): FieldIssue[] | null {
  if (!(error instanceof ApiError) || error.code !== 'validation_failed') return null
  const details = error.details
  if (!isRecord(details)) return null
  const fields = issuesIn(details.fields)
  return fields.length > 0 ? fields : null
}

export interface BrowseQuery {
  tag?: string
  limit?: number
}

export async function browseRecordings(
  query: BrowseQuery = {},
  signal?: AbortSignal,
): Promise<RecordingRow[]> {
  const params = new URLSearchParams()
  if (query.tag !== undefined && query.tag !== '') params.set('tag', query.tag)
  if (query.limit !== undefined) params.set('limit', String(query.limit))
  const qs = params.toString()
  const path = `${BASE}/recordings`
  return rowsIn(
    objectIn(await request<unknown>(qs === '' ? path : `${path}?${qs}`, { signal }), path),
    path,
  )
}

function countedIn(body: Record<string, unknown>, key: string, path: string): Counted[] {
  return arrayIn(body, key, path)
    .filter(isRecord)
    .map((row) => ({ value: str(row.value), count: num(row.count) }))
}

/** The tag prefixes, tags and top-level metadata keys seen in the newest `last` recordings. */
export async function getRecordingKeys(
  last?: number,
  signal?: AbortSignal,
): Promise<RecordingKeys> {
  const path = `${BASE}/recordings/keys`
  const url = last === undefined ? path : `${path}?last=${last}`
  const body = objectIn(await request<unknown>(url, { signal }), path)
  return {
    sampled: num(body.sampled),
    tagPrefixes: countedIn(body, 'tag_prefixes', path),
    tags: countedIn(body, 'tags', path),
    metaKeys: arrayIn(body, 'meta_keys', path)
      .filter(isRecord)
      .map((row) => ({
        value: str(row.value),
        count: num(row.count),
        types: Array.isArray(row.types)
          ? row.types.filter((t): t is string => typeof t === 'string')
          : [],
      })),
  }
}
