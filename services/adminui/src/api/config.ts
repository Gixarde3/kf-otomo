import {
  activeEnvironment,
  request,
  stream,
  uploadWithProgress,
  type UploadProgress,
} from '@/api/client'
import { ApiError } from '@/api/errors'
import { arrayIn, bool, isRecord, nullableStr, num, objectIn, recordsIn, str } from '@/api/shape'
import type { DraftChange, DraftConflict, SaveSummary } from '@/config/changeSet'
import { CHUNKED_UPLOAD_OVER_BYTES } from '@/config/packUpload'
import { sha256OfBlob } from '@/config/sha256'

/**
 * The Config client: the namespaces, their schema, and the draft in flight.
 *
 * The paths are design/02-config.md section 5, prefix and all. gateway_dev forwards
 * `/api/admin/config/...` unstripped, so nothing here is relative to a base URL.
 *
 * The versions and the packs, channels and releases set are ABSENT rather than
 * forgotten. Both belong to the version and release composer, which is CFG-D* and
 * out of scope for this shell. A function with no caller is a function nothing
 * keeps honest: it compiles, it is never run, and the day it is needed it is the
 * one part of the module that has never been exercised. They go in when a view
 * needs them, with that view's tests. Namespace create and schema replace DO have
 * callers (the list's create dialog and the schema page), so they are here.
 *
 * Every response is read rather than cast, and a body that is not the documented
 * shape is an ApiError rather than a page full of `undefined`. See api/shape.ts
 * for why that is worth the lines.
 */

const BASE = '/api/admin/config'

export interface NamespaceSummary {
  name: string
  /** `client` or `server` (design/02-config.md rule 3). */
  audience: string
  description: string
  latestVersion: number
  /** The draft in flight: its revision, when it last moved, and whether it is ahead of the last version. */
  draft: {
    revision: number
    updatedAt: string
    hasUnpublishedChanges: boolean
  }
  /**
   * When an admin archived it. Absent for an active namespace; an archived one is hidden
   * from the default list and refuses draft, schema and version writes (409
   * `namespace_archived`).
   */
  archivedAt?: string
  archivedByName?: string
  archiveReason?: string
}

export interface SchemaSnapshot {
  namespace: string
  schemaVersion: number
  /** A JSON Schema document, draft 2020-12. Untyped on purpose: it is data. */
  schema: unknown
  createdBy: string
  /** The author's display name (§2.4); empty for a version older than the column. */
  createdByName: string
  createdAt: string
}

export interface DraftSnapshot {
  namespace: string
  /** The document itself. Untyped on purpose: it is whatever the namespace's schema describes. */
  document: unknown
  revision: number
  /**
   * The version this draft was last taken from. What a future version composer
   * needs, and what tells a reader whether the draft has ever been published.
   */
  baseVersion: number
  updatedBy: string
  /** The saver's display name (§2.4); empty for a row older than the column. */
  updatedByName: string
  updatedAt: string
}

/**
 * A change-set save's answer (§2.2): the draft as it now stands, plus the colleagues'
 * saves merged into it, oldest first. The editor adopts the draft and, when `saves` is
 * not empty, says what it merged with.
 */
export interface DraftChangeSetSaved {
  draft: DraftSnapshot
  saves: SaveSummary[]
}

/** The schema twin of DraftChangeSetSaved (§2.6). */
export interface SchemaChangeSetSaved {
  schema: SchemaSnapshot
  saves: SaveSummary[]
  /** What the save warned about without refusing: a stray table keyword, or breakage the admin accepted. */
  warnings: SchemaFinding[]
}

/**
 * One thing a schema save found. `source` names the document `pointer` is into:
 * `schema`, `draft`, `version 4`, or another namespace's schema
 * (`balance.units schema`) when a reference into this one would break.
 */
export interface SchemaFinding {
  source: string
  pointer: string
  message: string
}

/**
 * Why Config refused a schema save, located: `refused` for broken keys or references
 * (400, fix the schema), `breaking` for data the schema would make invalid (409, fix the
 * data or save again accepting it). Null for any other failure.
 */
export interface SchemaRefusal {
  kind: 'refused' | 'breaking'
  message: string
  findings: SchemaFinding[]
}

export interface ValidationIssue {
  /** A JSON Pointer into the document, `''` for the document itself. */
  pointer: string
  message: string
}

export interface ValidationResult {
  valid: boolean
  errors: ValidationIssue[]
  /**
   * Repeated table keys and references that match no row. They do not make the
   * document invalid, so a draft with them still saves; creating a version refuses
   * them. Empty from a Config that predates them.
   */
  warnings: ValidationIssue[]
}

function readNamespace(row: Record<string, unknown>): NamespaceSummary {
  const draft = isRecord(row.draft) ? row.draft : {}
  return {
    name: str(row.name),
    audience: str(row.audience),
    description: str(row.description),
    latestVersion: num(row.latest_version),
    draft: {
      revision: num(draft.revision),
      updatedAt: str(draft.updated_at),
      hasUnpublishedChanges: bool(draft.has_unpublished_changes),
    },
    ...(typeof row.archived_at === 'string' ? { archivedAt: row.archived_at } : {}),
    ...(str(row.archived_by_name) !== '' ? { archivedByName: str(row.archived_by_name) } : {}),
    ...(str(row.archive_reason) !== '' ? { archiveReason: str(row.archive_reason) } : {}),
  }
}

/**
 * Every namespace, ordered by name. Archived ones are left out unless asked for
 * (`?include_archived=1`), so every other caller keeps seeing the working set.
 */
export async function listNamespaces(
  options: { includeArchived?: boolean } = {},
): Promise<NamespaceSummary[]> {
  const path = `${BASE}/namespaces${options.includeArchived === true ? '?include_archived=1' : ''}`
  return recordsIn(await request<unknown>(path), 'namespaces', path).map(readNamespace)
}

/**
 * Archives a namespace (admin; there is no delete). Idempotent: archiving an archived one
 * answers 200 with it unchanged. The optional reason is kept on the namespace and in the
 * audit log.
 */
export async function archiveNamespace(name: string, reason = ''): Promise<NamespaceSummary> {
  return archiveCall(name, 'archive', reason)
}

/** Restores an archived namespace (admin). Idempotent, like archiving. */
export async function unarchiveNamespace(name: string, reason = ''): Promise<NamespaceSummary> {
  return archiveCall(name, 'unarchive', reason)
}

async function archiveCall(
  name: string,
  action: 'archive' | 'unarchive',
  reason: string,
): Promise<NamespaceSummary> {
  const path = `${BASE}/namespaces/${encodeURIComponent(name)}/${action}`
  const trimmed = reason.trim()
  return readNamespace(
    objectIn(
      await request<unknown>(path, {
        method: 'POST',
        body: trimmed === '' ? {} : { reason: trimmed },
      }),
      path,
    ),
  )
}

/** The POST body. Audience cannot be changed after creation (design/02-config.md rule 3). */
export interface CreateNamespaceInput {
  name: string
  audience: 'client' | 'server'
  description: string
}

/**
 * Creates a namespace and returns it in the same shape the list uses.
 *
 * A duplicate name is a `409 already_exists` and a bad name is a
 * `400 validation_failed`; both arrive as a thrown ApiError, and the create
 * dialog branches on the code to place the message on the field rather than
 * closing the form.
 */
