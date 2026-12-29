import { http, HttpResponse } from 'msw'
import { beforeEach, describe, expect, it } from 'vitest'

import { resetClient } from '@/api/client'
import {
  cancelDataRequest,
  createDataRequest,
  getBundle,
  getDataRequest,
  isRequestStarted,
  listDataRequests,
  requestReasonProblem,
  retryDataRequest,
  stateKind,
} from '@/api/dataRequests'
import { resetDataRequestsMock } from '@/mocks/dataRequests'
import { server } from '@/mocks/server'

/**
 * The data request client against the fixture API, whose bodies are the shapes Session's
 * `internal/api/datarequests.go` writes (see src/mocks/dataRequests.ts).
 */

const MIKA = '0a7e0000-0000-4000-8000-000000000001'
const DONE_EXPORT = '7a0e0000-0000-4000-8000-0000000000a1'
const FAILED_ERASE = '7a0e0000-0000-4000-8000-0000000000a2'
const QUEUED_ERASE = '7a0e0000-0000-4000-8000-0000000000a3'

beforeEach(() => {
  resetClient()
  resetDataRequestsMock()
})

describe('listDataRequests', () => {
  it('sends state, player_id, cursor and limit as the API names them', async () => {
    let seen = ''
    server.use(
      http.get('/api/admin/session/data-requests', ({ request }) => {
        seen = new URL(request.url).search
        return HttpResponse.json({ items: [], next_cursor: null })
      }),
    )
    await listDataRequests({ state: 'failed', playerId: MIKA, cursor: 'c1', limit: 10 })
    const params = new URLSearchParams(seen)
    expect(params.get('state')).toBe('failed')
    expect(params.get('player_id')).toBe(MIKA)
    expect(params.get('cursor')).toBe('c1')
    expect(params.get('limit')).toBe('10')
  })

  it('filters by player and by state', async () => {
    const mine = await listDataRequests({ playerId: MIKA })
    expect(mine.items.map((r) => r.id).sort()).toEqual([DONE_EXPORT, QUEUED_ERASE])
    const failed = await listDataRequests({ state: 'failed' })
    expect(failed.items.map((r) => r.id)).toEqual([FAILED_ERASE])
    expect(failed.nextCursor).toBeNull()
  })

  it('is an ApiError when the answer is not a page', async () => {
    server.use(http.get('/api/admin/session/data-requests', () => HttpResponse.json({ nope: 1 })))
    await expect(listDataRequests()).rejects.toMatchObject({ code: 'internal' })
  })
})

describe('getDataRequest', () => {
  it('reads each step: actions, exported bytes, the skipped reason and errors', async () => {
    const erase = await getDataRequest(FAILED_ERASE)
    expect(erase.state).toBe('failed')
    expect(erase.reason).toBe('erasure requested by the player by email')
    const matchmaker = erase.steps.find((s) => s.service === 'matchmaker')
    expect(matchmaker?.actions).toContainEqual({
      table: 'match_player',
      rule: 'anonymised',
      rows: 12,
      note: "other players' match history stays coherent",
    })
    expect(erase.steps.find((s) => s.service === 'telemetry')?.skipped).toBe(
      'not configured on this deployment',
    )
    expect(erase.steps.find((s) => s.service === 'economy')?.lastError).toBe('economy answered 503')

    const exp = await getDataRequest(DONE_EXPORT)
    expect(exp.bundleAvailable).toBe(true)
    expect(exp.steps[0].exportedBytes).toBe(1840)
    expect(exp.steps[0].actions).toEqual([])
  })

  it('maps a missing request onto its code', async () => {
    await expect(getDataRequest('7a0e0000-0000-4000-8000-0000000000ff')).rejects.toMatchObject({
      status: 404,
      code: 'data_request_not_found',
    })
  })
})

describe('createDataRequest', () => {
  it('posts the kind and the trimmed reason', async () => {
    let body: unknown = null
    server.use(
      http.post('/api/admin/session/players/:id/data-requests', async ({ request }) => {
        body = await request.json()
        return HttpResponse.json(
          { request_id: 'r1', player_id: MIKA, kind: 'export', state: 'queued' },
          { status: 202 },
        )
      }),
    )
    const made = await createDataRequest(MIKA, { kind: 'export', reason: '  access request  ' })
    expect(body).toEqual({ kind: 'export', reason: 'access request' })
    expect(made.id).toBe('r1')
  })

  it('answers the open request of that kind instead of a second', async () => {
    const open = await createDataRequest(MIKA, { kind: 'erase', reason: 'requested by email' })
    expect(open.id).toBe(QUEUED_ERASE)
  })

  it('refuses a short reason with reason_required', async () => {
    await expect(
      createDataRequest(MIKA, { kind: 'export', reason: 'short' }),
    ).rejects.toMatchObject({
      status: 422,
      code: 'reason_required',
    })
  })
})

describe('cancel, retry and the bundle', () => {
  it('cancels an untouched request and refuses a started one', async () => {
    expect((await cancelDataRequest(QUEUED_ERASE)).state).toBe('cancelled')
    const refused = await cancelDataRequest(DONE_EXPORT).catch((error: unknown) => error)
    expect(isRequestStarted(refused)).toBe(true)
  })

  it('retries a failed request with its failed steps pending again', async () => {
    const again = await retryDataRequest(FAILED_ERASE)
    expect(again.state).toBe('queued')
    expect(again.steps.find((s) => s.service === 'economy')?.state).toBe('pending')
    expect(again.steps.find((s) => s.service === 'chat')?.state).toBe('done')
  })

  it('reads the bundle of a finished export, and refuses an erasure', async () => {
    const bundle = (await getBundle(DONE_EXPORT)) as { player_id: string }
    expect(bundle.player_id).toBe(MIKA)
    await expect(getBundle(FAILED_ERASE)).rejects.toMatchObject({ code: 'bundle_not_available' })
  })
})

describe('helpers', () => {
  it('checks the reason as Session does', () => {
    expect(requestReasonProblem('short')).not.toBeNull()
    expect(requestReasonProblem('long enough')).toBeNull()
    expect(requestReasonProblem('x'.repeat(501))).not.toBeNull()
  })

  it('paints the states', () => {
    expect(stateKind('done')).toBe('ok')
    expect(stateKind('failed')).toBe('danger')
    expect(stateKind('skipped')).toBe('warn')
    expect(stateKind('queued')).toBe('info')
  })
})
