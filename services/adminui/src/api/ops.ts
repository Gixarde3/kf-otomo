import { request } from '@/api/client'
import { ApiError } from '@/api/errors'
import { bool, isRecord, nullableStr, num, objectIn, recordsIn, str } from '@/api/shape'

/**
 * The ops client: the two pieces of live-ops state this console edits — the
 * maintenance gate and the update gate (02-ops-gates §7, OG-2, OG-9, OG-10).
 *
 * Four calls, all on `/api/admin/ops/...` because gateway_dev forwards the prefix
 * unstripped, as it does for Config and Dashboard. Reading each record is a `viewer`
 * call and saving needs `live_ops` or `admin`; each page mirrors that ladder for its
 * form, and the service re-checks the key it is called with, so a looser page cannot
 * write.
 *
 * Both records are the whole state, not a patch: a save replaces them. That is why each
 * page loads, edits a copy, and sends every field back — a field left out would be a
 * field the service reset.
 */

const BASE = '/api/admin/ops'

/** `hard` blocks players, `warning` only tells them, `off` opens the game. */
export type MaintenanceMode = 'off' | 'warning' | 'hard'

export const MAINTENANCE_MODES: readonly MaintenanceMode[] = ['off', 'warning', 'hard']

/** The longest message per locale, in characters. The service refuses more. */
export const MESSAGE_MAX = 2000

/** The longest title per locale, in characters. The service refuses more. */
export const TITLE_MAX = 200

/** The most exempt route classes one window may carry. */
export const EXEMPT_MAX = 64

/** The longest audit reason the service keeps. */
export const REASON_MAX = 500

/**
 * The locale the console edits. The record holds a map keyed by BCP-47 tag, and the
 * other locales are read and written back untouched: this screen is not the
 * translation tool, and dropping a locale it does not show would delete someone's text.
 */
export const EDIT_LOCALE = 'en'

export interface MaintenanceState {
  revision: number
  mode: MaintenanceMode
  /** Whether a new login is refused while the gate is on. */
  blockLogin: boolean
  /** RFC 3339, or null for a window with no schedule. */
  startsAt: string | null
  endsAt: string | null
  warnLeadSeconds: number
  /** Route classes that keep working during a hard window. */
  exemptClasses: string[]
  noticeId: string | null
  /** Localised text, keyed by BCP-47 tag. */
  title: Record<string, string>
  message: Record<string, string>
  /** Who saved it last, and when. */
  updatedBy: string
  updatedAt: string
}

/** What a save sends: the editable record, the audit note, and nothing else. */
export interface MaintenanceUpdate {
  mode: MaintenanceMode
  blockLogin: boolean
  startsAt: string | null
  endsAt: string | null
  warnLeadSeconds: number
  exemptClasses: string[]
  title: Record<string, string>
  message: Record<string, string>
  reason?: string
  /** The proof this exact record was previewed, which a save that closes more must carry. */
  previewId?: string
}

function modeOf(value: unknown): MaintenanceMode {
  return value === 'warning' || value === 'hard' ? value : 'off'
}

/**
 * A localised map. A value that is not a string is dropped rather than coerced: the
 * column stores text, and `String(42)` in a player's maintenance notice is worse than
 * a missing translation.
 */
function localesIn(value: unknown): Record<string, string> {
  if (!isRecord(value)) return {}
  const out: Record<string, string> = {}
  for (const [tag, text] of Object.entries(value)) {
    if (typeof text === 'string' && text !== '') out[tag] = text
  }
  return out
}

export function readMaintenance(value: unknown, path: string): MaintenanceState {
  const body = objectIn(value, path)
  const row = isRecord(body.maintenance) ? body.maintenance : null
  if (row === null) {
    throw new Error(`${path} did not answer with a maintenance record.`)
  }
  const exempt = Array.isArray(row.exempt_classes)
    ? row.exempt_classes.filter((name): name is string => typeof name === 'string')
    : []
  return {
    revision: num(row.revision),
    mode: modeOf(row.mode),
    blockLogin: bool(row.block_login),
    startsAt: nullableStr(row.starts_at),
    endsAt: nullableStr(row.ends_at),
    warnLeadSeconds: num(row.warn_lead_seconds),
    exemptClasses: exempt,
    noticeId: nullableStr(row.notice_id),
    title: localesIn(row.title),
    message: localesIn(row.message),
    updatedBy: str(row.updated_by),
    updatedAt: str(row.updated_at),
  }
}