export async function createNamespace(input: CreateNamespaceInput): Promise<NamespaceSummary> {
  const path = `${BASE}/namespaces`
  return readNamespace(
    objectIn(await request<unknown>(path, { method: 'POST', body: input }), path),
  )
}

export async function getSchema(namespace: string): Promise<SchemaSnapshot> {
  const path = `${BASE}/namespaces/${encodeURIComponent(namespace)}/schema`
  return readSchema(objectIn(await request<unknown>(path), path), namespace)
}

/**
 * Replaces a namespace's schema, returning the new version.
 *
 * The request body IS the schema document, not an object wrapping it: Config's
 * `replaceSchema` compiles the body directly (services/config/internal/api/schemas.go).
 * The new version is immutable, which is why the whole snapshot comes back and
 * the caller adopts its `schemaVersion` rather than incrementing its own.
 */
export async function putSchema(
  namespace: string,
  schema: unknown,
  expectedVersion: number,
): Promise<SchemaSnapshot> {
  const path = `${BASE}/namespaces/${encodeURIComponent(namespace)}/schema`
  // The version this edit started from: Config refuses the write with
  // 409 stale_schema if someone saved a newer one, and with 428 if it is missing.
  const body = objectIn(
    await request<unknown>(path, {
      method: 'PUT',
      body: schema,
      headers: { 'If-Match': `"${expectedVersion}"` },
    }),
    path,
  )
  return readSchema(body, namespace)
}

/** Someone saved a newer schema since the one the edit started from. */
export function isStaleSchema(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'stale_schema'
}

export async function getDraft(namespace: string): Promise<DraftSnapshot> {
  const path = `${BASE}/namespaces/${encodeURIComponent(namespace)}/draft`
  return readDraft(objectIn(await request<unknown>(path), path), namespace)
}

/**
 * Saves a change set against the revision it was read at (§2.1, §2.2).
 *
 * This is how the editor saves from every tab: the change set is computed from the
 * document it loaded and the one on screen, so a colleague's unrelated save survives
 * instead of the whole document being replaced. A `409 conflicts` carries the
 * conflicted elements, the draft as it now stands, and the saves since the base;
 * `conflictsFrom` reads it for the merge editor. A `409 stale_revision` means this
 * editor claims a revision the server has not reached — a reload, not a merge.
 */
export async function patchDraft(
  namespace: string,
  baseRevision: number,
  changes: DraftChange[],
): Promise<DraftChangeSetSaved> {
  const path = `${BASE}/namespaces/${encodeURIComponent(namespace)}/draft`
  const body = objectIn(
    await request<unknown>(path, {
      method: 'PATCH',
      body: { base_revision: baseRevision, changes },
    }),
    path,
  )
  return {
    draft: readDraft(body, namespace),
    saves: savesIn(body),
  }
}

/**
 * Saves a change set against the schema version it was read at (§2.6). Config appends
 * the merged schema as the next version, so the response is that version.
 */
export async function patchSchema(
  namespace: string,
  baseSchemaVersion: number,
  changes: DraftChange[],
  options: { acceptBreaking?: boolean } = {},
): Promise<SchemaChangeSetSaved> {
  const path = `${BASE}/namespaces/${encodeURIComponent(namespace)}/schema`
  const url = options.acceptBreaking === true ? `${path}?accept_breaking=true` : path
  const body = objectIn(
    await request<unknown>(url, {
      method: 'PATCH',
      body: { base_schema_version: baseSchemaVersion, changes },
    }),
    path,
  )
  return {
    schema: readSchema(body, namespace),
    saves: savesIn(body),
    warnings: findingsIn(body.warnings),
  }
}

/** Reads a schema save's located refusal, or null when the failure is something else. */
export function schemaRefusalFrom(error: unknown): SchemaRefusal | null {
  if (!(error instanceof ApiError)) return null
  const kind =
    error.code === 'breaking_change'
      ? 'breaking'
      : error.code === 'validation_failed'
        ? 'refused'
        : null
  if (kind === null) return null
  const details = isRecord(error.details) ? error.details : {}
  const findings = findingsIn(details.errors)
  // A compile failure is a 400 with no findings: its message already says where.
  if (kind === 'refused' && findings.length === 0) return null
  return { kind, message: error.message, findings }
}

function findingsIn(value: unknown): SchemaFinding[] {
  if (!Array.isArray(value)) return []
  return value.filter(isRecord).map((row) => ({
    source: str(row.source),
    pointer: str(row.pointer),
    message: str(row.message),
  }))
}

export function isStaleRevision(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'stale_revision'
}

/** A save was refused for real conflicts: some elements moved since this editor loaded them. */
export function isConflicts(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'conflicts'
}

/**
 * The 409 `conflicts` body, read into the shapes the merge editor works with. Returns
 * null for anything else, so a caller can branch on one value.
 *
 * The details carry the draft (or schema) as it now stands plus every change that did
 * not hold. `path` is a segment list — a string is an object property, an integer an
 * array position — which is why nothing here parses a pointer string.
 */
export interface ConflictDetails {
  document: unknown
  revision: number
  conflicts: DraftConflict[]
  saves: SaveSummary[]
}

export function conflictsFrom(
  error: unknown,
  options: { schema?: boolean } = {},
): ConflictDetails | null {
  if (!isConflicts(error) || !(error instanceof ApiError)) return null
  const details = error.details
  if (!isRecord(details)) return null

  const holder = options.schema ? details.schema : details.draft
  const snapshot = isRecord(holder) ? holder : {}
  return {
    document: (options.schema ? snapshot.schema : snapshot.document) ?? null,
    revision: options.schema ? num(snapshot.schema_version) : num(snapshot.revision),
    conflicts: arrayIn(details, 'conflicts', 'conflicts').filter(isRecord).map(readConflict),
    saves: arrayIn(details, 'saves', 'conflicts').filter(isRecord).map(readSave),
  }
}

function readConflict(row: Record<string, unknown>): DraftConflict {
  const actor = isRecord(row.last_changed_by) ? row.last_changed_by : null
  const op = str(row.op)
  return {
    change: num(row.change),
    path: Array.isArray(row.path)
      ? row.path.filter(
          (segment): segment is string | number =>
            typeof segment === 'string' || typeof segment === 'number',
        )
      : [],
    op: op === 'add' || op === 'remove' ? op : 'set',
    was: row.was ?? null,
    current: row.current ?? null,
    wasPresent: bool(row.was_present),
    currentPresent: bool(row.current_present),
    wholeArray: bool(row.whole_array),
    reason: str(row.reason),
    lastChangedBy:
      actor === null ? null : { revision: num(actor.revision), actor: str(actor.actor) },
  }
}

function readSave(row: Record<string, unknown>): SaveSummary {
  return {
    revision: num(row.revision),
    actor: str(row.actor),
    at: str(row.at),
    baseVersion: typeof row.base_version === 'number' ? row.base_version : null,
  }
}

function savesIn(body: Record<string, unknown>): SaveSummary[] {
  const saves = body.saves
  if (!Array.isArray(saves)) return []
  return saves.filter(isRecord).map(readSave)
}

