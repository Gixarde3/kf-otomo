import { HttpResponse, http } from 'msw'
import { describe, expect, it } from 'vitest'

import {
  approveProposal,
  approveSchemaProposal,
  createSchemaProposal,
  createProposal,
  getApprovalChannels,
  getProposal,
  isApprovalRequired,
  isProposalNotPending,
  isStaleRevision,
  listProposals,
  rejectProposal,
  type Proposal,
} from '@/api/config'
import { ApiError } from '@/api/errors'
import type { DraftChange } from '@/config/changeSet'
import {
  approveNeedsTypedConfirm,
  canWithdraw,
  proposalTarget,
  proposesSchemaChange,
  schemaMovedSince,
  schemaProposalChanges,
  proposesInsteadOfPublishing,
  statusKind,
  summaryLine,
} from '@/config/proposals'
import { server } from '@/mocks/server'

/**
 * The pure rules of the Review screens, and the client's reading of the wire. The
 * requests go through the fixture server with a handler of the test's own, so the
 * paths, the methods and the field names are the ones the service documents.
 */

describe('proposesInsteadOfPublishing', () => {
  const listed = ['staging', 'live']

  it('is true only for live_ops on a listed channel', () => {
    expect(proposesInsteadOfPublishing(['live_ops'], 'staging', listed)).toBe(true)
    expect(proposesInsteadOfPublishing(['live_ops'], 'dev', listed)).toBe(false)
    expect(proposesInsteadOfPublishing(['live_ops'], 'staging', [])).toBe(false)
  })

  it('is false for an admin, who publishes directly', () => {
    expect(proposesInsteadOfPublishing(['admin'], 'live', listed)).toBe(false)
    expect(proposesInsteadOfPublishing(['live_ops', 'admin'], 'live', listed)).toBe(false)
  })

  it('is false for a viewer and for a role this build does not know', () => {
    expect(proposesInsteadOfPublishing(['viewer'], 'live', listed)).toBe(false)
    expect(proposesInsteadOfPublishing(['supervisor'], 'live', listed)).toBe(false)
    expect(proposesInsteadOfPublishing([], 'live', listed)).toBe(false)
  })
})

describe('presentation rules', () => {
  const base = { status: 'pending', authorId: 'usr_dana' } as Proposal

  it('types the word only for live', () => {
    expect(approveNeedsTypedConfirm('live')).toBe(true)
    expect(approveNeedsTypedConfirm('staging')).toBe(false)
  })

  it('lets only the author withdraw, and only while pending', () => {
    expect(canWithdraw(base, 'usr_dana')).toBe(true)
    expect(canWithdraw(base, 'usr_other')).toBe(false)
    expect(canWithdraw(base, undefined)).toBe(false)
    expect(canWithdraw({ ...base, status: 'applied' }, 'usr_dana')).toBe(false)
  })

  it('colours a status and always names it', () => {
    expect(statusKind('pending')).toBe('warn')
    expect(statusKind('applied')).toBe('ok')
    expect(statusKind('rejected')).toBe('danger')
    expect(statusKind('failed')).toBe('danger')
    expect(statusKind('stale')).toBe('neutral')
    expect(statusKind('withdrawn')).toBe('neutral')
  })

  it('summarises what a proposal changes', () => {
    const zero = {
      configsAdded: 0,
      configsChanged: 0,
      configsRemoved: 0,
      packsAdded: 0,
      packsRemoved: 0,
      minClientVersionChanged: false,
      clientUpdateChanged: false,
    }
    expect(summaryLine({ ...base, summary: null } as Proposal)).toBe('')
    expect(summaryLine({ ...base, summary: zero } as Proposal)).toBe('no content change')
    expect(
      summaryLine({
        ...base,
        summary: { ...zero, configsChanged: 2, packsAdded: 1, minClientVersionChanged: true },
      } as Proposal),
    ).toBe('2 namespaces, 1 pack, min client version')
  })
})