/** `GET /api/admin/ops/maintenance` — the state as it is now. */
export async function getMaintenance(signal?: AbortSignal): Promise<MaintenanceState> {
  const path = `${BASE}/maintenance`
  return readMaintenance(await request<unknown>(path, { signal }), path)
}

/**
 * The wire form of an update: snake_case, and every field the record has.
 *
 * The interface above is the browser's spelling. This is the one place the two are
 * translated, so a rename on either side is a compile error here rather than a field
 * the service refuses as unknown — the endpoint rejects unknown members on purpose.
 */
export function maintenanceBody(update: MaintenanceUpdate): Record<string, unknown> {
  const body: Record<string, unknown> = {
    mode: update.mode,
    block_login: update.blockLogin,
    starts_at: update.startsAt,
    ends_at: update.endsAt,
    warn_lead_seconds: update.warnLeadSeconds,
    exempt_classes: update.exemptClasses,
    title: update.title,
    message: update.message,
  }
  if (update.reason !== undefined) body.reason = update.reason
  if (update.previewId !== undefined && update.previewId !== '') body.preview_id = update.previewId
  return body
}

/**
 * `PUT /api/admin/ops/maintenance` — replace the record, and answer with the stored
 * state so the page can show the revision it saved rather than assuming it.
 *
 * `ifRevision` is the revision the form was loaded from. The service refuses a save made
 * against an older one (409 `stale_revision`) instead of overwriting someone else's
 * window, so two operators editing at once cannot silently undo each other.
 */
export async function saveMaintenance(
  update: MaintenanceUpdate,
  signal?: AbortSignal,
  ifRevision?: number,
): Promise<MaintenanceState> {
  const path = `${BASE}/maintenance`
  const headers: Record<string, string> =
    ifRevision === undefined ? {} : { 'If-Match': `"${ifRevision}"` }
  return readMaintenance(
    await request<unknown>(path, { method: 'PUT', body: maintenanceBody(update), headers, signal }),
    path,
  )
}

/** Someone saved the record since this page read it (409). */
export function isStaleRevision(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'stale_revision'
}

/** The save closes more than the record does and was not previewed as it stands (422). */
export function isPreviewRequired(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'preview_required'
}

/** The field a refusal names in `details.field`, when it names one. */
export function refusedField(error: unknown): string | null {
  if (!(error instanceof ApiError) || !isRecord(error.details)) return null
  return typeof error.details.field === 'string' ? error.details.field : null
}

/** Exempting a write class is an admin act (403 naming `exempt_classes`). */
export function isExemptNeedsAdmin(error: unknown): boolean {
  return (
    error instanceof ApiError && error.status === 403 && refusedField(error) === 'exempt_classes'
  )
}

// ---------------------------------------------------------------------------
// The route classes, the preview, the status and the trail (02-ops-gates §9, §14)
// ---------------------------------------------------------------------------

/** What a request of a class gets. */
export type Decision = 'allow' | 'warn' | 'block'

/** One route class of the registry, the picker's source (`GET /api/admin/ops/classes`). */
export interface RouteClass {
  name: string
  /** False for the classes no window ever blocks. */
  gated: boolean
  /** Whether a window may list it. */
  exemptible: boolean
  /** Whether listing it needs the admin role: it lets players change state during a window. */
  exemptNeedsAdmin: boolean
  /** The routes the class is bound to today, in words. */
  bound: string[]
}

function decisionOf(value: unknown): Decision {
  return value === 'block' || value === 'warn' ? value : 'allow'
}

function stringsIn(value: unknown): string[] {
  return Array.isArray(value)
    ? value.filter((item): item is string => typeof item === 'string')
    : []
}