/** A draft response read once, shared by GET and the two saves. */
function readDraft(body: Record<string, unknown>, namespace: string): DraftSnapshot {
  return {
    namespace: str(body.namespace, namespace),
    document: body.document ?? null,
    revision: num(body.revision),
    baseVersion: num(body.base_version),
    updatedBy: str(body.updated_by),
    updatedByName: str(body.updated_by_name),
    updatedAt: str(body.updated_at),
  }
}

/** A schema response read once, shared by GET, PUT and PATCH. */
function readSchema(body: Record<string, unknown>, namespace: string): SchemaSnapshot {
  return {
    namespace: str(body.namespace, namespace),
    schemaVersion: num(body.schema_version),
    schema: body.schema ?? null,
    createdBy: str(body.created_by),
    createdByName: str(body.created_by_name),
    createdAt: str(body.created_at),
  }
}

/**
 * A `409 no_changes` from version creation: the draft already IS the latest
 * version, so there is nothing to cut. It is a refusal rather than a failure, and
 * the create-version dialog shows the server's sentence inline instead of the
 * generic conflict path.
 */
export function isNoChanges(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'no_changes'
}

// ---------------------------------------------------------------------------
// Versions
//
// One immutable snapshot of a namespace's document per row. The list deliberately
// omits the body (up to 200 rows a page); the detail read carries it, and the
// diff endpoint returns both documents so a viewer can compare them without
// fetching each version.
// ---------------------------------------------------------------------------

export interface VersionSummary {
  version: number
  schemaVersion: number
  sha256: string
  message: string
  createdBy: string
  /** The author's display name (§2.4); empty for a version older than the column. */
  createdByName: string
  createdAt: string
}

export interface VersionDetail extends VersionSummary {
  size: number
  document: unknown
}

export interface VersionPage {
  versions: VersionSummary[]
  /** The cursor for the next, older page; null when this is the last page. */
  nextBefore: number | null
}

export interface VersionQuery {
  /** Only versions strictly below this number: the paging cursor. */
  before?: number
  limit?: number
}

function readVersion(row: Record<string, unknown>): VersionSummary {
  return {
    version: num(row.version),
    schemaVersion: num(row.schema_version),
    sha256: str(row.sha256),
    message: str(row.message),
    createdBy: str(row.created_by),
    createdByName: str(row.created_by_name),
    createdAt: str(row.created_at),
  }
}

export async function listVersions(
  namespace: string,
  query: VersionQuery = {},
): Promise<VersionPage> {
  const path = `${BASE}/namespaces/${encodeURIComponent(namespace)}/versions`
  const body = objectIn(
    await request<unknown>(`${path}${queryString({ before: query.before, limit: query.limit })}`),
    path,
  )
  const next = body.next_before
  return {
    versions: recordsIn(body, 'versions', path).map(readVersion),
    nextBefore: typeof next === 'number' && Number.isFinite(next) ? next : null,
  }
}

export async function getVersion(namespace: string, version: number): Promise<VersionDetail> {
  const path = `${BASE}/namespaces/${encodeURIComponent(namespace)}/versions/${version}`
  const body = objectIn(await request<unknown>(path), path)
  return {
    ...readVersion(body),
    size: num(body.size),
    document: body.document ?? null,
  }
}

/**
 * Cuts a version from the server draft.
 *
 * The body carries the revision the editor reviewed the draft at, so a draft that
 * moved on is a `409 stale_revision` rather than a version of someone else's
 * document. A draft identical to the latest version is a `409 no_changes`; a
 * document the schema refuses is a `400 validation_failed`.
 */
export async function createVersion(
  namespace: string,
  input: { message: string; revision: number },
): Promise<VersionSummary> {
  const path = `${BASE}/namespaces/${encodeURIComponent(namespace)}/versions`
  const body = objectIn(await request<unknown>(path, { method: 'POST', body: input }), path)
  return {
    ...readVersion(body),
    // The create response has no document; the list shape is a summary, so the
    // reader only needs the fields it shares with a version row.
  }
}

/** One side of a diff, with the full document so a reader can render it. */
export interface DiffSide {
  ref: string
  document: unknown
}

/**
 * One structural change. Config's own op vocabulary (`add`/`remove`/`replace`)
 * is preserved rather than translated here, because the wire shape is the
 * service's and the display mapping belongs in the view.
 */
export interface DiffChange {
  op: 'add' | 'remove' | 'replace'
  path: string
  from?: unknown
  to?: unknown
}

export interface VersionDiff {
  from: DiffSide
  to: DiffSide
  changes: DiffChange[]
  /** A ready-to-edit version message written from the changes; "" when there are none. */
  suggestedMessage: string
}

function readDiffSide(value: unknown, fallbackRef: string): DiffSide {
  if (isRecord(value)) return { ref: str(value.ref, fallbackRef), document: value.document ?? null }
  return { ref: str(value, fallbackRef), document: null }
}

function readChange(entry: unknown): DiffChange {
  const row = isRecord(entry) ? entry : {}
  const op = str(row.op) !== '' ? str(row.op) : kindToOp(str(row.kind))
  const change: DiffChange = {
    op: op === 'add' || op === 'remove' ? op : 'replace',
    path: str(row.path) !== '' ? str(row.path) : str(row.pointer),
    from: row.from !== undefined ? row.from : row.before,
    to: row.to !== undefined ? row.to : row.after,
  }
  return change
}

function kindToOp(kind: string): string {
  if (kind === 'added') return 'add'
  if (kind === 'removed') return 'remove'
  return 'replace'
}

/**
 * The server's diff between two refs, each a positive version number or `draft`.
 * Both full documents come back, which is what the side-by-side view needs.
 */
export async function getDiff(namespace: string, from: string, to: string): Promise<VersionDiff> {
  const path = `${BASE}/namespaces/${encodeURIComponent(namespace)}/diff`
  const url = `${path}${queryString({ from, to })}`
  const body = objectIn(await request<unknown>(url), path)
  return {
    from: readDiffSide(body.from, from),
    to: readDiffSide(body.to, to),
    changes: arrayIn(body, 'changes', path).map(readChange),
    suggestedMessage: str(body.suggested_message),
  }
}

/** Config's authoritative validation. The local run is a hint; this is not. */
export async function validateDocument(
  namespace: string,
  document: unknown,
): Promise<ValidationResult> {
  const path = `${BASE}/namespaces/${encodeURIComponent(namespace)}/draft/validate`
  const body = objectIn(
    await request<unknown>(path, { method: 'POST', body: { document }, mutates: false }),
    path,
  )
  const issue = (entry: unknown): ValidationIssue => {
    const row = isRecord(entry) ? entry : {}
    return { pointer: str(row.pointer), message: str(row.message) }
  }
  return {
    valid: bool(body.valid),
    errors: arrayIn(body, 'errors', path).map(issue),
    warnings: Array.isArray(body.warnings) ? body.warnings.map(issue) : [],
  }
}

// ---------------------------------------------------------------------------
// Releases
//
// The release history, the manifest snapshot a diff view reads, the publish the
// composer drives, and the two admin mutations that move a head: rollback to an
// earlier release of the same channel, and promote from the channel below.
// ---------------------------------------------------------------------------

/** One namespace entry of a manifest's `config` object. */
export interface ReleaseNamespace {
  version: number
  sha256: string
  size: number
}

/** One content pack of a manifest: the bytes a client downloads. */
export interface ReleasePack {
  name: string
  sha256: string
  size: number
}

