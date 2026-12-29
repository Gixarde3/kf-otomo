import { http, HttpResponse } from 'msw'

import patchCurationStatusFixture from '@/mocks/fixtures/patch-curation-status.json'
import patchRecordingKeysFixture from '@/mocks/fixtures/patch-recording-keys.json'
import patchRecordingsFixture from '@/mocks/fixtures/patch-recordings.json'

/**
 * The fixture API for the curated-recordings page: Patch's four staff routes.
 *
 * Every body is the shape the Go handler writes (services/patch/internal/api/curation.go and
 * internal/curation):
 *
 *  - `GET /curation`: `curation.Status` (`loaded`, `version`, `load_error`, `rules[]` with
 *    `name`, `enabled`, `state`, `rule`, `errors[]`, `computed_at`, `size`, `next_refresh_at`).
 *  - `POST /curation/preview`: `previewBody` (`recordings[]` of `curation.Row`, `count`).
 *    A rule that fails validation is `400 validation_failed` with `details.fields`.
 *  - `GET /recordings`: the same `previewBody` for the newest recordings.
 *  - `GET /recordings/keys`: `curation.Keys` (`sampled`, `tag_prefixes`, `tags`, `meta_keys`).
 *
 * The evaluator below is a small stand-in for the SQL: it implements the documented
 * semantics (all filters hold, a missing path fails except `exists: false`, numeric operators
 * compare numbers only, records without a number sort last, ties newest first then id) over
 * eight neutral fixture recordings, so a preview in the browser behaves like the real one.
 * Roles are not enforced here, as everywhere in this fixture API.
 */

const PATCH = '/api/admin/patch'

interface FixtureRecording {
  recording_id: string
  created_at: string
  tags: string[]
  meta: Record<string, unknown>
}

const RECORDINGS = patchRecordingsFixture as FixtureRecording[]

let requestSeq = 0

function fail(status: number, code: string, message: string, details?: unknown) {
  requestSeq += 1
  return HttpResponse.json(
    {
      error: {
        code,
        message,
        request_id: `req_pc_${requestSeq.toString(16).padStart(8, '0')}`,
        ...(details === undefined ? {} : { details }),
      },
    },
    { status },
  )
}

type Json = Record<string, unknown>

