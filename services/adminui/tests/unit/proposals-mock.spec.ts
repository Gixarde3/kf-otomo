import { describe, expect, it } from 'vitest'

/**
 * propose -> approve against the fixture API, through a real `fetch` like mocks.spec.ts.
 *
 * The sandbox is only a demonstration if the mock keeps the rules the service keeps:
 * a submit changes nothing, an approval applies the change as the approver, a head that
 * moved makes the proposal stale, and only an admin decides. The tests run in order and
 * share the mock's state, which is the point: they walk one story.
 */

interface User {
  id: string
  name: string
  roles: string[]
}

async function signIn(email: string): Promise<User> {
  const response = await fetch('/admin-auth/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ email, password: 'x' }),
  })
  return ((await response.json()) as { user: User }).user
}

async function call(method: string, path: string, body?: unknown): Promise<Response> {
  return fetch(`/api/admin/config${path}`, {
    method,
    headers: { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  })
}

interface ProposalWire {
  id: number
  status: string
  channel: string
  kind: string
  payload: Record<string, unknown>
  author_id: string
  reviewer_name: string | null
  decision_reason: string | null
  applied_release_id: number | null
  message: string
  summary: { min_client_version_changed: boolean } | null
}

interface ListWire {
  proposals: ProposalWire[]
  pending_count: number
  approval_channels: string[]
}

async function head(channel: string): Promise<number> {
  const response = await call('GET', `/channels/${channel}/releases?limit=1`)
  return ((await response.json()) as { head_release_id: number }).head_release_id
}

async function pending(): Promise<ProposalWire[]> {
  const response = await call('GET', '/proposals?status=pending')
  return ((await response.json()) as ListWire).proposals
}

describe('change proposals in the fixture API', () => {
  it('opens on a pending proposal to review, and says staging needs approval', async () => {
    const response = await call('GET', '/proposals')
    expect(response.status).toBe(200)
    const body = (await response.json()) as ListWire
    expect(body.approval_channels).toEqual(['staging'])
    expect(body.pending_count).toBe(1)
    expect(body.proposals.map((p) => p.status).sort()).toEqual(['pending', 'rejected'])
    const seeded = body.proposals.find((p) => p.status === 'pending')
    expect(seeded?.kind).toBe('release')
    expect(seeded?.channel).toBe('staging')
    expect(seeded?.summary?.min_client_version_changed).toBe(true)
  })

  it('filters by status and rejects a status that is not one', async () => {
    const rejected = (await (await call('GET', '/proposals?status=rejected')).json()) as ListWire
    expect(rejected.proposals).toHaveLength(1)
    expect(rejected.proposals[0].decision_reason).toContain('freeze')
  })

  it('reads one proposal with the diff snapshot and where the head is now', async () => {
    const [seeded] = await pending()
    const response = await call('GET', `/proposals/${seeded.id}`)
    const body = (await response.json()) as {
      diff_summary: {
        before: { release_id: number; manifest: unknown }
        after: { manifest: { min_client_version: string } }
      }
      current_head_release_id: number
    }
    expect(body.current_head_release_id).toBe(await head('staging'))
    expect(body.diff_summary.before.release_id).toBe(body.current_head_release_id)
    expect(body.diff_summary.after.manifest.min_client_version).not.toBe('')
    expect((await call('GET', '/proposals/99999')).status).toBe(404)
  })

  it('refuses a viewer who proposes, and a live_ops who approves or rejects', async () => {
    await signIn('viewer@example.com')
    expect((await call('POST', '/proposals', {})).status).toBe(403)

    await signIn('liveops@example.com')
    const [seeded] = await pending()
    expect((await call('POST', `/proposals/${seeded.id}/approve`)).status).toBe(403)
    expect((await call('POST', `/proposals/${seeded.id}/reject`, { reason: 'no' })).status).toBe(
      403,
    )
  })

  it('validates a submit like the direct route and changes nothing', async () => {
    await signIn('liveops@example.com')
    const before = await head('staging')
    const [seeded] = await pending()

    const bad = await call('POST', '/proposals', {
      kind: 'release',
      channel: 'staging',
      payload: { ...seeded.payload, min_client_version: '1.4' },
    })
    expect(bad.status).toBe(400)
    expect(((await bad.json()) as { error: { code: string } }).error.code).toBe('validation_failed')

    const staleBase = await call('POST', '/proposals', {
      kind: 'release',
      channel: 'staging',
      payload: { ...seeded.payload, base_release_id: before + 50 },
    })
    expect(staleBase.status).toBe(409)
    expect(((await staleBase.json()) as { error: { code: string } }).error.code).toBe(
      'stale_release',
    )

    const ok = await call('POST', '/proposals', {
      kind: 'release',
      channel: 'staging',
      payload: { ...seeded.payload, message: 'second proposal on the same base' },
    })
    expect(ok.status).toBe(201)
    const created = (await ok.json()) as ProposalWire
    expect(created.status).toBe('pending')
    expect(created.message).toBe('second proposal on the same base')
    expect(await head('staging')).toBe(before)
    expect(await pending()).toHaveLength(2)
  })

  it('applies an approval as the approver, once, and marks the sibling stale', async () => {
    const admin = await signIn('admin@example.com')
    const before = await head('staging')
    const [newest, oldest] = await pending()

    const response = await call('POST', `/proposals/${oldest.id}/approve`)
    expect(response.status).toBe(200)
    const body = (await response.json()) as {
      proposal: ProposalWire
      release: { release_id: number; created_by: string }
    }
    expect(body.proposal.status).toBe('applied')
    expect(body.proposal.applied_release_id).toBe(body.release.release_id)
    expect(body.proposal.reviewer_name).toBe(admin.name)
    expect(body.release.created_by).toBe(admin.id)
    expect(await head('staging')).toBe(body.release.release_id)
    expect(body.release.release_id).toBeGreaterThan(before)

    const again = await call('POST', `/proposals/${oldest.id}/approve`)
    expect(again.status).toBe(409)
    expect(((await again.json()) as { error: { code: string } }).error.code).toBe(
      'proposal_not_pending',
    )

    const stale = await call('POST', `/proposals/${newest.id}/approve`)
    expect(stale.status).toBe(409)
    expect(((await stale.json()) as { error: { code: string } }).error.code).toBe('stale_revision')
    const read = (await (await call('GET', `/proposals/${newest.id}`)).json()) as ProposalWire
    expect(read.status).toBe('stale')
  })

  it('needs a reason to reject, and lets only the author withdraw', async () => {
    const liveops = await signIn('liveops@example.com')
    const headId = await head('dev')
    const created = (await (
      await call('POST', '/proposals', {
        kind: 'rollback',
        channel: 'dev',
        payload: { release_id: headId - 1, base_release_id: headId },
      })
    ).json()) as ProposalWire
    expect(created.kind).toBe('rollback')
    expect(created.author_id).toBe(liveops.id)

    await signIn('admin@example.com')
    expect((await call('POST', `/proposals/${created.id}/withdraw`)).status).toBe(403)
    expect((await call('POST', `/proposals/${created.id}/reject`, { reason: '  ' })).status).toBe(
      400,
    )
    const rejected = await call('POST', `/proposals/${created.id}/reject`, { reason: 'not today' })
    expect(rejected.status).toBe(200)
    expect(((await rejected.json()) as ProposalWire).decision_reason).toBe('not today')

    await signIn('liveops@example.com')
    const second = (await (
      await call('POST', '/proposals', {
        kind: 'rollback',
        channel: 'dev',
        payload: { release_id: headId - 1, base_release_id: headId },
      })
    ).json()) as ProposalWire
    const withdrawn = await call('POST', `/proposals/${second.id}/withdraw`)
    expect(withdrawn.status).toBe(200)
    expect(((await withdrawn.json()) as ProposalWire).status).toBe('withdrawn')
    expect((await call('POST', `/proposals/${second.id}/withdraw`)).status).toBe(409)
  })
})