/**
 * A released manifest, in the wire's snake_case read into camelCase. `config` is
 * keyed by namespace name, which is the whole point: a release names one version
 * per namespace and the diff is a comparison of those maps.
 */
export interface ReleaseManifest {
  format: number
  channel: string
  releaseId: number
  createdAt: string
  minClientVersion: string
  config: Record<string, ReleaseNamespace>
  /**
   * Every asset the release carries. Read from the manifest's `assets` when it has
   * one and from `packs` otherwise: since assets were typed, `packs` holds only
   * the Godot packs for every platform, so a selection or diff built on it alone
   * would drop the rest.
   */
  packs: ReleasePack[]
}

/** One release row, with its manifest embedded. */
export interface Release {
  releaseId: number
  channel: string
  manifestSha256: string
  /**
   * The server manifest's hash, or null for a release made before CF-1. The
   * server document is only present from that feature on, so the two fields
   * travel together.
   */
  serverManifestSha256: string | null
  minClientVersion: string
  message: string
  createdBy: string
  createdAt: string
  manifest: ReleaseManifest
  /** The server-audience namespaces, or null for a pre-CF-1 release. */
  serverManifest: ReleaseManifest | null
  /**
   * The release's update gate (`client_update`) as Config stores it, or null when it has
   * none. Absent when the row did not say, as in an older fixture.
   */
  clientUpdate?: Record<string, unknown> | null
  /**
   * True when the row came without its manifest (a Config that predates
   * `include=manifests`). `manifest` is then empty, which says nothing about what the
   * release carries: never build a release on it.
   */
  manifestMissing?: boolean
}

export interface ReleaseQuery {
  /** Only releases strictly below this id: the paging cursor. */
  before?: number
  limit?: number
}

function queryString(params: Record<string, string | number | undefined>): string {
  const search = new URLSearchParams()
  for (const [key, value] of Object.entries(params)) {
    if (value === undefined || value === '') continue
    search.set(key, String(value))
  }
  const encoded = search.toString()
  return encoded === '' ? '' : `?${encoded}`
}

function readManifest(value: unknown): ReleaseManifest {
  const row = isRecord(value) ? value : {}
  const config: Record<string, ReleaseNamespace> = {}
  if (isRecord(row.config)) {
    for (const [namespace, entry] of Object.entries(row.config)) {
      const ns = isRecord(entry) ? entry : {}
      config[namespace] = {
        version: num(ns.version),
        sha256: str(ns.sha256),
        size: num(ns.size),
      }
    }
  }
  return {
    format: num(row.format),
    channel: str(row.channel),
    releaseId: num(row.release_id),
    createdAt: str(row.created_at),
    minClientVersion: str(row.min_client_version),
    config,
    packs: readAssets(Array.isArray(row.assets) ? row.assets : row.packs),
  }
}

function readAssets(list: unknown): ReleasePack[] {
  return Array.isArray(list)
    ? list.filter(isRecord).map((pack) => ({
        name: str(pack.name),
        sha256: str(pack.sha256),
        size: num(pack.size),
      }))
    : []
}

function readRelease(row: Record<string, unknown>): Release {
  const manifest = isRecord(row.manifest) ? row.manifest : null
  const gate = isRecord(row.client_update)
    ? row.client_update
    : manifest !== null && isRecord(manifest.client_update)
      ? manifest.client_update
      : null
  return {
    releaseId: num(row.release_id),
    channel: str(row.channel),
    manifestSha256: str(row.manifest_sha256),
    serverManifestSha256: nullableStr(row.server_manifest_sha256),
    minClientVersion: str(row.min_client_version),
    message: str(row.message),
    createdBy: str(row.created_by),
    createdAt: str(row.created_at),
    manifest: readManifest(row.manifest),
    serverManifest: isRecord(row.server_manifest) ? readManifest(row.server_manifest) : null,
    clientUpdate: gate,
    manifestMissing: manifest === null,
  }
}

/** One history row: a release plus the head flag the endpoint states per row. */
export interface ReleaseHistoryRow extends Release {
  isHead: boolean
}

/**
 * A page of a channel's release history: the head once, the rows, and the
 * cursor for the older page (`GET /channels/{ch}/releases`).
 *
 * `head_release_id` is the authoritative head. The newest row is NOT the head
 * after a rollback, so a reader must mark the head by this id rather than by
 * position.
 */
export interface ReleaseHistoryPage {
  /** The channel's head release id, or 0 when the channel has no releases yet. */
  headReleaseId: number
  releases: ReleaseHistoryRow[]
  /** The cursor for the next, older page; null when this is the last page. */
  nextBefore: number | null
}

function readHistoryRow(row: Record<string, unknown>): ReleaseHistoryRow {
  return { ...readRelease(row), isHead: bool(row.is_head) }
}

/**
 * A channel's release history, newest first. Config sends each row's manifests only
 * when asked (`include=manifests`), and every reader here diffs or builds on them, so
 * the page always asks; this is also how one release is fetched: `getRelease` narrows
 * the page to one. A row that still comes without them is marked `manifestMissing`.
 */
export async function listReleaseHistory(
  channel: string,
  query: ReleaseQuery = {},
): Promise<ReleaseHistoryPage> {
  const path = `${BASE}/channels/${encodeURIComponent(channel)}/releases`
  const url = `${path}${queryString({
    before: query.before,
    limit: query.limit,
    include: 'manifests',
  })}`
  const body = objectIn(await request<unknown>(url), path)
  const raw = body.head_release_id
  const next = body.next_before
  return {
    headReleaseId: typeof raw === 'number' && Number.isFinite(raw) ? raw : 0,
    releases: recordsIn(body, 'releases', path).map(readHistoryRow),
    nextBefore: typeof next === 'number' && Number.isFinite(next) ? next : null,
  }
}

/** The rows alone, for callers that only page a list. */
export async function listReleases(channel: string, query: ReleaseQuery = {}): Promise<Release[]> {
  return (await listReleaseHistory(channel, query)).releases
}

/**
 * One release, read by asking for the page that ends at it.
 *
 * `before=releaseId+1` is the trick: the endpoint returns releases strictly below
 * the cursor, so the page one above the wanted id starts with the wanted row. The
 * id is then checked rather than assumed, because a wrong id and a channel with
 * no such release both answer with a valid neighbouring page, and "not found"
 * has to be a refusal the caller can show, not the wrong release's diff.
 */
export async function getRelease(channel: string, releaseId: number): Promise<Release> {
  const releases = await listReleases(channel, { before: releaseId + 1, limit: 1 })
  const release = releases.find((candidate) => candidate.releaseId === releaseId)
  if (release === undefined) {
    throw new ApiError({
      status: 404,
      code: 'not_found',
      message: `release ${releaseId} is not a release of channel ${channel}`,
      requestId: null,
    })
  }
  return release
}

/** The release immediately below `releaseId` on the channel, or null when it is the first. */
export async function getPreviousRelease(
  channel: string,
  releaseId: number,
): Promise<Release | null> {
  const releases = await listReleases(channel, { before: releaseId, limit: 1 })
  return releases[0] ?? null
}

