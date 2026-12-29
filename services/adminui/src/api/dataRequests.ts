import { request } from '@/api/client'
import { ApiError } from '@/api/errors'
import type { StatusKind } from '@/components/ui'
import { isRecord, nullableNum, nullableStr, num, objectIn, recordsIn, str } from '@/api/shape'

/**
 * The staff client for a player's export and erasure requests (design/41), coded against
 * Session's `internal/api/datarequests.go` and `services/session/openapi/admin-players.yaml`.
 *
 * A request records that someone asked; Session's worker then asks every service that
 * holds the player's data in turn and writes what each did as one step. The queue and one
 * request are viewer reads; asking, downloading, cancelling and retrying are admin (Session
 * and gateway_dev both hold that bar).
 */

const BASE = '/api/admin/session'

export const REQUEST_STATES = ['queued', 'running', 'done', 'failed', 'cancelled'] as const
export type RequestKind = 'export' | 'erase'

/** What one service did to one table, from an erasure step's outcome. */
export interface StepAction {
  table: string
  /** deleted, anonymised or kept. */
  rule: string
  rows: number
  note: string
}

export interface DataRequestStep {
  service: string
  /** pending, done, skipped or failed. */
  state: string
  attempts: number
  finishedAt: string | null
  lastError: string
  /** An erasure's actions; empty for an export or a step that has not run. */
  actions: StepAction[]
  /** A finished export step keeps only its size. */
  exportedBytes: number | null
  /** Why a step was skipped (the service is not configured on this deployment). */
  skipped: string | null
}

export interface DataRequest {
  id: string
  playerId: string
  kind: string
  origin: string
  state: string
  notBefore: string
  createdAt: string
  updatedAt: string
  finishedAt: string | null
  bundleAvailable: boolean
  bundleExpiresAt: string | null
  cancellable: boolean
  requestedBy: string
  requestedByName: string
  reason: string
  attempts: number
  lastError: string
  steps: DataRequestStep[]
}

export interface DataRequestPage {
  items: DataRequest[]
  nextCursor: string | null
}

export interface DataRequestQuery {
  state?: string
  playerId?: string
  cursor?: string | null
  limit?: number
}

function readActions(outcome: Record<string, unknown>): StepAction[] {
  const raw = Array.isArray(outcome.actions) ? outcome.actions : []
  return raw.filter(isRecord).map((row) => ({
    table: str(row.table),
    rule: str(row.rule),
    rows: num(row.rows),
    note: str(row.note),
  }))
}

function readStep(row: Record<string, unknown>): DataRequestStep {
  const outcome = isRecord(row.outcome) ? row.outcome : {}
  return {
    service: str(row.service),
    state: str(row.state),
    attempts: num(row.attempts),
    finishedAt: nullableStr(row.finished_at),
    lastError: str(row.last_error),
    actions: readActions(outcome),
    exportedBytes: nullableNum(outcome.exported_bytes),
    skipped: nullableStr(outcome.skipped),
  }
}

export function readDataRequest(row: Record<string, unknown>): DataRequest {
  const steps = Array.isArray(row.steps) ? row.steps.filter(isRecord) : []
  return {
    id: str(row.request_id),
    playerId: str(row.player_id),
    kind: str(row.kind),
    origin: str(row.origin),
    state: str(row.state),
    notBefore: str(row.not_before),
    createdAt: str(row.created_at),
    updatedAt: str(row.updated_at),
    finishedAt: nullableStr(row.finished_at),
    bundleAvailable: row.bundle_available === true,
    bundleExpiresAt: nullableStr(row.bundle_expires_at),
    cancellable: row.cancellable === true,
    requestedBy: str(row.requested_by),
    requestedByName: str(row.requested_by_name),
    reason: str(row.reason),
    attempts: num(row.attempts),
    lastError: str(row.last_error),
    steps: steps.map(readStep),
  }
}

