import { request } from '@/api/client'
import { ApiError } from '@/api/errors'
import { arrayIn, nullableStr, num, objectIn, recordsIn, str, isRecord } from '@/api/shape'

/**
 * The staff player client, coded against Session's `internal/api/admin.go` (the list
 * and the detail) and `internal/api/timeline.go` (the timeline), and against
 * `services/session/openapi/admin-players.yaml`.
 *
 * The paths are the ones gateway_dev forwards unstripped (`/api/admin/session/`, a
 * viewer prefix). The list, the detail and the timeline are reads; `disbandParty` is the one
 * write, a `live_ops` route.
 *
 * `playerDetail` in admin.go carries `created_at`, `name_changed_at` (null when the player
 * never renamed) and `ext` (the stored object, `{}` when empty, as GET /me serves it).
 * `session_started_at`, `match` and `client_release` are always null today; the page says
 * so rather than showing a blank that looks like data.
 */

const BASE = '/api/admin/session'

/** The presence statuses Session reports. `offline` is "no lease", not a stored state. */
export const PRESENCE_STATUSES = ['online', 'in_menus', 'in_game', 'away', 'offline'] as const

export interface PlayerRow {
  id: string
  displayName: string
  discriminator: number
  status: string
  partyId: string | null
  /** Null once the presence lease has gone: that is where the time lives. */
  lastSeenAt: string | null
}

export interface PlayerPage {
  items: PlayerRow[]
  /** Follow it until it is null: a page filtered by status can be short, or empty. */
  nextCursor: string | null
}

export interface PlayerQuery {
  /** A player id, a name with its four-digit tag after a hash sign, or the start of a name. */
  q?: string
  status?: string
  cursor?: string | null
  limit?: number
}

export interface PartyMember {
  id: string
  displayName: string
  discriminator: number
  status: string
}

export interface PlayerParty {
  id: string
  state: string
  members: PartyMember[]
}

export interface PlayerDetail {
  id: string
  displayName: string
  discriminator: number
  createdAt: string
  /** Null when the player has never renamed. */
  nameChangedAt: string | null
  /** The player's stored extension object; empty when nothing is written. */
  ext: Record<string, unknown>
  status: string
  lastSeenAt: string | null
  sessionStartedAt: string | null
  party: PlayerParty | null
  /**
   * The player's ways to sign in, read by Session from Auth (design/21 §9). Null means Auth
   * could not be asked (or an older Session sent no field), so the page says "unavailable";
   * an empty list means nothing is linked.
   */
  linkedAccounts: LinkedAccount[] | null
}

/** One sign-in method of a player. Never a credential or a stored hash. */
export interface LinkedAccount {
  /** device, steam, google, or a configured OAuth provider's name. */
  method: string
  linkedAt: string
  lastLoginAt: string | null
  /** Safe to show: a SteamID, or the last four characters of a Google id. Null for a device. */
  displayHint: string | null
}

/** linked_accounts as the page reads it: a list, or null when it is absent or not a list. */
export function readLinkedAccounts(raw: unknown): LinkedAccount[] | null {
  if (!Array.isArray(raw)) return null
  return raw.filter(isRecord).map((row) => ({
    method: str(row.method),
    linkedAt: str(row.linked_at),
    lastLoginAt: nullableStr(row.last_login_at),
    displayHint: nullableStr(row.display_hint),
  }))
}

export interface TimelineDetail {
  partyId: string
  matchId: string
  status: string
  reason: string
}

export interface TimelineEvent {
  at: string
  kind: string
  detail: TimelineDetail
}

export interface TimelinePage {
  events: TimelineEvent[]
  nextCursor: string | null
}

export function playerTag(player: { displayName: string; discriminator: number }): string {
  return `${player.displayName}#${String(player.discriminator).padStart(4, '0')}`
}

function readRow(row: Record<string, unknown>): PlayerRow {
  return {
    id: str(row.player_id),
    displayName: str(row.display_name),
    discriminator: num(row.discriminator),
    status: str(row.status, 'offline'),
    partyId: nullableStr(row.party_id),
    lastSeenAt: nullableStr(row.last_seen_at),
  }
}

export async function listPlayers(
  query: PlayerQuery = {},
  signal?: AbortSignal,
): Promise<PlayerPage> {
  const params = new URLSearchParams()
  if (query.q !== undefined && query.q !== '') params.set('q', query.q)
  if (query.status !== undefined && query.status !== '') params.set('status', query.status)
  if (query.cursor !== undefined && query.cursor !== null) params.set('cursor', query.cursor)
  if (query.limit !== undefined) params.set('limit', String(query.limit))
  const suffix = params.size > 0 ? `?${params.toString()}` : ''
  const path = `${BASE}/players${suffix}`
  const body = await request<unknown>(path, { signal })
  return {
    items: recordsIn(body, 'items', path).map(readRow),
    nextCursor: nullableStr(objectIn(body, path).next_cursor),
  }
}