/** One namespace's move from the channel head to what would be published. */
export interface SuggestedChange {
  namespace: string
  audience: string
  status: 'added' | 'removed' | 'changed'
  fromVersion: number
  toVersion: number
  added: number
  removed: number
  changed: number
  paths: string[]
}

/**
 * What the release form prefills. `GET /releases/suggest` derives it from the channel
 * head and the versions about to ship; nothing in it is a document value.
 */
export interface ReleaseSuggestion {
  channel: string
  baseReleaseId: number
  /** The minimum client version to send: the head's, never bumped on its own. */
  nextVersion: string
  title: string
  body: string
  /** Title, a blank line and the body, at most 500 characters: ready to send. */
  message: string
  changes: SuggestedChange[]
  packsAdded: string[]
  packsRemoved: string[]
  warnings: string[]
}

export interface SuggestQuery {
  /** Namespace to version; null leaves it out. Absent namespaces default to latest. */
  versions?: Record<string, number | null>
  packShas?: string[]
  minClientVersion?: string
}

function readSuggestedChange(row: Record<string, unknown>): SuggestedChange {
  const status = str(row.status)
  return {
    namespace: str(row.namespace),
    audience: str(row.audience),
    status: status === 'added' || status === 'removed' ? status : 'changed',
    fromVersion: num(row.from_version),
    toVersion: num(row.to_version),
    added: num(row.added),
    removed: num(row.removed),
    changed: num(row.changed),
    paths: Array.isArray(row.paths)
      ? row.paths.filter((p): p is string => typeof p === 'string')
      : [],
  }
}

function strings(value: unknown): string[] {
  return Array.isArray(value) ? value.filter((v): v is string => typeof v === 'string') : []
}

/** `GET /releases/suggest?channel=`: the version and message the form starts with. */
export async function getReleaseSuggestion(
  channel: string,
  query: SuggestQuery = {},
): Promise<ReleaseSuggestion> {
  const path = `${BASE}/releases/suggest`
  const versions = Object.entries(query.versions ?? {})
    .map(([ns, v]) => `${ns}:${v === null ? 'none' : v}`)
    .join(',')
  let url = `${path}${queryString({
    channel,
    versions,
    packs: query.packShas?.join(','),
    min_client_version: query.minClientVersion,
  })}`
  // An empty selection is sent as `packs=`: absent means "the head's packs", so leaving
  // it out would describe a release that removes every pack as one that changes none.
  if (query.packShas !== undefined && query.packShas.length === 0) url += '&packs='
  const body = objectIn(await request<unknown>(url), path)
  return {
    channel: str(body.channel, channel),
    baseReleaseId: num(body.base_release_id),
    nextVersion: str(body.next_version),
    title: str(body.suggested_title),
    body: str(body.suggested_body),
    message: str(body.suggested_message),
    changes: recordsIn(body, 'changes', path).map(readSuggestedChange),
    packsAdded: strings(body.packs_added),
    packsRemoved: strings(body.packs_removed),
    warnings: strings(body.warnings),
  }
}

/** A channel's current head: the id the releases list states, and the row itself when it is in the page. */
export interface ChannelHead {
  /** The channel's head release id, or 0 when the channel has no releases yet. */
  headReleaseId: number
  release: Release | null
}

/**
 * The channel head, with its manifest.
 *
 * The history states `head_release_id` once, and after a rollback that head is
 * not the newest row, so the id is resolved against the page and the release is
 * fetched by id only when it fell outside the page. The id on its own is what a
 * publish sends as `base_release_id`.
 */
export async function getChannelHead(channel: string): Promise<ChannelHead> {
  const page = await listReleaseHistory(channel, { limit: 1 })
  if (page.headReleaseId === 0) return { headReleaseId: 0, release: null }
  const inPage = page.releases.find((candidate) => candidate.releaseId === page.headReleaseId)
  return {
    headReleaseId: page.headReleaseId,
    release: inPage ?? (await getRelease(channel, page.headReleaseId)),
  }
}

/**
 * The POST body a publish carries. `base_release_id` is the head the composer
 * previewed; packs are addressed by hash, never by name, because a pack's
 * identity is its bytes. The body deliberately repeats the snake_case wire
 * names: `versions` and `packs` are the API's vocabulary, and a composed
 * selection is exactly those two arrays.
 */
export interface PublishReleaseInput {
  base_release_id: number
  versions: { namespace: string; version: number }[]
  packs: { sha256: string }[]
  min_client_version: string
  message: string
  /**
   * The update gate to publish: the head's, carried forward unchanged, or null to publish
   * none. Absent publishes none too, which is why the composer always sends it.
   */
  client_update?: Record<string, unknown> | null
  /**
   * The person agreed, by typing the channel name, to a release that removes every pack
   * of the head or its update gate. Config refuses such a release without it.
   */
  confirm_removals?: boolean
}

/**
 * Publishes a release to a channel.
 *
 * A 201 carries the frozen release with its client and server manifests. The two
 * refusals a caller branches on are `409 stale_release` (the channel moved since
 * the composer read its head; `isStaleRelease`) and `400 validation_failed` (a
 * bad min client version or a server's own field rule), whose message is written
 * to be shown. Server-audience namespaces are accepted: the service sorts the
 * `versions` list by audience and builds both manifests.
 */
export async function publishRelease(
  channel: string,
  input: PublishReleaseInput,
): Promise<Release> {
  const path = `${BASE}/channels/${encodeURIComponent(channel)}/releases`
  return readRelease(objectIn(await request<unknown>(path, { method: 'POST', body: input }), path))
}

/** Someone published to the channel since the composer read its head. */
export function isStaleRelease(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'stale_release'
}

/**
 * Config refused a release that removes every pack of the head, or its update gate,
 * because the body did not confirm it (`422 removals_unconfirmed`).
 */
export function isRemovalsUnconfirmed(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'removals_unconfirmed'
}

/** The rollback POST body: the earlier release to make head, and the head it was read against. */
export interface RollbackReleaseInput {
  release_id: number
  base_release_id: number
}

/**
 * Moves a channel's head pointer back to an earlier release of the same channel
 * (admin only). It writes no release row: the target snapshot is simply made
 * current again. A channel that moved past `base_release_id` is `409
 * stale_release`; the current head is `409 no_changes`; another channel's
 * release is `404 not_found`.
 */
export async function rollbackRelease(
  channel: string,
  input: RollbackReleaseInput,
): Promise<Release> {
  const path = `${BASE}/channels/${encodeURIComponent(channel)}/rollback`
  return readRelease(objectIn(await request<unknown>(path, { method: 'POST', body: input }), path))
}

/** The promote POST body: the target head the promotion was read against, plus its message. */
export interface PromoteReleaseInput {
  base_release_id: number
  message: string
}

/**
 * Copies the lower channel's head onto `channel` as a new release (admin only).
 * The `from` channel is a query parameter because the resource promoted INTO is
 * the path's channel. `409 stale_release` when the target moved, `409
 * no_changes` when it already carries the source content.
 */
export async function promoteRelease(
  channel: string,
  from: string,
  input: PromoteReleaseInput,
): Promise<Release> {
  const path = `${BASE}/channels/${encodeURIComponent(channel)}/promote`
  const url = `${path}${queryString({ from })}`
  return readRelease(objectIn(await request<unknown>(url, { method: 'POST', body: input }), path))
}

