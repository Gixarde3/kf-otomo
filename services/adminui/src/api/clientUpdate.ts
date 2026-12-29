import { request } from '@/api/client'
import { ApiError } from '@/api/errors'
import { objectIn, recordsIn, str } from '@/api/shape'
import { readDetails, type GateDetails } from '@/liveops/blockedClient'
import { readBlock, type ClientUpdateBlock } from '@/liveops/clientUpdate'

/**
 * The client update calls on Config's release routes (design/23-update-gate.md UG-5,
 * 02-ops-gates R9 to R15).
 *
 * A channel's client update is not a document of its own: it rides on a release, so it
 * versions and rolls back with it. Reading it is reading the head release; changing it is
 * republishing the head with a new block and nothing else; undoing it is rolling the
 * channel back. This module is those three seams and nothing more.
 *
 * It is separate from `config.ts` on purpose. A release row there is read without its
 * `client_update`, and widening that type would ripple through every page that builds one;
 * the page that needs the block asks for it here.
 */

const BASE = '/api/admin/config/channels'

/** A release's row, as much of it as this page needs. */
export interface GateRelease {
  releaseId: number
  channel: string
  minClientVersion: string
  message: string
  createdBy: string
  createdAt: string
  /** The block the release carries, or null when it carries none. */
  clientUpdate: ClientUpdateBlock | null
}

function readRow(row: Record<string, unknown>): GateRelease {
  return {
    releaseId: typeof row.release_id === 'number' ? row.release_id : 0,
    channel: str(row.channel),
    minClientVersion: str(row.min_client_version),
    message: str(row.message),
    createdBy: str(row.created_by),
    createdAt: str(row.created_at),
    clientUpdate: readBlock(row.client_update),
  }
}

function historyPath(channel: string, query: Record<string, number>): string {
  const params = new URLSearchParams()
  for (const [key, value] of Object.entries(query)) params.set(key, String(value))
  return `${BASE}/${encodeURIComponent(channel)}/releases?${params.toString()}`
}

/** One page of the history, as rows with the head's id. */
async function readHistory(
  channel: string,
  query: Record<string, number>,
  signal?: AbortSignal,
): Promise<{ headReleaseId: number; rows: GateRelease[] }> {
  const path = historyPath(channel, query)
  const body = objectIn(await request<unknown>(path, { signal }), path)
  const head = body.head_release_id
  return {
    headReleaseId: typeof head === 'number' ? head : 0,
    rows: recordsIn(body, 'releases', path).map(readRow),
  }
}

/**
 * The channel's head release with its block, or null when the channel has no release yet
 * (there is nothing to republish, so there is no gate to edit).
 *
 * After a rollback the head is not the newest row, so the id the history states is the
 * authority and the row is fetched by it when it is not on the first page.
 */
export async function getHeadGate(
  channel: string,
  signal?: AbortSignal,
): Promise<GateRelease | null> {
  const first = await readHistory(channel, { limit: 1 }, signal)
  if (first.headReleaseId === 0) return null
  const onPage = first.rows.find((row) => row.releaseId === first.headReleaseId)
  if (onPage !== undefined) return onPage

  const exact = await readHistory(channel, { before: first.headReleaseId + 1, limit: 1 }, signal)
  return exact.rows.find((row) => row.releaseId === first.headReleaseId) ?? null
}

/** The release just below `releaseId`, or null when it is the first: what a rollback restores. */
export async function getPreviousGate(
  channel: string,
  releaseId: number,
  signal?: AbortSignal,
): Promise<GateRelease | null> {
  const page = await readHistory(channel, { before: releaseId, limit: 1 }, signal)
  return page.rows[0] ?? null
}

/** The sample client a preview renders for. */
export interface PreviewClient {
  platform: string
  version: string
  launcher: string
  locale: string
}

export interface PreviewInput {
  /** The head the block is previewed against. */
  baseReleaseId: number
  /** The release's own minimum; it must equal the block's `min_version.default`. */
  minClientVersion: string
  /** The block, or null to preview a channel with no gate. */
  block: ClientUpdateBlock | null
  client: PreviewClient
}

/** What a client like the sample would get: let through, or the exact 426 and its token. */
export interface PreviewResult {
  decision: 'allow' | 'block'
  /** `current`, `outdated`, `missing`, `invalid` or `unchecked`. */
  result: string
  status: number
  /** The 426's message, in the sample client's language; empty when it would be let through. */
  message: string
  details: GateDetails | null
  /** The token a publish that raises a minimum must return. */
  previewId: string
}

/**
 * `POST …/client_update/preview` — what the sample client would receive, rendered by the
 * same code the enforcers answer with, and the token that proves this block was previewed.
 * A viewer may call it; it changes nothing.
 */
export async function previewClientUpdate(
  channel: string,
  input: PreviewInput,
  signal?: AbortSignal,
): Promise<PreviewResult> {
  const path = `${BASE}/${encodeURIComponent(channel)}/client_update/preview`
  const body = objectIn(
    await request<unknown>(path, {
      method: 'POST',
      signal,
      mutates: false,
      body: {
        base_release_id: input.baseReleaseId,
        min_client_version: input.minClientVersion,
        client_update: input.block,
        client: input.client,
      },
    }),
    path,
  )
  const error =
    typeof body.body === 'object' && body.body !== null
      ? ((body.body as Record<string, unknown>).error as Record<string, unknown> | undefined)
      : undefined
  return {
    decision: body.decision === 'block' ? 'block' : 'allow',
    result: str(body.result),
    status: typeof body.status === 'number' ? body.status : 200,
    message: str(error?.message),
    details: error === undefined ? null : readDetails(error.details),
    previewId: str(body.preview_id),
  }
}

export interface PublishInput {
  baseReleaseId: number
  /** The new block, or null to remove the gate. */
  block: ClientUpdateBlock | null
  /** The preview token, required when the block raises a minimum. */
  previewId?: string
  /** The release's message, which is also its audit note. */
  message: string
}

/**
 * `POST …/client_update` — republishes the head with this block and nothing else changed.
 * Answers with the new release. Refusals the page branches on: `403 insufficient_role`
 * naming the version field (a minimum or the latest version needs admin), `422
 * preview_required` (a raised minimum was not previewed), `409 stale_release` (the channel
 * moved) and `400 invalid_client_update` naming the field.
 */
export async function publishClientUpdate(
  channel: string,
  input: PublishInput,
  signal?: AbortSignal,
): Promise<GateRelease> {
  const path = `${BASE}/${encodeURIComponent(channel)}/client_update`
  const body: Record<string, unknown> = {
    base_release_id: input.baseReleaseId,
    client_update: input.block,
    message: input.message,
  }
  if (input.previewId !== undefined && input.previewId !== '') body.preview_id = input.previewId
  return readRow(objectIn(await request<unknown>(path, { method: 'POST', body, signal }), path))
}

/** The raised minimum was not previewed, or the preview no longer matches what is being sent. */
export function isPreviewRequired(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'preview_required'
}

/** The change needs the admin role: a minimum or the latest version. */
export function isVersionsAdminOnly(error: unknown): boolean {
  return (
    error instanceof ApiError &&
    error.code === 'insufficient_role' &&
    /client_update/.test(error.message)
  )
}