/** `GET /api/admin/session/data-requests` (viewer): the queue, newest first, without steps. */
export async function listDataRequests(
  query: DataRequestQuery = {},
  signal?: AbortSignal,
): Promise<DataRequestPage> {
  const params = new URLSearchParams()
  if (query.state !== undefined && query.state !== '') params.set('state', query.state)
  if (query.playerId !== undefined && query.playerId !== '') params.set('player_id', query.playerId)
  if (query.cursor !== undefined && query.cursor !== null) params.set('cursor', query.cursor)
  if (query.limit !== undefined) params.set('limit', String(query.limit))
  const suffix = params.size > 0 ? `?${params.toString()}` : ''
  const path = `${BASE}/data-requests${suffix}`
  const body = await request<unknown>(path, { signal })
  return {
    items: recordsIn(body, 'items', path).map(readDataRequest),
    nextCursor: nullableStr(objectIn(body, path).next_cursor),
  }
}

/** `GET /api/admin/session/data-requests/{id}` (viewer): one request with every step. */
export async function getDataRequest(id: string, signal?: AbortSignal): Promise<DataRequest> {
  const path = `${BASE}/data-requests/${encodeURIComponent(id)}`
  return readDataRequest(objectIn(await request<unknown>(path, { signal }), path))
}

export const REQUEST_REASON_MIN = 8
export const REQUEST_REASON_MAX = 500

/** A reason's problem in words, or null. Session checks the same bounds. */
export function requestReasonProblem(reason: string): string | null {
  const length = [...reason.trim()].length
  if (length < REQUEST_REASON_MIN) {
    return `Give a reason of at least ${REQUEST_REASON_MIN} characters: it is the audit record.`
  }
  if (length > REQUEST_REASON_MAX) return `Keep the reason to ${REQUEST_REASON_MAX} characters.`
  return null
}

/**
 * `POST /api/admin/session/players/{id}/data-requests` (admin). Due at once: a staff request
 * has no cool-down. When the player already has an open request of that kind Session answers
 * that one instead of making a second, so the answer may be a request someone else made.
 */
export async function createDataRequest(
  playerId: string,
  input: { kind: RequestKind; reason: string },
  signal?: AbortSignal,
): Promise<DataRequest> {
  const path = `${BASE}/players/${encodeURIComponent(playerId)}/data-requests`
  const body = await request<unknown>(path, {
    method: 'POST',
    body: { kind: input.kind, reason: input.reason.trim() },
    signal,
  })
  return readDataRequest(objectIn(body, path))
}

/** `POST .../data-requests/{id}/cancel` (admin): only a request nothing has acted on. */
export async function cancelDataRequest(id: string, signal?: AbortSignal): Promise<DataRequest> {
  const path = `${BASE}/data-requests/${encodeURIComponent(id)}/cancel`
  return readDataRequest(objectIn(await request<unknown>(path, { method: 'POST', signal }), path))
}

/** `POST .../data-requests/{id}/retry` (admin): a failed request, its failed steps again. */
export async function retryDataRequest(id: string, signal?: AbortSignal): Promise<DataRequest> {
  const path = `${BASE}/data-requests/${encodeURIComponent(id)}/retry`
  return readDataRequest(objectIn(await request<unknown>(path, { method: 'POST', signal }), path))
}

/** `GET .../data-requests/{id}/bundle` (admin): the finished export, one JSON document. */
export async function getBundle(id: string, signal?: AbortSignal): Promise<unknown> {
  return request<unknown>(`${BASE}/data-requests/${encodeURIComponent(id)}/bundle`, { signal })
}

/** Saves a bundle as a JSON file. A no-op where the download APIs do not exist. */
export function saveBundle(id: string, bundle: unknown): void {
  if (typeof document === 'undefined' || typeof URL.createObjectURL !== 'function') return
  const blob = new Blob([JSON.stringify(bundle, null, 2)], { type: 'application/json' })
  const url = URL.createObjectURL(blob)
  const anchor = document.createElement('a')
  anchor.href = url
  anchor.download = `player-data-${id}.json`
  anchor.click()
  URL.revokeObjectURL(url)
}

/** The request has started: some service has acted on it, so it cannot be cancelled (409). */
export function isRequestStarted(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'data_request_started'
}

/** A label for a request's or a step's state. */
export function stateKind(state: string): StatusKind {
  switch (state) {
    case 'done':
      return 'ok'
    case 'running':
    case 'queued':
    case 'pending':
      return 'info'
    case 'skipped':
      return 'warn'
    case 'failed':
      return 'danger'
    default:
      return 'neutral'
  }
}