// ---------------------------------------------------------------------------
// Content packs
//
// A pack is uploaded as its raw .pck bytes rather than JSON, which is why it
// travels through `uploadWithProgress` and not `request`. The field names come
// from Config's `packResponse` (services/config/internal/api/packs.go): the
// wire says `uploaded_by`/`uploaded_at`, not the `created_*` of a version.
// ---------------------------------------------------------------------------

export interface PackSummary {
  packId: string
  name: string
  sha256: string
  size: number
  uploadedBy: string
  uploadedAt: string
}

function readPack(row: Record<string, unknown>): PackSummary {
  return {
    packId: str(row.pack_id),
    name: str(row.name),
    sha256: str(row.sha256),
    size: num(row.size),
    uploadedBy: str(row.uploaded_by),
    uploadedAt: str(row.uploaded_at),
  }
}

/** Every pack this deployment holds, newest first is the view's to sort. */
export async function listPacks(): Promise<PackSummary[]> {
  const path = `${BASE}/packs`
  return recordsIn(await request<unknown>(path), 'packs', path).map(readPack)
}

export interface UploadPackOptions {
  onProgress?: (progress: UploadProgress) => void
  /** A chunked upload first reads the whole file to hash it; this says which step is running. */
  onPhase?: (phase: 'hashing' | 'uploading') => void
  signal?: AbortSignal
}

export interface PackUploadResult {
  pack: PackSummary
  /** 201: the bytes are new. 200: Config already held them (dedupe by sha256). */
  created: boolean
}

/**
 * Uploads one pack's bytes under `name`.
 *
 * The name goes in the query, not the body, because the body IS the file. The
 * endpoint answers 201 for a new pack and 200 when the same bytes already exist,
 * and the caller needs that distinction: the second case is a success that says
 * "already uploaded", not a duplicate error.
 */
export async function uploadPack(
  name: string,
  file: Blob,
  options: UploadPackOptions = {},
): Promise<PackUploadResult> {
  if (file.size > CHUNKED_UPLOAD_OVER_BYTES) return uploadPackChunked(name, file, options)
  const resource = `${BASE}/packs`
  const path = `${resource}?name=${encodeURIComponent(name)}`
  const { status, data } = await uploadWithProgress<unknown>(path, file, {
    contentType: file.type === '' ? 'application/octet-stream' : file.type,
    onProgress: options.onProgress,
    signal: options.signal,
  })
  return { pack: readPack(objectIn(data, resource)), created: status === 201 }
}

interface UploadSession {
  uploadId: string
  receivedBytes: number
  chunkMaxBytes: number
  status: string
  asset: Record<string, unknown> | null
  /** On completion: true when the bytes became a new asset, false when they already were one. */
  created: boolean
}

function readSession(data: unknown, resource: string): UploadSession {
  const row = objectIn(data, resource)
  return {
    uploadId: str(row.upload_id),
    receivedBytes: num(row.received_bytes),
    chunkMaxBytes: num(row.chunk_max_bytes),
    status: str(row.status),
    asset: isRecord(row.asset) ? row.asset : null,
    created: bool(row.created),
  }
}

/** How many times a chunk is retried after a dropped connection before the upload gives up. */
const CHUNK_RETRIES = 5

/** Exported so the tests need not wait; the delay grows with each retry. */
export const chunkRetry = { pauseMs: 1000 }

function pause(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(resolve, ms)
    signal?.addEventListener(
      'abort',
      () => {
        clearTimeout(timer)
        reject(new DOMException('The upload was aborted.', 'AbortError'))
      },
      { once: true },
    )
  })
}

/**
 * A large pack through a Config upload session (design/02-config.md section 4c): hash the
 * file, open a session with its size and SHA-256, send it in chunks with `Content-Range`, then
 * complete it. A dropped connection asks Config how much arrived and carries on from there; a
 * chunk whose answer was lost is caught by Config's offset check, which says where to resume.
 */
export async function uploadPackChunked(
  name: string,
  file: Blob,
  options: UploadPackOptions = {},
): Promise<PackUploadResult> {
  const resource = `${BASE}/assets/uploads`
  options.onPhase?.('hashing')
  const sha256 = await sha256OfBlob(file, { signal: options.signal })

  options.onPhase?.('uploading')
  let session = readSession(
    await request<unknown>(resource, {
      method: 'POST',
      body: { name, size: file.size, sha256 },
      signal: options.signal,
    }),
    resource,
  )
  const path = `${resource}/${encodeURIComponent(session.uploadId)}`
  const chunk = session.chunkMaxBytes > 0 ? session.chunkMaxBytes : CHUNKED_UPLOAD_OVER_BYTES
  let received = session.receivedBytes
  let retries = 0

  while (received < file.size) {
    const end = Math.min(file.size, received + chunk)
    const start = received
    try {
      const { data } = await uploadWithProgress<unknown>(path, file.slice(start, end), {
        method: 'PUT',
        contentType: 'application/octet-stream',
        headers: { 'Content-Range': `bytes ${start}-${end - 1}/${file.size}` },
        signal: options.signal,
        onProgress: (p) => options.onProgress?.({ loaded: start + p.loaded, total: file.size }),
      })
      session = readSession(data, path)
      received = session.receivedBytes
      options.onProgress?.({ loaded: received, total: file.size })
    } catch (error) {
      if (!(error instanceof ApiError)) throw error
      const details = isRecord(error.details) ? error.details : {}
      if (error.code === 'upload_offset_mismatch' && typeof details.received_bytes === 'number') {
        received = details.received_bytes
        continue
      }
      if (error.status !== 0 && error.status < 500) throw error
      if (retries >= CHUNK_RETRIES) throw error
      retries += 1
      await pause(chunkRetry.pauseMs * retries, options.signal)
      try {
        received = readSession(
          await request<unknown>(path, { signal: options.signal }),
          path,
        ).receivedBytes
      } catch (again) {
        if (!(again instanceof ApiError)) throw again
        // Still unreachable: the next attempt asks again.
      }
    }
  }

  const done = readSession(
    await request<unknown>(`${path}/complete`, { method: 'POST', signal: options.signal }),
    path,
  )
  if (done.asset === null) {
    throw new ApiError({
      status: 200,
      code: 'internal',
      message: 'The upload finished but Config returned no asset.',
      requestId: null,
    })
  }
  return { pack: readPack(done.asset), created: done.created }
}

// ---------------------------------------------------------------------------
// Row icons (design/17 UI-33)
//
// An icon goes up through the asset upload with `mode=image`, which makes Config
// check the bytes are a PNG or WebP before storing them, and comes back from
// `GET /images/{sha256}`. An <img> cannot send the staff bearer token, so the
// bytes are fetched like any other call and shown through a `blob:` URL, which the
// CSP's img-src already allows. A hash names its bytes for good, so each one is
// fetched once per environment and kept for the life of the page.
// ---------------------------------------------------------------------------

/** Uploads one PNG or WebP and returns the hash an image column stores. */
export async function uploadImage(
  name: string,
  file: Blob,
  options: { signal?: AbortSignal } = {},
): Promise<PackUploadResult> {
  const resource = `${BASE}/assets`
  const path = `${resource}?name=${encodeURIComponent(name)}&mode=image`
  const { status, data } = await uploadWithProgress<unknown>(path, file, {
    contentType: file.type === '' ? 'application/octet-stream' : file.type,
    signal: options.signal,
  })
  return { pack: readPack(objectIn(data, resource)), created: status === 201 }
}

