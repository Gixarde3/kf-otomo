import { HttpResponse, http } from 'msw'

/**
 * The change-proposal half of the fixture API: submit, list, read, withdraw, approve
 * and reject, with the rules services/config/internal/api/proposals.go states.
 *
 * It lives apart from handlers.ts because it needs the release handlers' own
 * helpers and not their route table. The three release mutations are passed in as
 * functions (`applyPublish`, `applyPromote`, `applyRollback`), so a proposal is
 * validated and approved by the same mock code a direct publish, promote or rollback
 * runs, exactly as the real service runs one transaction body for both. A submit
 * runs the change and then undoes it (the real one rolls back a savepoint) to get
 * the diff snapshot; an approval runs it for real.
 *
 * Two proposals are seeded, so a sandbox opens on something to review: a pending
 * release on staging, and a rejected promote to live. `approval_channels` is
 * `['staging']`: sign in as `live_ops`, compose a staging release, and the button
 * reads "Propose change"; sign in as an admin, open Review, and approve it.
 */

const CONFIG = '/api/admin/config'

/** What the fixture says CONFIG_APPROVAL_CHANNELS is. */
export const MOCK_APPROVAL_CHANNELS = ['staging']

type Status = 'pending' | 'approved' | 'rejected' | 'withdrawn' | 'applied' | 'failed' | 'stale'

interface Manifest {
  min_client_version: string
  config: Record<string, { version: number; sha256: string; size: number }>
  packs: { name: string; sha256: string; size: number }[]
  [key: string]: unknown
}

interface ReleaseLike {
  release_id: number
  message: string
  manifest: Manifest
  server_manifest: Manifest | null
}

interface MockUser {
  id: string
  name: string
  roles: string[]
}

interface ProposalRecord {
  id: number
  kind: 'release' | 'promote' | 'rollback' | 'schema'
  /** '' for a schema proposal, as Config answers it. */
  channel: string
  /** The namespace a schema proposal changes; null for the other kinds. */
  namespace: string | null
  payload: Record<string, unknown>
  base_release_id: number
  base_schema_version: number | null
  applied_schema_version: number | null
  diff_summary: Record<string, unknown>
  author_id: string
  author_name: string
  status: Status
  reviewer_id: string | null
  reviewer_name: string | null
  decision_reason: string | null
  created_at: string
  decided_at: string | null
  applied_release_id: number | null
  error: string | null
}

type Applier = (channel: string, body: Record<string, unknown>) => Response

export interface ProposalMockDeps {
  session: () => MockUser | null
  fail: (status: number, code: string, message: string, details?: unknown) => Response
  readJson: <T>(request: Request) => Promise<T | null>
  param: (value: unknown) => string
  headOf: (channel: string) => number
  findRelease: (channel: string, releaseId: number) => ReleaseLike | undefined
  hasChannel: (channel: string) => boolean
  /** The latest cut version of every namespace that has one: what a release can select. */
  publishable: () => { namespace: string; version: number }[]
  /** Undo what a dry run did: drop releases added since, restore the head. */
  checkpoint: (channel: string) => () => void
  applyPublish: Applier
  applyRollback: Applier
  /** `from` is the source channel, implied by the target. */
  applyPromote: (channel: string, from: string, body: Record<string, unknown>) => Response
  /** The namespace's current schema, or undefined for an unknown one. */
  schemaOf: (namespace: string) => { schema_version: number; body: unknown } | undefined
  /** Undo what a schema dry run did. */
  schemaCheckpoint: (namespace: string) => () => void
  /** The schema PATCH: a change set merged into the next schema version. */
  applySchema: (namespace: string, body: Record<string, unknown>) => Response
}

const SOURCE: Record<string, string> = { staging: 'dev', live: 'staging' }

function bumpPatch(version: string): string {
  const parts = version.split('.').map((part) => Number.parseInt(part, 10))
  if (parts.length !== 3 || parts.some((part) => Number.isNaN(part))) return version
  return `${parts[0]}.${parts[1]}.${parts[2] + 1}`
}