/** `GET /api/admin/ops/classes` — the registry, in the order the service holds it. */
export async function getClasses(signal?: AbortSignal): Promise<RouteClass[]> {
  const path = `${BASE}/classes`
  const body = objectIn(await request<unknown>(path, { signal }), path)
  return recordsIn(body, 'classes', path).map((row) => ({
    name: str(row.class),
    gated: bool(row.gated),
    exemptible: bool(row.exemptible),
    exemptNeedsAdmin: bool(row.exempt_needs_admin),
    bound: stringsIn(row.bound),
  }))
}

/** One class's answer under a previewed window. */
export interface ClassOutcome {
  name: string
  bound: string[]
  decision: Decision
  /** The rule that decided it, from the service (R53). */
  rule: string
}

export interface MaintenancePreview {
  /** The moment the answer is for, RFC 3339. */
  at: string
  /** The window's mode at that moment: a scheduled window can still be `off` or only warning. */
  effectiveMode: MaintenanceMode
  classes: ClassOutcome[]
  /** The proof a save that closes more must carry; it names this record and this revision. */
  previewId: string
}

/**
 * `POST /api/admin/ops/preview` (kind `maintenance`) — what every class would get under
 * the record in `update`, at `at`, for a player or for staff. It writes nothing.
 *
 * The decisions are the service's, made by the code the enforcers run, so the table the
 * page draws cannot disagree with what players get. The page never works them out itself.
 */
export async function previewMaintenance(
  update: MaintenanceUpdate,
  options: { at?: string; staff?: boolean } = {},
  signal?: AbortSignal,
): Promise<MaintenancePreview> {
  const path = `${BASE}/preview`
  const body: Record<string, unknown> = {
    kind: 'maintenance',
    staff: options.staff === true,
    maintenance: maintenanceBody({ ...update, reason: update.reason ?? 'preview' }),
  }
  if (options.at !== undefined) body.at = options.at
  const answer = objectIn(
    await request<unknown>(path, { method: 'POST', body, signal, mutates: false }),
    path,
  )
  return {
    at: str(answer.at),
    effectiveMode: modeOf(answer.effective_mode),
    classes: (Array.isArray(answer.classes) ? answer.classes : []).filter(isRecord).map((row) => ({
      name: str(row.class),
      bound: stringsIn(row.bound),
      decision: decisionOf(row.decision),
      rule: str(row.rule),
    })),
    previewId: str(answer.preview_id),
  }
}

/** The window as the enforcers hold it now (`GET /api/admin/ops/status`). */
export interface OpsStatus {
  /** What the enforcers apply this minute, which can differ from the saved mode. */
  effectiveMode: MaintenanceMode
  /** When the effective mode next changes, or null if it lasts until the record is edited. */
  effectiveUntil: string | null
  noticeId: string | null
  /** The snapshot revision enforcers are judged against; 0 from a service that predates it. */
  snapshotRevision: number
  /** Whether every enforcer seen in the last 90 s holds `snapshotRevision`. */
  applied: boolean
  /**
   * Why not: `no_enforcers_seen`, `enforcers_behind` or `enforcers_ahead`; `applied` when
   * it is.
   */
  appliedReason: string
  /** Enforcer refresh plus snapshot rebuild, in seconds: how long a change should take. */
  expectedApplySeconds: number
  enforcers: EnforcerSeen[]
}

/** One enforcer (a key role and, if it names itself, a replica) as ops last saw it poll. */
export interface EnforcerSeen {
  role: string
  instance: string
  /** The snapshot revision it holds; 0 when it held none. */
  heldRevision: number
  lastSeen: string
  ageSeconds: number
  /**
   * It holds a revision above `snapshotRevision`, so it refuses what ops serves as older
   * than its own and keeps enforcing the policy it has. False from an ops that predates it.
   */
  ahead: boolean
}

/** How long an enforcer may stay silent before the page calls it out (ops' own window). */
export const ENFORCER_STALE_SECONDS = 90