const imageUrls = new Map<string, Promise<string>>()

/**
 * A `blob:` URL for the image with this hash. A failure is not cached, so a hash
 * whose upload has not finished yet, or a dropped connection, is tried again on the
 * next draw.
 */
export function imageObjectUrl(sha256: string): Promise<string> {
  const key = `${activeEnvironment().key}:${sha256}`
  const cached = imageUrls.get(key)
  if (cached !== undefined) return cached
  const pending = stream(`${BASE}/images/${encodeURIComponent(sha256)}`, {
    headers: { Accept: 'image/png, image/webp' },
  })
    .then((response) => response.blob())
    .then((blob) => URL.createObjectURL(blob))
  pending.catch(() => imageUrls.delete(key))
  imageUrls.set(key, pending)
  return pending
}

/** Forgets every fetched image. The tests call this between cases. */
export function resetImageCache(): void {
  for (const pending of imageUrls.values()) {
    pending.then((url) => URL.revokeObjectURL(url)).catch(() => undefined)
  }
  imageUrls.clear()
}

// ---------------------------------------------------------------------------
// Change proposals
//
// live_ops propose a release, a promote or a rollback; an admin approves or
// rejects it (design/02-config.md section 5c). A proposal's `payload` is the exact
// body the matching direct route takes, so the composer builds one body and the
// choice between "Publish" and "Propose change" is only where it is sent.
// ---------------------------------------------------------------------------

export type ProposalKind = 'release' | 'promote' | 'rollback' | 'schema'

export type ProposalStatus =
  'pending' | 'approved' | 'rejected' | 'withdrawn' | 'applied' | 'failed' | 'stale'

export const PROPOSAL_STATUSES: readonly ProposalStatus[] = [
  'pending',
  'approved',
  'rejected',
  'withdrawn',
  'applied',
  'failed',
  'stale',
]

/** What a proposal would change, in counts; null for a row with no snapshot. */
export interface ProposalSummary {
  configsAdded: number
  configsChanged: number
  configsRemoved: number
  packsAdded: number
  packsRemoved: number
  minClientVersionChanged: boolean
  clientUpdateChanged: boolean
}

/**
 * What a schema proposal would change: how many changes its change set carries, what
 * the save warned about, and the existing values it would make invalid. The reviewer
 * accepts that breakage on approval or sends the proposal back.
 */
export interface SchemaProposalSummary {
  changes: number
  warnings: SchemaFinding[]
  breaking: SchemaFinding[]
}

export interface Proposal {
  id: number
  kind: ProposalKind
  /** The channel a release, promote or rollback moves; '' for a schema proposal. */
  channel: string
  /** The namespace a schema proposal changes; '' for the other kinds. */
  namespace: string
  status: ProposalStatus
  message: string
  /** The body the matching direct route takes; untyped on purpose, it is data. */
  payload: unknown
  baseReleaseId: number
  /** The schema version a schema proposal was written against; 0 for the other kinds. */
  baseSchemaVersion: number
  /** The release counts; null for a schema proposal, which has schemaSummary instead. */
  summary: ProposalSummary | null
  schemaSummary: SchemaProposalSummary | null
  authorId: string
  authorName: string
  reviewerId: string | null
  reviewerName: string | null
  decisionReason: string | null
  createdAt: string
  decidedAt: string | null
  appliedReleaseId: number | null
  /** The schema version an applied schema proposal produced. */
  appliedSchemaVersion: number | null
  error: string | null
}

/** The page of proposals, with the numbers the console shows next to it. */
export interface ProposalPage {
  proposals: Proposal[]
  nextBefore: number | null
  /** Pending proposals across all channels and filters: the nav badge. */
  pendingCount: number
  /** CONFIG_APPROVAL_CHANNELS: channels where live_ops propose instead of publishing. */
  approvalChannels: string[]
}

/** The before and after documents of a proposal, for the existing release diff. */
export interface ProposalDiff {
  /** The head the proposal was written against. */
  beforeReleaseId: number
  before: { manifest: ReleaseManifest; serverManifest: ReleaseManifest | null }
  after: { manifest: ReleaseManifest; serverManifest: ReleaseManifest | null }
  /** Archived namespaces a promote would leave out; empty for the other kinds. */
  skippedArchived: string[]
}

/** A schema proposal's snapshot: the schema before and after its dry run. */
export interface SchemaProposalDiff {
  beforeSchemaVersion: number
  before: unknown
  after: unknown
}

export interface ProposalDetail extends Proposal {
  diff: ProposalDiff | null
  /** Where the channel head is now; differs from baseReleaseId when approving would be stale. */
  currentHeadReleaseId: number
  /** A schema proposal's before and after; null for the other kinds. */
  schemaDiff: SchemaProposalDiff | null
  /** The namespace's schema version now, for a schema proposal; null for the other kinds. */
  currentSchemaVersion: number | null
}

function readProposalSummary(value: unknown): ProposalSummary | null {
  if (!isRecord(value)) return null
  return {
    configsAdded: num(value.configs_added),
    configsChanged: num(value.configs_changed),
    configsRemoved: num(value.configs_removed),
    packsAdded: num(value.packs_added),
    packsRemoved: num(value.packs_removed),
    minClientVersionChanged: bool(value.min_client_version_changed),
    clientUpdateChanged: bool(value.client_update_changed),
  }
}

function readSchemaProposalSummary(value: unknown): SchemaProposalSummary | null {
  if (!isRecord(value)) return null
  return {
    changes: num(value.changes),
    warnings: findingsIn(value.warnings),
    breaking: findingsIn(value.breaking),
  }
}

function readKind(value: unknown): ProposalKind {
  return value === 'promote' || value === 'rollback' || value === 'schema' ? value : 'release'
}

function nullableNum(value: unknown): number | null {
  return typeof value === 'number' && Number.isFinite(value) ? value : null
}

function readStatus(value: unknown): ProposalStatus {
  return PROPOSAL_STATUSES.find((status) => status === value) ?? 'pending'
}

function readProposal(row: Record<string, unknown>): Proposal {
  const kind = readKind(row.kind)
  return {
    id: num(row.id),
    kind,
    channel: str(row.channel),
    namespace: str(row.namespace),
    status: readStatus(row.status),
    message: str(row.message),
    payload: row.payload ?? null,
    baseReleaseId: num(row.base_release_id),
    baseSchemaVersion: num(row.base_schema_version),
    summary: kind === 'schema' ? null : readProposalSummary(row.summary),
    schemaSummary: kind === 'schema' ? readSchemaProposalSummary(row.summary) : null,
    authorId: str(row.author_id),
    authorName: str(row.author_name),
    reviewerId: nullableStr(row.reviewer_id),
    reviewerName: nullableStr(row.reviewer_name),
    decisionReason: nullableStr(row.decision_reason),
    createdAt: str(row.created_at),
    decidedAt: nullableStr(row.decided_at),
    appliedReleaseId: typeof row.applied_release_id === 'number' ? row.applied_release_id : null,
    appliedSchemaVersion: nullableNum(row.applied_schema_version),
    error: nullableStr(row.error),
  }
}