function summarise(before: ReleaseLike, after: ReleaseLike | Record<string, unknown>) {
  const next = after as unknown as ReleaseLike
  let added = 0
  let changed = 0
  let removed = 0
  for (const [a, b] of [
    [before.manifest.config, next.manifest.config],
    [before.server_manifest?.config ?? {}, next.server_manifest?.config ?? {}],
  ] as const) {
    for (const [namespace, entry] of Object.entries(b)) {
      const was = a[namespace]
      if (was === undefined) added += 1
      else if (was.version !== entry.version || was.sha256 !== entry.sha256) changed += 1
    }
    for (const namespace of Object.keys(a)) if (b[namespace] === undefined) removed += 1
  }
  const had = new Set(before.manifest.packs.map((pack) => pack.sha256))
  const want = new Set(next.manifest.packs.map((pack) => pack.sha256))
  return {
    configs_added: added,
    configs_changed: changed,
    configs_removed: removed,
    packs_added: [...want].filter((sha) => !had.has(sha)).length,
    packs_removed: [...had].filter((sha) => !want.has(sha)).length,
    min_client_version_changed:
      before.manifest.min_client_version !== next.manifest.min_client_version,
    client_update_changed: false,
  }
}

export function createProposalHandlers(deps: ProposalMockDeps) {
  const records: ProposalRecord[] = []
  let nextId = 1

  /** A schema payload is the PATCH body plus a message the PATCH does not take. */
  function schemaBody(payload: Record<string, unknown>): Record<string, unknown> {
    const { message: _message, ...body } = payload
    void _message
    return body
  }

  /** Run a schema change set, read what it produced, undo it. */
  async function schemaDryRun(
    namespace: string,
    payload: Record<string, unknown>,
  ): Promise<{ response: Response; snapshot: Record<string, unknown> | null }> {
    const before = deps.schemaOf(namespace)
    const undo = deps.schemaCheckpoint(namespace)
    const response = deps.applySchema(namespace, schemaBody(payload))
    let snapshot: Record<string, unknown> | null = null
    if (response.status < 400 && before !== undefined) {
      const after = (await response.clone().json()) as { schema: unknown }
      const changes = Array.isArray(payload.changes) ? payload.changes.length : 0
      snapshot = {
        before: { schema_version: before.schema_version, schema: before.body },
        after: { schema: after.schema },
        summary: { changes, warnings: [], breaking: [] },
      }
    }
    undo()
    return { response, snapshot }
  }

  function apply(record: Pick<ProposalRecord, 'kind' | 'channel' | 'payload'>): Response {
    switch (record.kind) {
      case 'release':
        return deps.applyPublish(record.channel, record.payload)
      case 'rollback':
        return deps.applyRollback(record.channel, record.payload)
      default:
        return deps.applyPromote(record.channel, SOURCE[record.channel] ?? '', record.payload)
    }
  }

  /** Run the change, read what it produced, undo it. */
  async function dryRun(
    record: Pick<ProposalRecord, 'kind' | 'channel' | 'payload'>,
  ): Promise<{ response: Response; snapshot: Record<string, unknown> | null }> {
    const head = deps.findRelease(record.channel, deps.headOf(record.channel))
    const undo = deps.checkpoint(record.channel)
    const response = apply(record)
    // Undone before anything is awaited. Reading the body below yields to the event loop, and a
    // request answered in that gap (the release history loading beside the proposals badge)
    // would see the dry run's release as the channel's head: a rejected promote showing as
    // live. The server's dry run is a rolled-back transaction nobody else can see; this keeps
    // the fixture the same. The response already holds its body, so reading it later is safe.
    undo()
    let snapshot: Record<string, unknown> | null = null
    if (response.status < 400 && head !== undefined) {
      const after = (await response.clone().json()) as ReleaseLike
      snapshot = {
        before: {
          release_id: head.release_id,
          manifest: head.manifest,
          server_manifest: head.server_manifest,
        },
        after: { manifest: after.manifest, server_manifest: after.server_manifest },
        summary: summarise(head, after),
      }
    }
    return { response, snapshot }
  }

  function item(record: ProposalRecord) {
    const summary = (record.diff_summary.summary ?? null) as unknown
    const message =
      typeof record.payload.message === 'string' && record.payload.message.trim() !== ''
        ? record.payload.message
        : record.kind === 'rollback'
          ? `roll back to release ${String(record.payload.release_id)}`
          : ''
    const { diff_summary: _snapshot, ...rest } = record
    void _snapshot
    return { ...rest, message, summary }
  }

  function seed(): void {
    const staging = deps.findRelease('staging', deps.headOf('staging'))
    if (staging === undefined) return
    // The latest cut version of each namespace, not the head's own: the fixture's release
    // manifests name versions the namespace store never cut, and a proposal has to be
    // one the dry run accepts.
    const versions = deps.publishable()
    const minimum = bumpPatch(staging.manifest.min_client_version)
    const payload = {
      base_release_id: staging.release_id,
      versions,
      packs: staging.manifest.packs.map((pack) => ({ sha256: pack.sha256 })),
      min_client_version: minimum,
      message: `Raise the minimum client to ${minimum}`,
    }
    const created = Date.now() - 3 * 60 * 60 * 1000
    const pending: ProposalRecord = {
      id: nextId++,
      kind: 'release',
      channel: 'staging',
      payload,
      base_release_id: staging.release_id,
      diff_summary: {},
      author_id: 'usr_dana',
      author_name: 'Dana Okoye',
      status: 'pending',
      reviewer_id: null,
      reviewer_name: null,
      decision_reason: null,
      created_at: new Date(created).toISOString(),
      decided_at: null,
      applied_release_id: null,
      namespace: null,
      base_schema_version: null,
      applied_schema_version: null,
      error: null,
    }
    const rejected: ProposalRecord = {
      id: nextId++,
      kind: 'promote',
      channel: 'live',
      payload: { base_release_id: deps.headOf('live'), message: 'Promote the staging build' },
      base_release_id: deps.headOf('live'),
      diff_summary: {},
      author_id: 'usr_dana',
      author_name: 'Dana Okoye',
      status: 'rejected',
      reviewer_id: 'usr_admin',
      reviewer_name: 'Ana Ruiz',
      decision_reason: 'Wait until the Friday freeze lifts.',
      created_at: new Date(created - 26 * 60 * 60 * 1000).toISOString(),
      decided_at: new Date(created - 25 * 60 * 60 * 1000).toISOString(),
      applied_release_id: null,
      namespace: null,
      base_schema_version: null,
      applied_schema_version: null,
      error: null,
    }
    records.push(rejected, pending)
    records.sort((x, y) => y.id - x.id)
  }
  seed()

  /**
   * The seeded rows' diffs come from the same dry run a submit uses, so they open on a
   * real diff. The run reads a response body, which is asynchronous, so it happens once,
   * on the first read, rather than while the module loads.
   */
  let filled: Promise<void> | null = null
  function ready(): Promise<void> {
    filled ??= (async () => {
      for (const record of records) {
        if (Object.keys(record.diff_summary).length > 0) continue
        const head = deps.findRelease(record.channel, deps.headOf(record.channel))
        if (head === undefined) continue
        const { snapshot } = await dryRun(record)
        record.diff_summary = snapshot ?? {
          before: {
            release_id: head.release_id,
            manifest: head.manifest,
            server_manifest: head.server_manifest,
          },
          after: { manifest: head.manifest, server_manifest: head.server_manifest },
          summary: summarise(head, head),
        }
      }
    })()
    return filled
  }

  function find(idRaw: unknown): ProposalRecord | undefined {
    const id = Number.parseInt(deps.param(idRaw), 10)
    return records.find((record) => record.id === id)
  }

  const notPending = (record: ProposalRecord) =>
    deps.fail(409, 'proposal_not_pending', `proposal is ${record.status}, not pending`, {
      status: record.status,
    })

  /** POST /proposals for kind "schema": the schema PATCH, dry-run. */
  async function submitSchema(
    user: MockUser,
    body: { channel?: unknown; namespace?: unknown; payload?: unknown },
  ): Promise<Response> {
    if (typeof body.channel === 'string' && body.channel !== '') {
      return deps.fail(
        400,
        'validation_failed',
        'a schema proposal names a namespace, not a channel',
      )
    }
    const namespace = typeof body.namespace === 'string' ? body.namespace : ''
    if (namespace === '') {
      return deps.fail(400, 'validation_failed', 'namespace is required for a schema proposal')
    }
    if (typeof body.payload !== 'object' || body.payload === null || Array.isArray(body.payload)) {
      return deps.fail(
        400,
        'validation_failed',
        'payload must be the JSON object the matching direct route takes',
      )
    }
    const payload = body.payload as Record<string, unknown>
    const { response, snapshot } = await schemaDryRun(namespace, payload)
    if (response.status >= 400 || snapshot === null) return response
    const base = payload.base_schema_version
    const record: ProposalRecord = {
      id: nextId++,
      kind: 'schema',
      channel: '',
      namespace,
      payload,
      base_release_id: 0,
      base_schema_version: typeof base === 'number' ? base : 0,
      applied_schema_version: null,
      diff_summary: snapshot,
      author_id: user.id,
      author_name: user.name,
      status: 'pending',
      reviewer_id: null,
      reviewer_name: null,
      decision_reason: null,
      created_at: new Date().toISOString(),
      decided_at: null,
      applied_release_id: null,
      error: null,
    }
    records.unshift(record)
    return HttpResponse.json(item(record), { status: 201 })
  }

  /** POST /proposals/{id}/approve for a schema proposal: the PATCH, for real. */
  async function approveSchema(record: ProposalRecord, user: MockUser): Promise<Response> {
    const namespace = record.namespace ?? ''
    const response = deps.applySchema(namespace, schemaBody(record.payload))
    record.reviewer_id = user.id
    record.reviewer_name = user.name
    record.decided_at = new Date().toISOString()
    if (response.status === 409) {
      const failure = (await response.clone().json()) as { error?: { code?: string } }
      if (failure.error?.code === 'conflicts') {
        const current = deps.schemaOf(namespace)?.schema_version ?? 0
        record.status = 'stale'
        record.error = `the ${namespace} schema has moved from version ${String(record.base_schema_version)} to ${current} since the proposal was written, and part of it changed the same elements`
        return deps.fail(409, 'stale_revision', record.error, {
          base_schema_version: record.base_schema_version,
          current_schema_version: current,
          conflicts: [],
        })
      }
    }
    if (response.status >= 400) {
      const failure = (await response.clone().json()) as { error?: { message?: string } }
      record.status = 'failed'
      record.error = failure.error?.message ?? 'the change could not be applied'
      return response
    }
    const saved = (await response.clone().json()) as Record<string, unknown>
    record.status = 'applied'
    record.applied_schema_version =
      typeof saved.schema_version === 'number' ? saved.schema_version : null
    const { saves: _saves, warnings: _warnings, ...schema } = saved
    void _saves
    void _warnings
    return HttpResponse.json({ proposal: item(record), schema, warnings: [] })
  }

  return [
    http.post(`${CONFIG}/proposals`, async ({ request }) => {
      const user = deps.session()
      if (user === null || !user.roles.some((role) => role === 'live_ops' || role === 'admin')) {
        return deps.fail(403, 'insufficient_role', 'proposing a change needs the live_ops role')
      }
      const body = await deps.readJson<{
        kind?: unknown
        channel?: unknown
        namespace?: unknown
        payload?: unknown
      }>(request)
      if (body === null)
        return deps.fail(400, 'validation_failed', 'request body is not valid JSON')
      const kind = body.kind
      if (kind === 'schema') return submitSchema(user, body)
      if (kind !== 'release' && kind !== 'promote' && kind !== 'rollback') {
        return deps.fail(
          400,
          'validation_failed',
          'kind must be one of release, promote, rollback or schema',
        )
      }
      const channel = typeof body.channel === 'string' ? body.channel : ''
      if (!deps.hasChannel(channel)) {
        return deps.fail(400, 'validation_failed', 'channel must be one of dev, staging or live')
      }
      if (
        typeof body.payload !== 'object' ||
        body.payload === null ||
        Array.isArray(body.payload)
      ) {
        return deps.fail(
          400,
          'validation_failed',
          'payload must be the JSON object the matching direct route takes',
        )
      }
      if (kind === 'promote' && SOURCE[channel] === undefined) {
        return deps.fail(
          400,
          'validation_failed',
          `channel ${channel} has no lower channel to promote from`,
        )
      }
      const payload = body.payload as Record<string, unknown>
      const candidate: Pick<ProposalRecord, 'kind' | 'channel' | 'payload'> = {
        kind,
        channel,
        payload,
      }
      const { response, snapshot } = await dryRun(candidate)
      if (response.status >= 400 || snapshot === null) return response

      const base = payload.base_release_id
      const record: ProposalRecord = {
        id: nextId++,
        kind,
        channel,
        payload,
        base_release_id: typeof base === 'number' ? base : deps.headOf(channel),
        diff_summary: snapshot,
        author_id: user.id,
        author_name: user.name,
        status: 'pending',
        reviewer_id: null,
        reviewer_name: null,
        decision_reason: null,
        created_at: new Date().toISOString(),
        decided_at: null,
        applied_release_id: null,
        namespace: null,
        base_schema_version: null,
        applied_schema_version: null,
        error: null,
      }
      records.unshift(record)
      return HttpResponse.json(item(record), { status: 201 })
    }),

    http.get(`${CONFIG}/proposals`, async ({ request }) => {
      await ready()
      const url = new URL(request.url)
      const status = url.searchParams.get('status') ?? ''
      const channel = url.searchParams.get('channel') ?? ''
      const kind = url.searchParams.get('kind') ?? ''
      const namespace = url.searchParams.get('namespace') ?? ''
      const before = Number.parseInt(url.searchParams.get('before') ?? '', 10)
      const limit = Number.parseInt(url.searchParams.get('limit') ?? '', 10) || 50
      const eligible = records
        .filter((record) => status === '' || record.status === status)
        .filter((record) => channel === '' || record.channel === channel)
        .filter((record) => kind === '' || record.kind === kind)
        .filter((record) => namespace === '' || record.namespace === namespace)
        .filter((record) => Number.isNaN(before) || record.id < before)
      const page = eligible.slice(0, limit)
      return HttpResponse.json({
        proposals: page.map(item),
        next_before: eligible.length > limit ? page[page.length - 1].id : null,
        pending_count: records.filter((record) => record.status === 'pending').length,
        approval_channels: MOCK_APPROVAL_CHANNELS,
      })
    }),

    http.get(`${CONFIG}/proposals/:id`, async ({ params }) => {
      await ready()
      const record = find(params.id)
      if (record === undefined) return deps.fail(404, 'not_found', 'no such proposal')
      if (record.kind === 'schema') {
        return HttpResponse.json({
          ...item(record),
          diff_summary: record.diff_summary,
          current_head_release_id: 0,
          current_schema_version: deps.schemaOf(record.namespace ?? '')?.schema_version,
        })
      }
      return HttpResponse.json({
        ...item(record),
        diff_summary: record.diff_summary,
        current_head_release_id: deps.headOf(record.channel),
      })
    }),

    http.post(`${CONFIG}/proposals/:id/withdraw`, ({ params }) => {
      const user = deps.session()
      if (user === null || !user.roles.some((role) => role === 'live_ops' || role === 'admin')) {
        return deps.fail(403, 'insufficient_role', 'withdrawing needs the live_ops role')
      }
      const record = find(params.id)
      if (record === undefined) return deps.fail(404, 'not_found', 'no such proposal')
      if (record.status !== 'pending') return notPending(record)
      if (record.author_id !== user.id) {
        return deps.fail(403, 'not_author', 'only the author may withdraw a proposal')
      }
      record.status = 'withdrawn'
      record.decided_at = new Date().toISOString()
      return HttpResponse.json(item(record))
    }),

    http.post(`${CONFIG}/proposals/:id/reject`, async ({ params, request }) => {
      const user = deps.session()
      if (!user?.roles.includes('admin')) {
        return deps.fail(403, 'insufficient_role', 'rejecting a proposal requires an admin')
      }
      const body = await deps.readJson<{ reason?: unknown }>(request)
      const reason = typeof body?.reason === 'string' ? body.reason.trim() : ''
      if (reason === '') return deps.fail(400, 'validation_failed', 'reason is required')
      const record = find(params.id)
      if (record === undefined) return deps.fail(404, 'not_found', 'no such proposal')
      if (record.status !== 'pending') return notPending(record)
      record.status = 'rejected'
      record.reviewer_id = user.id
      record.reviewer_name = user.name
      record.decision_reason = reason
      record.decided_at = new Date().toISOString()
      return HttpResponse.json(item(record))
    }),

    http.post(`${CONFIG}/proposals/:id/approve`, async ({ params }) => {
      await ready()
      const user = deps.session()
      if (!user?.roles.includes('admin')) {
        return deps.fail(403, 'insufficient_role', 'approving a proposal requires an admin')
      }
      const record = find(params.id)
      if (record === undefined) return deps.fail(404, 'not_found', 'no such proposal')
      if (record.status !== 'pending') return notPending(record)
      if (record.kind === 'schema') return approveSchema(record, user)

      const head = deps.headOf(record.channel)
      if (head !== record.base_release_id) {
        record.status = 'stale'
        record.reviewer_id = user.id
        record.reviewer_name = user.name
        record.decided_at = new Date().toISOString()
        record.error = `channel ${record.channel} has moved from release ${record.base_release_id} to ${head} since the proposal was written`
        return deps.fail(409, 'stale_revision', record.error, {
          base_release_id: record.base_release_id,
          head_release_id: head,
        })
      }

      const response = apply(record)
      if (response.status >= 400) {
        const failure = (await response.clone().json()) as { error?: { message?: string } }
        record.status = 'failed'
        record.reviewer_id = user.id
        record.reviewer_name = user.name
        record.decided_at = new Date().toISOString()
        record.error = failure.error?.message ?? 'the change could not be applied'
        return response
      }
      const release = (await response.clone().json()) as { release_id: number }
      record.status = 'applied'
      record.reviewer_id = user.id
      record.reviewer_name = user.name
      record.decided_at = new Date().toISOString()
      record.applied_release_id = release.release_id
      return HttpResponse.json({ proposal: item(record), release })
    }),
  ]
}
