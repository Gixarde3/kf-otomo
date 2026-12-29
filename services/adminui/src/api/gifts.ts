import { request } from '@/api/client'
import { arrayIn, isRecord, nullableStr, num, objectIn, str, wrongShape } from '@/api/shape'

/**
 * Gift campaigns: rewards sent to players' in-game gift box, coded against Economy's
 * `internal/api/gifts.go` and `internal/gift`.
 *
 * A campaign names a gift kind and one of its reward classes (never an amount), a title and a
 * note the player reads, a window, and an audience: `all` (every player who opens their gift
 * box while it is open: a maintenance compensation) or `players` (a list). Nothing is written
 * per player when it is sent; each player's gift is minted by their next gift-box read inside
 * the window. Reads are `viewer`; sending and cancelling are `live_ops`
 * (gateway_dev's two literal rows, and Economy's own route table).
 *
 * What a reader would not guess from the Go:
 *
 *  - `contents` is what the class pays under the rules in force now, read at request time. It is
 *    empty when the class has left the rules (a delivered gift of it then cannot be opened).
 *  - `delivered`, `opened` and `withdrawn` are counts of entitlement rows: players reached, of
 *    them how many opened, and how many unopened gifts a cancellation took back.
 *  - A repeated `idempotency_key` answers the campaign it made (`replayed: true`); a different
 *    campaign under the same key is `409 idempotency_key_reused`.
 */

const BASE = '/api/admin/economy'

export type GiftAudience = 'all' | 'players'
export type CampaignStatus = 'scheduled' | 'open' | 'ended' | 'cancelled'

/** One thing a class pays: an amount of a currency or of an item. */
export interface GiftContent {
  currency: string
  item: string
  amount: number
}

export interface GiftClassOption {
  class: string
  contents: GiftContent[]
}

export interface GiftKindOption {
  kind: string
  description: string
  classes: GiftClassOption[]
}

export interface GiftCampaign {
  id: string
  title: string
  message: string
  kind: string
  class: string
  contents: GiftContent[]
  audience: GiftAudience
  recipients: number
  /** For audience `all`: only accounts made before this receive it. Null is every player. */
  eligibleBefore: string | null
  startsAt: string
  endsAt: string
  reason: string
  createdBy: string
  createdAt: string
  cancelledAt: string | null
  cancelledBy: string
  cancelReason: string
  status: CampaignStatus
  delivered: number
  opened: number
  withdrawn: number
}

export interface CampaignInput {
  title: string
  message: string
  kind: string
  class: string
  audience: GiftAudience
  playerIds: string[]
  /** Audience `all` only: keep it to accounts made before the start, so new accounts cannot collect it. */
  existingOnly: boolean
  /** An ISO instant, or '' for "now". */
  startsAt: string
  endsAt: string
  reason: string
  idempotencyKey: string
}

export const TITLE_MAX = 80
export const MESSAGE_MAX = 1000
export const REASON_MAX = 280
export const RECIPIENTS_MAX = 5000
export const WINDOW_MAX_DAYS = 90

function readContents(value: unknown, path: string): GiftContent[] {
  if (value === null || value === undefined) return []
  if (!Array.isArray(value)) throw wrongShape(path, '`contents` as an array')
  return value.filter(isRecord).map((row) => ({
    currency: str(row.currency),
    item: str(row.item),
    amount: num(row.amount),
  }))
}

const STATUSES: readonly CampaignStatus[] = ['scheduled', 'open', 'ended', 'cancelled']

export function readCampaign(row: Record<string, unknown>, path: string): GiftCampaign {
  const status = str(row.status) as CampaignStatus
  return {
    id: str(row.id),
    title: str(row.title),
    message: str(row.message),
    kind: str(row.kind),
    class: str(row.class),
    contents: readContents(row.contents, path),
    audience: str(row.audience) === 'players' ? 'players' : 'all',
    recipients: num(row.recipients),
    eligibleBefore: nullableStr(row.eligible_before),
    startsAt: str(row.starts_at),
    endsAt: str(row.ends_at),
    reason: str(row.reason),
    createdBy: str(row.created_by),
    createdAt: str(row.created_at),
    cancelledAt: nullableStr(row.cancelled_at),
    cancelledBy: str(row.cancelled_by),
    cancelReason: str(row.cancel_reason),
    status: STATUSES.includes(status) ? status : 'ended',
    delivered: num(row.delivered),
    opened: num(row.opened),
    withdrawn: num(row.withdrawn),
  }
}