/**
 * The hint when a service does not send one: the 5 s rebuild, then an enforcer's 30 s
 * refresh to fetch the change and another to report holding it (it says so in the
 * If-None-Match of the poll after the one that fetched it).
 */
export const DEFAULT_EXPECTED_APPLY_SECONDS = 65

/** Reads the status, tolerating an ops that predates the applied fields. */
export function readOpsStatus(value: unknown, path: string): OpsStatus {
  const body = objectIn(value, path)
  const maintenance = isRecord(body.maintenance) ? body.maintenance : {}
  const snapshot = isRecord(body.snapshot) ? body.snapshot : {}
  const expected = num(body.expected_apply_seconds)
  const seen = Array.isArray(body.enforcers) ? body.enforcers.filter(isRecord) : []
  return {
    effectiveMode: modeOf(maintenance.effective_mode),
    effectiveUntil: nullableStr(maintenance.effective_until),
    noticeId: nullableStr(maintenance.notice_id),
    snapshotRevision: num(body.snapshot_revision ?? snapshot.revision),
    applied: body.applied === true,
    appliedReason: str(body.applied_reason),
    expectedApplySeconds: expected > 0 ? expected : DEFAULT_EXPECTED_APPLY_SECONDS,
    enforcers: seen.map((row) => ({
      role: str(row.role),
      instance: str(row.instance),
      heldRevision: num(row.held_revision),
      lastSeen: str(row.last_seen),
      ageSeconds: num(row.age_seconds),
      ahead: row.ahead === true,
    })),
  }
}

export async function getOpsStatus(signal?: AbortSignal): Promise<OpsStatus> {
  const path = `${BASE}/status`
  return readOpsStatus(await request<unknown>(path, { signal }), path)
}

/** One row of ops' own audit trail. */
export interface MaintenanceAuditEntry {
  id: number
  at: string
  actorName: string
  actorId: string
  reason: string
}

/**
 * `GET /api/admin/ops/audit?action=maintenance.update` — newest first.
 *
 * Ops keeps its own trail; it is not one of the sources the merged audit page fans out to,
 * so the maintenance page shows these rows itself rather than linking away to a page
 * that would not list them.
 */
export async function getMaintenanceAudit(
  limit = 10,
  signal?: AbortSignal,
): Promise<MaintenanceAuditEntry[]> {
  const path = `${BASE}/audit?action=maintenance.update&limit=${limit}`
  const body = objectIn(await request<unknown>(path, { signal }), path)
  return recordsIn(body, 'items', path).map((row) => ({
    id: num(row.id),
    at: str(row.at),
    actorName: str(row.actor_name),
    actorId: str(row.actor_id),
    reason: str(row.reason),
  }))
}

// ---------------------------------------------------------------------------
// The update gate (02-ops-gates OG-9)
// ---------------------------------------------------------------------------

/** The channels a gate may name: the same three Config publishes to. */
export const UPDATE_CHANNELS = ['dev', 'staging', 'live'] as const

export type UpdateChannel = (typeof UPDATE_CHANNELS)[number]

/** The most gates one document may hold. The service refuses more. */
export const GATES_MAX = 64

/** The longest platform slug, in characters. */
export const PLATFORM_MAX = 32

/** The longest store URL, in characters. */
export const STORE_URL_MAX = 2048

/** The longest gate message per locale, in characters. */
export const GATE_MESSAGE_MAX = 500

/** The most locales one gate's message may carry. */
export const GATE_LOCALES_MAX = 10

/**
 * A minimum version: three dot-separated numbers, the grammar Config validates a
 * release's `min_client_version` with. Restated here so the form refuses a typo before
 * the round trip, and the service refuses the same thing if it ever gets one.
 */
export const MIN_VERSION_PATTERN = /^\d+\.\d+\.\d+$/

/** A platform: a lower-case slug, so `android` and `ios` are data, not an enum. */
export const PLATFORM_PATTERN = /^[a-z0-9][a-z0-9_-]{0,31}$/

