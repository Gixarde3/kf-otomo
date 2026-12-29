import { http, HttpResponse } from 'msw'

import dataRequestsFixture from '@/mocks/fixtures/session-data-requests.json'

/**
 * The fixture API for a player's export and erasure requests (design/41), in the shapes
 * Session's `internal/api/datarequests.go` writes (`requestView`, `stepView`): staff view,
 * so `requested_by`, `reason`, `attempts`, `last_error` and each step's `outcome` are there.
 *
 * A request created here is due at once and is finished on the spot, as the worker would
 * a moment later: an export with a bundle, an erasure with each service's actions. Cancel
 * refuses a request that has started (409 data_request_started) and retry one that has not
 * failed. Roles are not enforced, as everywhere in this fixture API.
 */

const SESSION = '/api/admin/session'
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

type Row = Record<string, unknown> & { request_id: string; player_id: string; state: string }

const EXPORT_ORDER = ['auth', 'session', 'economy', 'chat', 'matchmaker', 'patch', 'telemetry']
const ERASE_ORDER = ['chat', 'matchmaker', 'patch', 'telemetry', 'economy', 'session', 'auth']

let rows: Row[] = []
let seq = 0
let errSeq = 0

function fail(status: number, code: string, message: string) {
  errSeq += 1
  return HttpResponse.json(
    { error: { code, message, request_id: `req_dr_${errSeq.toString(16).padStart(8, '0')}` } },
    { status },
  )
}

export function resetDataRequestsMock(): void {
  rows = (structuredClone(dataRequestsFixture) as Row[]).map((row) => ({ ...row }))
  seq = 0
}

resetDataRequestsMock()

function withoutSteps(row: Row): Row {
  const copy = { ...row }
  delete copy.steps
  return copy
}

function finished(kind: string, player: string, at: string): Record<string, unknown>[] {
  const order = kind === 'erase' ? ERASE_ORDER : EXPORT_ORDER
  return order.map((service) => ({
    service,
    state: service === 'telemetry' ? 'skipped' : 'done',
    attempts: 1,
    finished_at: at,
    outcome:
      service === 'telemetry'
        ? { skipped: 'not configured on this deployment' }
        : kind === 'erase'
          ? {
              schema_version: 1,
              service,
              player_id: player,
              actions: [
                {
                  table: `${service}_rows`,
                  rule: service === 'economy' ? 'anonymised' : 'deleted',
                  rows: 3,
                },
              ],
            }
          : { exported_bytes: 1024 },
  }))
}

function find(id: string): Row | undefined {
  return rows.find((row) => row.request_id === id)
}

export const dataRequestHandlers = [
  http.get(`${SESSION}/data-requests`, ({ request }) => {
    const url = new URL(request.url)
    const state = url.searchParams.get('state') ?? ''
    const player = url.searchParams.get('player_id') ?? ''
    const limit = Number(url.searchParams.get('limit') ?? '50')
    if (!Number.isInteger(limit) || limit < 1 || limit > 200) {
      return fail(400, 'validation_failed', 'limit must be an integer between 1 and 200')
    }
    const items = rows
      .filter(
        (row) =>
          (state === '' || row.state === state) && (player === '' || row.player_id === player),
      )
      .sort((a, b) => String(b.created_at).localeCompare(String(a.created_at)))
    return HttpResponse.json({ items: items.slice(0, limit).map(withoutSteps), next_cursor: null })
  }),

  http.get(`${SESSION}/data-requests/:id`, ({ params }) => {
    const row = find(String(params.id))
    return row === undefined
      ? fail(404, 'data_request_not_found', 'no such data request')
      : HttpResponse.json(row)
  }),

  http.get(`${SESSION}/data-requests/:id/bundle`, ({ params }) => {
    const row = find(String(params.id))
    if (row === undefined) return fail(404, 'data_request_not_found', 'no such data request')
    if (row.bundle_available !== true) {
      return fail(
        404,
        'bundle_not_available',
        'the export is not finished, has expired, or this is not an export',
      )
    }
    return HttpResponse.json({
      schema_version: 1,
      request_id: row.request_id,
      player_id: row.player_id,
      generated_at: row.finished_at,
      services: { session: { schema_version: 1, service: 'session', data: { profile: [] } } },
      not_asked: ['telemetry'],
    })
  }),

  http.post(`${SESSION}/players/:id/data-requests`, async ({ params, request }) => {
    const player = String(params.id)
    if (!UUID.test(player)) return fail(400, 'validation_failed', 'id must be a UUID')
    let body: { kind?: unknown; reason?: unknown }
    try {
      body = (await request.json()) as typeof body
    } catch {
      return fail(400, 'invalid_body', 'request body is not valid JSON')
    }
    if (body.kind !== 'export' && body.kind !== 'erase') {
      return fail(400, 'validation_failed', 'kind must be export or erase')
    }
    const reason = typeof body.reason === 'string' ? body.reason.trim() : ''
    if ([...reason].length < 8)
      return fail(422, 'reason_required', 'reason must be at least 8 characters')
    const open = rows.find(
      (row) =>
        row.player_id === player &&
        row.kind === body.kind &&
        (row.state === 'queued' || row.state === 'running'),
    )
    if (open !== undefined) return HttpResponse.json(open, { status: 200 })
    seq += 1
    const now = new Date().toISOString()
    const row: Row = {
      request_id: `7a0e0000-0000-4000-8000-${(0xb00 + seq).toString(16).padStart(12, '0')}`,
      player_id: player,
      kind: body.kind,
      origin: 'staff',
      state: 'done',
      not_before: now,
      created_at: now,
      updated_at: now,
      finished_at: now,
      bundle_available: body.kind === 'export',
      bundle_expires_at:
        body.kind === 'export' ? new Date(Date.now() + 7 * 86400_000).toISOString() : null,
      cancellable: false,
      requested_by: 'usr_admin',
      requested_by_name: 'Admin',
      reason,
      attempts: 1,
      steps: finished(body.kind, player, now),
    }
    rows.push(row)
    return HttpResponse.json(row, { status: 202 })
  }),

  http.post(`${SESSION}/data-requests/:id/cancel`, ({ params }) => {
    const row = find(String(params.id))
    if (row === undefined) return fail(404, 'data_request_not_found', 'no such data request')
    if (row.state !== 'queued' || row.attempts !== 0) {
      return fail(
        409,
        'data_request_started',
        'the data request is not in a state that allows this',
      )
    }
    Object.assign(row, {
      state: 'cancelled',
      cancellable: false,
      finished_at: new Date().toISOString(),
    })
    return HttpResponse.json(row)
  }),

  http.post(`${SESSION}/data-requests/:id/retry`, ({ params }) => {
    const row = find(String(params.id))
    if (row === undefined) return fail(404, 'data_request_not_found', 'no such data request')
    if (row.state !== 'failed') {
      return fail(
        409,
        'data_request_started',
        'the data request is not in a state that allows this',
      )
    }
    const steps = (row.steps as Record<string, unknown>[]).map((step) =>
      step.state === 'failed' ? { ...step, state: 'pending', attempts: 0, last_error: '' } : step,
    )
    Object.assign(row, { state: 'queued', last_error: '', finished_at: null, steps })
    return HttpResponse.json(row)
  }),
]