describe('the proposals client', () => {
  it('reads a page, with the pending count and the approval channels', async () => {
    let seen = ''
    server.use(
      http.get('/api/admin/config/proposals', ({ request }) => {
        seen = new URL(request.url).search
        return HttpResponse.json({
          proposals: [
            {
              id: 5,
              kind: 'rollback',
              channel: 'live',
              status: 'pending',
              message: 'roll back to release 2',
              payload: { release_id: 2, base_release_id: 4 },
              base_release_id: 4,
              summary: { configs_changed: 1 },
              author_id: 'usr_dana',
              author_name: 'Dana Okoye',
              reviewer_id: null,
              reviewer_name: null,
              decision_reason: null,
              created_at: '2026-09-20T10:00:00Z',
              decided_at: null,
              applied_release_id: null,
              error: null,
            },
          ],
          next_before: 5,
          pending_count: 3,
          approval_channels: ['live'],
        })
      }),
    )

    const page = await listProposals({ status: 'pending', channel: 'live', limit: 10 })
    expect(seen).toBe('?status=pending&channel=live&limit=10')
    expect(page.pendingCount).toBe(3)
    expect(page.approvalChannels).toEqual(['live'])
    expect(page.nextBefore).toBe(5)
    expect(page.proposals[0]).toMatchObject({
      id: 5,
      kind: 'rollback',
      status: 'pending',
      authorName: 'Dana Okoye',
      baseReleaseId: 4,
      reviewerId: null,
      appliedReleaseId: null,
    })
    expect(page.proposals[0].summary?.configsChanged).toBe(1)
  })

  it('reads the approval channels from a list of one', async () => {
    server.use(
      http.get('/api/admin/config/proposals', ({ request }) => {
        expect(new URL(request.url).searchParams.get('limit')).toBe('1')
        return HttpResponse.json({
          proposals: [],
          next_before: null,
          pending_count: 0,
          approval_channels: ['staging', 'live'],
        })
      }),
    )
    expect(await getApprovalChannels()).toEqual(['staging', 'live'])
  })

  it('reads the diff snapshot of one proposal into the manifests the diff walker takes', async () => {
    const manifest = (version: number) => ({
      format: 1,
      channel: 'staging',
      release_id: 3,
      created_at: '2026-09-20T00:00:00Z',
      min_client_version: '1.1.0',
      config: { 'balance.weapons': { version, sha256: 'ab', size: 1 } },
      packs: [],
    })
    server.use(
      http.get('/api/admin/config/proposals/:id', () =>
        HttpResponse.json({
          id: 5,
          kind: 'release',
          channel: 'staging',
          status: 'pending',
          diff_summary: {
            before: { release_id: 3, manifest: manifest(11), server_manifest: null },
            after: { manifest: manifest(12), server_manifest: manifest(1) },
          },
          current_head_release_id: 3,
        }),
      ),
    )
    const found = await getProposal(5)
    expect(found.currentHeadReleaseId).toBe(3)
    expect(found.diff?.beforeReleaseId).toBe(3)
    expect(found.diff?.before.manifest.config['balance.weapons'].version).toBe(11)
    expect(found.diff?.after.manifest.config['balance.weapons'].version).toBe(12)
    expect(found.diff?.after.serverManifest).not.toBeNull()
    expect(found.diff?.before.serverManifest).toBeNull()
  })

  it('posts the kind, channel and payload, and the reason as a reject body', async () => {
    const bodies: unknown[] = []
    server.use(
      http.post('/api/admin/config/proposals', async ({ request }) => {
        bodies.push(await request.json())
        return HttpResponse.json(
          { id: 8, kind: 'rollback', channel: 'dev', status: 'pending' },
          { status: 201 },
        )
      }),
      http.post('/api/admin/config/proposals/:id/reject', async ({ request, params }) => {
        bodies.push({ id: params.id, ...((await request.json()) as object) })
        return HttpResponse.json({ id: 8, status: 'rejected' })
      }),
    )
    const created = await createProposal({
      kind: 'rollback',
      channel: 'dev',
      payload: { release_id: 1, base_release_id: 2 },
    })
    expect(created.id).toBe(8)
    await rejectProposal(8, 'not now')
    expect(bodies).toEqual([
      { kind: 'rollback', channel: 'dev', payload: { release_id: 1, base_release_id: 2 } },
      { id: '8', reason: 'not now' },
    ])
  })

  it('reads an approval into the proposal and the release', async () => {
    server.use(
      http.post('/api/admin/config/proposals/:id/approve', () =>
        HttpResponse.json({
          proposal: { id: 8, status: 'applied', applied_release_id: 12 },
          release: {
            release_id: 12,
            channel: 'dev',
            manifest_sha256: 'x',
            min_client_version: '1.0.0',
            message: 'm',
            created_by: 'usr_admin',
            created_at: '2026-09-20T00:00:00Z',
            manifest: {},
          },
        }),
      ),
    )
    const done = await approveProposal(8)
    expect(done.proposal.status).toBe('applied')
    expect(done.proposal.appliedReleaseId).toBe(12)
    expect(done.release.releaseId).toBe(12)
  })

  it('names the three refusals a caller branches on', () => {
    const refuse = (code: string) =>
      new ApiError({ status: 409, code, message: code, requestId: null })
    expect(isStaleRevision(refuse('stale_revision'))).toBe(true)
    expect(isProposalNotPending(refuse('proposal_not_pending'))).toBe(true)
    expect(isApprovalRequired(refuse('approval_required'))).toBe(true)
    expect(isApprovalRequired(refuse('stale_release'))).toBe(false)
    expect(isProposalNotPending(new Error('x'))).toBe(false)
  })
})