function readParty(value: unknown): PlayerParty | null {
  if (!isRecord(value)) return null
  const members = Array.isArray(value.members) ? value.members.filter(isRecord) : []
  return {
    id: str(value.id),
    state: str(value.state),
    members: members.map((member) => ({
      id: str(member.player_id),
      displayName: str(member.display_name),
      discriminator: num(member.discriminator),
      status: str(member.status, 'offline'),
    })),
  }
}

export async function getPlayer(id: string, signal?: AbortSignal): Promise<PlayerDetail> {
  const path = `${BASE}/players/${encodeURIComponent(id)}`
  const body = objectIn(await request<unknown>(path, { signal }), path)
  return {
    id: str(body.player_id),
    displayName: str(body.display_name),
    discriminator: num(body.discriminator),
    createdAt: str(body.created_at),
    nameChangedAt: nullableStr(body.name_changed_at),
    ext: isRecord(body.ext) ? body.ext : {},
    status: str(body.status, 'offline'),
    lastSeenAt: nullableStr(body.last_seen_at),
    sessionStartedAt: nullableStr(body.session_started_at),
    party: readParty(body.party),
    linkedAccounts: readLinkedAccounts(body.linked_accounts),
  }
}

export async function getTimeline(
  id: string,
  query: { cursor?: string | null; limit?: number } = {},
  signal?: AbortSignal,
): Promise<TimelinePage> {
  const params = new URLSearchParams()
  if (query.cursor !== undefined && query.cursor !== null) params.set('cursor', query.cursor)
  if (query.limit !== undefined) params.set('limit', String(query.limit))
  const suffix = params.size > 0 ? `?${params.toString()}` : ''
  const path = `${BASE}/players/${encodeURIComponent(id)}/timeline${suffix}`
  const body = await request<unknown>(path, { signal })
  // Checked for the key, then read as records: a non-array `events` is the wrong service.
  arrayIn(body, 'events', path)
  return {
    events: recordsIn(body, 'events', path).map((row) => {
      const detail = isRecord(row.detail) ? row.detail : {}
      return {
        at: str(row.at),
        kind: str(row.kind),
        detail: {
          partyId: str(detail.party_id),
          matchId: str(detail.match_id),
          status: str(detail.status),
          reason: str(detail.reason),
        },
      }
    }),
    nextCursor: nullableStr(objectIn(body, path).next_cursor),
  }
}

// ---------------------------------------------------------------------------
// Force-disband
// ---------------------------------------------------------------------------

/** The shortest reason Session accepts: 06-admin-webui rule 4, which every staff action shares. */
export const DISBAND_REASON_MIN = 8

/** The longest reason Session keeps. */
export const DISBAND_REASON_MAX = 500

/** A reason's problem in words, or null. Session checks the same bounds; this spares a round trip. */
export function disbandReasonProblem(reason: string): string | null {
  const length = [...reason.trim()].length
  if (length < DISBAND_REASON_MIN) {
    return `Give a reason of at least ${DISBAND_REASON_MIN} characters: it is the audit record.`
  }
  if (length > DISBAND_REASON_MAX) return `Keep the reason to ${DISBAND_REASON_MAX} characters.`
  return null
}

/** What a force-disband answered: who was in the party, when, and the audit entry it wrote. */
export interface DisbandResult {
  partyId: string
  disbandedAt: string
  /** The audit entry's id, which the merged audit page lists under the `session` source. */
  auditId: string
  members: { id: string; displayName: string; discriminator: number }[]
}

/**
 * `POST /api/admin/session/parties/{party_id}/disband` (`live_ops`).
 *
 * `expectedMemberCount` is how many members the operator saw. Session refuses with `409
 * stale_party` when the party has changed since, so a disband never lands on a party the
 * person did not review. A match already running is not cancelled; every member is told.
 * The write is not idempotent, and does not need to be: a second call finds no party (404).
 */
export async function disbandParty(
  partyId: string,
  input: { reason: string; expectedMemberCount: number },
  signal?: AbortSignal,
): Promise<DisbandResult> {
  const path = `${BASE}/parties/${encodeURIComponent(partyId)}/disband`
  const body = objectIn(
    await request<unknown>(path, {
      method: 'POST',
      body: { reason: input.reason.trim(), expected_member_count: input.expectedMemberCount },
      signal,
    }),
    path,
  )
  return {
    partyId: str(body.party_id),
    disbandedAt: str(body.disbanded_at),
    auditId: str(body.audit_id),
    members: (Array.isArray(body.members) ? body.members : []).filter(isRecord).map((member) => ({
      id: str(member.player_id),
      displayName: str(member.display_name),
      discriminator: num(member.discriminator),
    })),
  }
}

/** The party's members changed since the operator looked (409). */
export function isStaleParty(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'stale_party'
}

/** How many members the party has now, from a `stale_party` refusal; null if it did not say. */
export function currentMemberCount(error: unknown): number | null {
  if (!isStaleParty(error) || !(error instanceof ApiError) || !isRecord(error.details)) return null
  const count = error.details.current_member_count
  return typeof count === 'number' ? count : null
}

/** There is no such party any more: it was disbanded, or emptied, since the page read it (404). */
export function isPartyGone(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'party_not_found'
}