function readSchemaProposalDiff(value: unknown): SchemaProposalDiff | null {
  if (!isRecord(value) || !isRecord(value.before) || !isRecord(value.after)) return null
  return {
    beforeSchemaVersion: num(value.before.schema_version),
    before: value.before.schema ?? null,
    after: value.after.schema ?? null,
  }
}

function readProposalSide(value: unknown): ProposalDiff['before'] | null {
  if (!isRecord(value) || !isRecord(value.manifest)) return null
  return {
    manifest: readManifest(value.manifest),
    serverManifest: isRecord(value.server_manifest) ? readManifest(value.server_manifest) : null,
  }
}

function readProposalDiff(value: unknown): ProposalDiff | null {
  if (!isRecord(value)) return null
  const before = readProposalSide(value.before)
  const after = readProposalSide(value.after)
  if (before === null || after === null) return null
  const beforeRow = isRecord(value.before) ? value.before : {}
  const skipped = Array.isArray(value.skipped_archived)
    ? value.skipped_archived.filter((name): name is string => typeof name === 'string')
    : []
  return { beforeReleaseId: num(beforeRow.release_id), before, after, skippedArchived: skipped }
}

export interface ProposalQuery {
  status?: ProposalStatus
  channel?: string
  kind?: ProposalKind
  namespace?: string
  before?: number
  limit?: number
}

export async function listProposals(query: ProposalQuery = {}): Promise<ProposalPage> {
  const path = `${BASE}/proposals`
  const url = `${path}${queryString({
    status: query.status,
    channel: query.channel,
    kind: query.kind,
    namespace: query.namespace,
    before: query.before,
    limit: query.limit,
  })}`
  const body = objectIn(await request<unknown>(url), path)
  const next = body.next_before
  return {
    proposals: recordsIn(body, 'proposals', path).map(readProposal),
    nextBefore: typeof next === 'number' && Number.isFinite(next) ? next : null,
    pendingCount: num(body.pending_count),
    approvalChannels: Array.isArray(body.approval_channels)
      ? body.approval_channels.filter((entry): entry is string => typeof entry === 'string')
      : [],
  }
}

/**
 * The channels where a live_ops caller proposes instead of publishing. It rides on
 * the proposals list rather than a route of its own (limit 1 keeps it cheap), so a
 * deployment that does not set CONFIG_APPROVAL_CHANNELS answers `[]`.
 */
export async function getApprovalChannels(): Promise<string[]> {
  return (await listProposals({ limit: 1 })).approvalChannels
}

export async function getProposal(id: number): Promise<ProposalDetail> {
  const path = `${BASE}/proposals/${id}`
  const body = objectIn(await request<unknown>(path), path)
  const proposal = readProposal(body)
  const isSchema = proposal.kind === 'schema'
  return {
    ...proposal,
    diff: isSchema ? null : readProposalDiff(body.diff_summary),
    currentHeadReleaseId: num(body.current_head_release_id),
    schemaDiff: isSchema ? readSchemaProposalDiff(body.diff_summary) : null,
    currentSchemaVersion: isSchema ? nullableNum(body.current_schema_version) : null,
  }
}

/**
 * Proposes a change to a namespace's schema (live_ops and up): the change set the
 * schema PATCH would take, against the version the editor loaded, for an admin to
 * approve. Config dry-runs the save, so the refusals are the PATCH's: `400
 * validation_failed` (with located findings), `409 conflicts`, `409 stale_schema`,
 * `409 namespace_archived`. Breaking existing data does not refuse a proposal; it is
 * recorded on it for the reviewer.
 */
export async function createSchemaProposal(
  namespace: string,
  baseSchemaVersion: number,
  changes: DraftChange[],
  message: string,
): Promise<Proposal> {
  const path = `${BASE}/proposals`
  const payload: Record<string, unknown> = { base_schema_version: baseSchemaVersion, changes }
  if (message.trim() !== '') payload.message = message.trim()
  return readProposal(
    objectIn(
      await request<unknown>(path, {
        method: 'POST',
        body: { kind: 'schema', namespace, payload },
      }),
      path,
    ),
  )
}

export interface ApprovedSchemaProposal {
  proposal: Proposal
  schema: SchemaSnapshot
  warnings: SchemaFinding[]
}

/**
 * An admin applies a pending schema proposal into the next schema version.
 * `409 breaking_change` (see `schemaRefusalFrom`) leaves it pending: approve again
 * with `acceptBreaking` to apply it anyway. `409 stale_revision` means a save since
 * changed the same elements and the proposal is now `stale`; `400 validation_failed`
 * means the schema is refused now and the proposal is `failed`.
 */
export async function approveSchemaProposal(
  id: number,
  options: { acceptBreaking?: boolean } = {},
): Promise<ApprovedSchemaProposal> {
  const path = `${BASE}/proposals/${id}/approve`
  const url = options.acceptBreaking === true ? `${path}?accept_breaking=true` : path
  const body = objectIn(await request<unknown>(url, { method: 'POST' }), path)
  const proposal = readProposal(objectIn(body.proposal, path))
  return {
    proposal,
    schema: readSchema(objectIn(body.schema, path), proposal.namespace),
    warnings: findingsIn(body.warnings),
  }
}

/** The POST body: the kind, the channel, and the body the direct route would take. */
export interface CreateProposalInput {
  kind: ProposalKind
  channel: string
  payload: PublishReleaseInput | RollbackReleaseInput | PromoteReleaseInput
}

/**
 * Proposes a change (live_ops and up). The server validates the payload with the
 * direct route's own rules and a dry run, so the refusals are the direct route's:
 * `409 stale_release`, `400 validation_failed`, `404 not_found`, `409 no_changes`.
 */
export async function createProposal(input: CreateProposalInput): Promise<Proposal> {
  const path = `${BASE}/proposals`
  return readProposal(objectIn(await request<unknown>(path, { method: 'POST', body: input }), path))
}

/** The author takes a pending proposal back. */
export async function withdrawProposal(id: number): Promise<Proposal> {
  const path = `${BASE}/proposals/${id}/withdraw`
  return readProposal(objectIn(await request<unknown>(path, { method: 'POST' }), path))
}

/** An admin refuses a pending proposal; the reason is required and kept. */
export async function rejectProposal(id: number, reason: string): Promise<Proposal> {
  const path = `${BASE}/proposals/${id}/reject`
  return readProposal(
    objectIn(await request<unknown>(path, { method: 'POST', body: { reason } }), path),
  )
}

export interface ApprovedProposal {
  proposal: Proposal
  release: Release
}

/**
 * An admin applies a pending proposal. `409 stale_revision` (see `isStaleRevision`)
 * means the channel moved since it was written and the proposal is now `stale`;
 * `409 proposal_not_pending` (`isProposalNotPending`) means someone decided first.
 */
export async function approveProposal(id: number): Promise<ApprovedProposal> {
  const path = `${BASE}/proposals/${id}/approve`
  const body = objectIn(await request<unknown>(path, { method: 'POST' }), path)
  return {
    proposal: readProposal(objectIn(body.proposal, path)),
    release: readRelease(objectIn(body.release, path)),
  }
}

export function isProposalNotPending(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'proposal_not_pending'
}

/** A direct publish, promote or rollback was refused because the channel needs approval. */
export function isApprovalRequired(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'approval_required'
}