function isObject(value: unknown): value is Json {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function at(meta: unknown, path: string): unknown {
  let cur: unknown = meta
  for (const seg of path.split('.')) {
    if (!isObject(cur) || !(seg in cur)) return undefined
    cur = cur[seg]
  }
  return cur
}

function holds(rec: FixtureRecording, filter: Json): boolean {
  if (isObject(filter.tag)) {
    const tag = filter.tag
    if (typeof tag.equals === 'string') return rec.tags.includes(tag.equals)
    if (typeof tag.prefix === 'string') {
      const prefix = tag.prefix
      return rec.tags.some((t) => t.startsWith(prefix))
    }
    return false
  }
  if (!isObject(filter.meta)) return false
  const { path, op, value } = filter.meta as { path: string; op: string; value: unknown }
  const found = at(rec.meta, path)
  if (op === 'exists') return value === false ? found === undefined : found !== undefined
  if (found === undefined) return false
  switch (op) {
    case 'eq':
      return found === value
    case 'ne':
      return found !== value
    case 'in':
      return Array.isArray(value) && value.includes(found)
    default: {
      if (typeof found !== 'number' || typeof value !== 'number') return false
      if (op === 'gt') return found > value
      if (op === 'gte') return found >= value
      if (op === 'lt') return found < value
      return found <= value
    }
  }
}

const UNIT_MS: Record<string, number> = { m: 60_000, h: 3_600_000, d: 86_400_000 }

function windowMs(text: unknown): number | null {
  const m = /^([1-9][0-9]{0,5})(m|h|d)$/.exec(typeof text === 'string' ? text : '')
  return m === null ? null : Number(m[1]) * UNIT_MS[m[2]]
}

/** The fixture clock: "now" is just after the newest fixture recording, so windows are stable. */
const NOW = Date.parse('2026-11-04T09:10:00Z')

function validate(rule: unknown): { path: string; message: string }[] {
  const faults: { path: string; message: string }[] = []
  if (!isObject(rule)) return [{ path: '', message: 'the rule must be an object' }]
  if (typeof rule.name !== 'string' || !/^[a-z][a-z0-9_.-]{0,63}$/.test(rule.name)) {
    faults.push({
      path: 'name',
      message: `${JSON.stringify(rule.name ?? '')} must match ^[a-z][a-z0-9_.-]{0,63}$`,
    })
  }
  if (windowMs(rule.window) === null) {
    faults.push({ path: 'window', message: 'must be a whole number and one unit: m, h or d' })
  }
  if (windowMs(rule.refresh) === null) {
    faults.push({ path: 'refresh', message: 'must be a whole number and one unit: m, h or d' })
  }
  if (!Number.isInteger(rule.limit) || (rule.limit as number) < 1 || (rule.limit as number) > 500) {
    faults.push({ path: 'limit', message: 'must be between 1 and 500' })
  }
  if (!Array.isArray(rule.filters)) faults.push({ path: 'filters', message: 'must be an array' })
  return faults
}

function excerpt(meta: Json, paths: string[]): Json {
  const out: Json = {}
  for (const key of Object.keys(meta).sort()) {
    if (Object.keys(out).length >= 12) break
    const v = meta[key]
    if (typeof v === 'string' || typeof v === 'number' || typeof v === 'boolean') out[key] = v
  }
  for (const p of paths) {
    const v = at(meta, p)
    if (typeof v === 'string' || typeof v === 'number' || typeof v === 'boolean') out[p] = v
  }
  return out
}

function row(rec: FixtureRecording, paths: string[]) {
  return {
    recording_id: rec.recording_id,
    created_at: rec.created_at,
    tags: rec.tags,
    meta: excerpt(rec.meta, paths),
  }
}

function evaluate(rule: Json) {
  const cutoff = NOW - (windowMs(rule.window) ?? 0)
  const filters = (rule.filters as Json[]) ?? []
  const order = isObject(rule.order) ? (rule.order as { meta: string; direction: string }) : null
  const paths = [
    ...filters.flatMap((f) => (isObject(f.meta) ? [(f.meta as { path: string }).path] : [])),
    ...(order === null ? [] : [order.meta]),
  ]
  const number = (r: FixtureRecording): number | null => {
    if (order === null) return null
    const v = at(r.meta, order.meta)
    return typeof v === 'number' ? v : null
  }
  const picked = RECORDINGS.filter(
    (r) => Date.parse(r.created_at) >= cutoff && filters.every((f) => holds(r, f)),
  ).sort((a, b) => {
    const na = number(a)
    const nb = number(b)
    if (na !== nb) {
      if (na === null) return 1
      if (nb === null) return -1
      return order?.direction === 'asc' ? na - nb : nb - na
    }
    const t = Date.parse(b.created_at) - Date.parse(a.created_at)
    return t !== 0 ? t : a.recording_id.localeCompare(b.recording_id)
  })
  return picked.slice(0, rule.limit as number).map((r) => row(r, paths))
}

export const patchCurationHandlers = [
  http.get(`${PATCH}/curation`, () => HttpResponse.json(patchCurationStatusFixture)),

  http.post(`${PATCH}/curation/preview`, async ({ request }) => {
    let body: unknown
    try {
      body = await request.json()
    } catch {
      return fail(400, 'validation_failed', 'the rule is not valid', {
        fields: [{ path: '', message: 'the body is not JSON' }],
      })
    }
    const faults = validate(body)
    if (faults.length > 0) {
      return fail(400, 'validation_failed', 'the rule is not valid', { fields: faults })
    }
    const recordings = evaluate(body as Json)
    return HttpResponse.json({ recordings, count: recordings.length })
  }),

  http.get(`${PATCH}/recordings/keys`, ({ request }) => {
    const last = new URL(request.url).searchParams.get('last')
    if (last !== null && !(Number(last) >= 1 && Number(last) <= 2000)) {
      return fail(400, 'validation_failed', 'last must be between 1 and 2000')
    }
    return HttpResponse.json(patchRecordingKeysFixture)
  }),

  http.get(`${PATCH}/recordings`, ({ request }) => {
    const params = new URL(request.url).searchParams
    const limit = Number(params.get('limit') ?? 50)
    if (!Number.isInteger(limit) || limit < 1 || limit > 200) {
      return fail(400, 'validation_failed', 'limit must be between 1 and 200')
    }
    const tag = params.get('tag') ?? ''
    const recordings = RECORDINGS.filter((r) => tag === '' || r.tags.includes(tag))
      .slice(0, limit)
      .map((r) => row(r, []))
    return HttpResponse.json({ recordings, count: recordings.length })
  }),
]