/** The gift kinds and the classes each may pay: the campaign form's menu. */
export async function getGiftOptions(signal?: AbortSignal): Promise<GiftKindOption[]> {
  const path = `${BASE}/gift-options`
  const body = objectIn(await request<unknown>(path, { signal }), path)
  const kinds = body.kinds === null ? [] : arrayIn(body, 'kinds', path)
  return kinds.filter(isRecord).map((kind) => ({
    kind: str(kind.kind),
    description: str(kind.description),
    classes: (Array.isArray(kind.classes) ? kind.classes : []).filter(isRecord).map((c) => ({
      class: str(c.class),
      contents: readContents(c.contents, path),
    })),
  }))
}

/** Campaigns, newest first: current ones, or every one with `includeEnded`. */
export async function listCampaigns(
  options: { includeEnded?: boolean } = {},
  signal?: AbortSignal,
): Promise<GiftCampaign[]> {
  const query = options.includeEnded === true ? '?include_ended=true' : ''
  const path = `${BASE}/gift-campaigns${query}`
  const body = objectIn(await request<unknown>(path, { signal }), path)
  const rows = body.campaigns === null ? [] : arrayIn(body, 'campaigns', path)
  return rows.filter(isRecord).map((row) => readCampaign(row, path))
}

export interface CampaignDetail {
  campaign: GiftCampaign
  playerIds: string[]
}

export async function getCampaign(id: string, signal?: AbortSignal): Promise<CampaignDetail> {
  const path = `${BASE}/gift-campaigns/${encodeURIComponent(id)}`
  const body = objectIn(await request<unknown>(path, { signal }), path)
  const ids = body.player_ids === null ? [] : arrayIn(body, 'player_ids', path)
  return {
    campaign: readCampaign(objectIn(body.campaign, path), path),
    playerIds: ids.map((v) => str(v)).filter((v) => v !== ''),
  }
}

export interface CreatedCampaign {
  campaign: GiftCampaign
  replayed: boolean
}

/** The wire body of a campaign. Times are sent as given (ISO instants); '' leaves the start to the server ("now"). */
export function campaignBody(input: CampaignInput): Record<string, unknown> {
  const body: Record<string, unknown> = {
    title: input.title.trim(),
    message: input.message.trim(),
    kind: input.kind,
    class: input.class,
    audience: input.audience,
    ends_at: input.endsAt,
    reason: input.reason.trim(),
    idempotency_key: input.idempotencyKey,
  }
  if (input.audience === 'players') body.player_ids = input.playerIds
  if (input.audience === 'all' && input.existingOnly) body.existing_players_only = true
  if (input.startsAt !== '') body.starts_at = input.startsAt
  return body
}

export async function createCampaign(input: CampaignInput): Promise<CreatedCampaign> {
  const path = `${BASE}/gift-campaigns`
  const raw = await request<unknown>(path, { method: 'POST', body: campaignBody(input) })
  const body = objectIn(raw, path)
  return {
    campaign: readCampaign(objectIn(body.campaign, path), path),
    replayed: body.replayed === true,
  }
}

export async function cancelCampaign(id: string, reason: string): Promise<GiftCampaign> {
  const path = `${BASE}/gift-campaigns/${encodeURIComponent(id)}/cancel`
  const raw = await request<unknown>(path, { method: 'POST', body: { reason: reason.trim() } })
  const body = objectIn(raw, path)
  return readCampaign(objectIn(body.campaign, path), path)
}

export function newCampaignKey(): string {
  const random =
    typeof globalThis.crypto?.randomUUID === 'function'
      ? globalThis.crypto.randomUUID()
      : `${Date.now().toString(16)}-${Math.random().toString(16).slice(2)}`
  return `admin-gift-${random}`
}

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

export interface ParsedPlayers {
  ids: string[]
  /** Pieces that are not player ids, as typed. */
  invalid: string[]
  /** How many ids were listed more than once (each is kept once). */
  duplicates: number
}

/**
 * Reads a pasted list of player ids: any mix of newlines, commas, semicolons, spaces and quotes,
 * as copied from a spreadsheet, a CSV export or a support ticket. Ids are lower-cased and kept
 * once each, in the order first listed.
 */