describe('schema proposals', () => {
  it('lets live_ops propose a schema change and an admin save it', () => {
    expect(proposesSchemaChange(['live_ops'])).toBe(true)
    expect(proposesSchemaChange(['admin'])).toBe(false)
    expect(proposesSchemaChange(['live_ops', 'admin'])).toBe(false)
    expect(proposesSchemaChange(['viewer'])).toBe(false)
  })

  it('names the namespace as the target and counts the changes', () => {
    const schema = {
      kind: 'schema',
      channel: '',
      namespace: 'balance.weapons',
      summary: null,
      schemaSummary: {
        changes: 2,
        warnings: [],
        breaking: [{ source: 'draft', pointer: '/a', message: 'x' }],
      },
    } as unknown as Proposal
    expect(proposalTarget(schema)).toBe('balance.weapons')
    expect(proposalTarget({ kind: 'release', channel: 'live' } as Proposal)).toBe('live')
    expect(summaryLine(schema)).toBe('2 changes, breaks 1 value')
  })

  it('submits the PATCH body with a message, under kind schema', async () => {
    let sent: unknown = null
    server.use(
      http.post('/api/admin/config/proposals', async ({ request }) => {
        sent = await request.json()
        return HttpResponse.json(
          {
            id: 21,
            kind: 'schema',
            channel: '',
            namespace: 'balance.weapons',
            status: 'pending',
            message: 'Whole numbers',
            payload: {},
            base_release_id: 0,
            base_schema_version: 4,
            summary: { changes: 1, warnings: [], breaking: [] },
            author_id: 'usr_dana',
            author_name: 'Dana Okoye',
            created_at: '2026-09-20T10:00:00Z',
            applied_schema_version: null,
          },
          { status: 201 },
        )
      }),
    )
    const changes: DraftChange[] = [{ op: 'set', path: ['type'], was: 'number', value: 'integer' }]
    const proposal = await createSchemaProposal('balance.weapons', 4, changes, '  Whole numbers ')

    expect(sent).toEqual({
      kind: 'schema',
      namespace: 'balance.weapons',
      payload: { base_schema_version: 4, changes, message: 'Whole numbers' },
    })
    expect(proposal).toMatchObject({
      id: 21,
      kind: 'schema',
      namespace: 'balance.weapons',
      baseSchemaVersion: 4,
      summary: null,
      schemaSummary: { changes: 1, warnings: [], breaking: [] },
    })
  })

  it('reads a schema proposal with its before and after schema', async () => {
    server.use(
      http.get('/api/admin/config/proposals/21', () =>
        HttpResponse.json({
          id: 21,
          kind: 'schema',
          channel: '',
          namespace: 'balance.weapons',
          status: 'pending',
          base_release_id: 0,
          base_schema_version: 4,
          summary: { changes: 1, warnings: [], breaking: [] },
          diff_summary: {
            before: { schema_version: 4, schema: { type: 'number' } },
            after: { schema: { type: 'integer' } },
            summary: { changes: 1 },
          },
          current_head_release_id: 0,
          current_schema_version: 5,
        }),
      ),
    )
    const detail = await getProposal(21)
    expect(detail.diff).toBeNull()
    expect(detail.schemaDiff).toEqual({
      beforeSchemaVersion: 4,
      before: { type: 'number' },
      after: { type: 'integer' },
    })
    expect(detail.currentSchemaVersion).toBe(5)
    expect(schemaMovedSince(detail)).toBe(true)
    expect(schemaProposalChanges(detail)).toEqual([
      { op: 'replace', path: '/type', from: 'number', to: 'integer' },
    ])
  })

  it('approves with accept_breaking only when asked, and reads the new version', async () => {
    const seen: string[] = []
    server.use(
      http.post('/api/admin/config/proposals/21/approve', ({ request }) => {
        seen.push(new URL(request.url).search)
        return HttpResponse.json({
          proposal: {
            id: 21,
            kind: 'schema',
            namespace: 'balance.weapons',
            status: 'applied',
            applied_schema_version: 5,
          },
          schema: { namespace: 'balance.weapons', schema_version: 5, schema: { type: 'integer' } },
          warnings: [],
        })
      }),
    )
    const done = await approveSchemaProposal(21)
    await approveSchemaProposal(21, { acceptBreaking: true })

    expect(seen).toEqual(['', '?accept_breaking=true'])
    expect(done.schema.schemaVersion).toBe(5)
    expect(done.proposal.appliedSchemaVersion).toBe(5)
  })
})