/**
 * One operator-authored gate: the oldest build a channel accepts on a platform
 * (OG-9).
 *
 * Nothing here is a game noun. A platform is whatever the client calls itself, a
 * version is three numbers, and the URL is wherever that platform's players update
 * from — which is why the screen has no list of stores to choose from.
 */
export interface UpdateGate {
  channel: UpdateChannel
  platform: string
  minVersion: string
  storeUrl: string | null
  /** Player-facing text, keyed by BCP-47 tag. The console edits `en`. */
  message: Record<string, string>
  /** Whether a build below the minimum is refused, rather than only told. */
  enforce: boolean
}

/** The whole document, as the service stores it. */
export interface UpdateGateDocument {
  revision: number
  gates: UpdateGate[]
  updatedBy: string
  updatedAt: string
}

/**
 * What the reconciler last copied from a channel's release: the read-only half of the
 * page (OG-9's "sync status and release id"). It is shown, never edited — the release
 * is the only thing that may say it.
 */
export interface ChannelCacheRow {
  channel: string
  releaseId: number
  minClientVersion: string
  manifestEtag: string
  syncedAt: string
}

/** The page's data: the operator's document, and the cache beside it. */
export interface UpdateGatePage {
  document: UpdateGateDocument
  cache: ChannelCacheRow[]
}

function channelOf(value: unknown): UpdateChannel {
  return value === 'dev' || value === 'staging' || value === 'live' ? value : 'live'
}

function gatesIn(value: unknown, path: string): UpdateGate[] {
  if (!Array.isArray(value)) throw new Error(`${path} did not answer with a gate list.`)
  return value.filter(isRecord).map((row) => ({
    channel: channelOf(row.channel),
    platform: str(row.platform),
    minVersion: str(row.min_version),
    storeUrl: nullableStr(row.store_url),
    message: localesIn(row.message),
    enforce: bool(row.enforce),
  }))
}

function cacheIn(value: unknown): ChannelCacheRow[] {
  if (!Array.isArray(value)) return []
  return value.filter(isRecord).map((row) => ({
    channel: str(row.channel),
    releaseId: num(row.release_id),
    minClientVersion: str(row.min_client_version),
    manifestEtag: str(row.manifest_etag),
    syncedAt: str(row.synced_at),
  }))
}

export function readUpdateGatePage(value: unknown, path: string): UpdateGatePage {
  const body = objectIn(value, path)
  const row = isRecord(body.update_gate) ? body.update_gate : null
  if (row === null) {
    throw new Error(`${path} did not answer with an update gate document.`)
  }
  return {
    document: {
      revision: num(row.revision),
      gates: gatesIn(row.gates, path),
      updatedBy: str(row.updated_by),
      updatedAt: str(row.updated_at),
    },
    cache: cacheIn(body.cache),
  }
}

/** `GET /api/admin/ops/update-gate` — the document and the cache beside it. */
export async function getUpdateGate(signal?: AbortSignal): Promise<UpdateGatePage> {
  const path = `${BASE}/update-gate`
  return readUpdateGatePage(await request<unknown>(path, { signal }), path)
}

/**
 * The wire form of a save: snake_case, the whole list, and the audit note.
 *
 * A save replaces the list, so every gate the operator removed is absent from it and
 * every one they kept is present. The service treats that as the document.
 */
export function updateGateBody(gates: UpdateGate[], reason?: string): Record<string, unknown> {
  const body: Record<string, unknown> = {
    gates: gates.map((gate) => ({
      channel: gate.channel,
      platform: gate.platform,
      min_version: gate.minVersion,
      store_url: gate.storeUrl,
      message: gate.message,
      enforce: gate.enforce,
    })),
  }
  if (reason !== undefined) body.reason = reason
  return body
}

/** `PUT /api/admin/ops/update-gate` — replace the document, and answer with what it holds. */
export async function saveUpdateGate(
  gates: UpdateGate[],
  reason?: string,
  signal?: AbortSignal,
): Promise<UpdateGatePage> {
  const path = `${BASE}/update-gate`
  return readUpdateGatePage(
    await request<unknown>(path, { method: 'PUT', body: updateGateBody(gates, reason), signal }),
    path,
  )
}