export function parsePlayerIds(text: string): ParsedPlayers {
  const pieces = text
    .split(/[\s,;"']+/)
    .map((p) => p.trim())
    .filter((p) => p !== '')
  const seen = new Set<string>()
  const ids: string[] = []
  const invalid: string[] = []
  let duplicates = 0
  for (const piece of pieces) {
    if (!UUID.test(piece)) {
      invalid.push(piece)
      continue
    }
    const id = piece.toLowerCase()
    if (seen.has(id)) {
      duplicates += 1
      continue
    }
    seen.add(id)
    ids.push(id)
  }
  return { ids, invalid, duplicates }
}

export interface CampaignProblems {
  title?: string
  message?: string
  class?: string
  players?: string
  window?: string
  reason?: string
}

/** What the form still needs, by field. Empty means it can be reviewed. */
export function campaignProblems(
  input: Omit<CampaignInput, 'idempotencyKey'>,
  parsed: ParsedPlayers,
  now: number = Date.now(),
): CampaignProblems {
  const problems: CampaignProblems = {}
  const title = input.title.trim()
  if (title === '') problems.title = 'Give the gift a title: it is what the player sees first.'
  else if ([...title].length > TITLE_MAX) problems.title = `At most ${TITLE_MAX} characters.`
  else if (/[\r\n\t]/.test(title)) problems.title = 'The title is one line.'
  if ([...input.message.trim()].length > MESSAGE_MAX) {
    problems.message = `At most ${MESSAGE_MAX} characters.`
  }
  if (input.kind === '' || input.class === '') problems.class = 'Choose what the gift contains.'
  if (input.audience === 'players') {
    if (parsed.invalid.length > 0) {
      problems.players = `${parsed.invalid.length} ${parsed.invalid.length === 1 ? 'entry is' : 'entries are'} not a player id: ${parsed.invalid.slice(0, 3).join(', ')}${parsed.invalid.length > 3 ? ', ...' : ''}`
    } else if (parsed.ids.length === 0) problems.players = 'Paste at least one player id.'
    else if (parsed.ids.length > RECIPIENTS_MAX) {
      problems.players = `At most ${RECIPIENTS_MAX} players; to reach everyone choose "Everyone".`
    }
  }
  const start = input.startsAt === '' ? now : Date.parse(input.startsAt)
  const end = Date.parse(input.endsAt)
  if (Number.isNaN(end)) problems.window = 'Choose when the gift stops being available.'
  else if (Number.isNaN(start)) problems.window = 'The start time is not a date.'
  else if (end <= now) problems.window = 'The end is in the past.'
  else if (end <= start) problems.window = 'The end must be after the start.'
  else if (end - start > WINDOW_MAX_DAYS * 86_400_000) {
    problems.window = `A gift stays available at most ${WINDOW_MAX_DAYS} days.`
  }
  const reason = input.reason.trim()
  if (reason === '')
    problems.reason = 'A reason is required: it is the record of why the value exists.'
  else if ([...reason].length > REASON_MAX) problems.reason = `At most ${REASON_MAX} characters.`
  return problems
}

export function hasProblems(problems: CampaignProblems): boolean {
  return Object.values(problems).some((v) => v !== undefined)
}

/**
 * A readable name for an item or currency id. The catalogue carries no display names, so the id's
 * last part is spelled out: `resource.water_essence` is "Water essence", `spell.fireball` "Fireball",
 * `coin` "Coin". The id itself stays available (contentId) for a tooltip.
 */
export function contentLabel(c: Pick<GiftContent, 'item' | 'currency'>): string {
  const id = contentId(c)
  const last = id.split('.').pop() ?? id
  const words = last.replace(/[_-]+/g, ' ').trim()
  return words === '' ? id : words.charAt(0).toUpperCase() + words.slice(1)
}

export function contentId(c: Pick<GiftContent, 'item' | 'currency'>): string {
  return c.item !== '' ? c.item : c.currency
}

/** "30 Water essence, 100 Coin" - the contents on one line. */
export function describeContents(contents: readonly GiftContent[]): string {
  if (contents.length === 0) return 'nothing (the class is not configured)'
  return contents.map((c) => `${c.amount.toLocaleString()} ${contentLabel(c)}`).join(', ')
}

/** Share of the delivered gifts that were opened, as a whole percent; null before any delivery. */
export function openedShare(c: Pick<GiftCampaign, 'delivered' | 'opened'>): number | null {
  if (c.delivered <= 0) return null
  return Math.round((c.opened / c.delivered) * 100)
}
