import { describe, expect, it } from 'vitest'

import type { NamespaceSummary, PackSummary, Release, ReleaseManifest } from '@/api/config'
import {
  buildDraftManifests,
  buildPublishBody,
  defaultVersionSelection,
  headVersionSelection,
  newerSaved,
  gateMinimum,
  manifestHasChanges,
  manifestsHaveChanges,
  releaseRemovals,
} from '@/config/releaseCompose'
import { diffManifests } from '@/config/releaseDiff'

/**
 * The composer's pure state: the default selection, the two draft manifests and
 * the "is there anything to publish" question. Each case is a literal so the test
 * says which namespace moved, not how a release got that way.
 */

function namespace(name: string, audience: string, latestVersion = 1): NamespaceSummary {
  return {
    name,
    audience,
    description: '',
    latestVersion,
    draft: { revision: 1, updatedAt: '2026-09-20T00:00:00Z', hasUnpublishedChanges: false },
  }
}

function manifest(overrides: Partial<ReleaseManifest> = {}): ReleaseManifest {
  return {
    format: 1,
    channel: 'dev',
    releaseId: 1,
    createdAt: '2026-09-20T00:00:00Z',
    minClientVersion: '1.0.0',
    config: {},
    packs: [],
    ...overrides,
  }
}

function release(client: ReleaseManifest, server: ReleaseManifest | null): Release {
  return {
    releaseId: 1,
    channel: 'dev',
    manifestSha256: 'ff'.repeat(32),
    serverManifestSha256: server === null ? null : 'ee'.repeat(32),
    minClientVersion: '1.0.0',
    message: '',
    createdBy: 'admin@example.com',
    createdAt: '2026-09-20T00:00:00Z',
    manifest: client,
    serverManifest: server,
  }
}

function pack(sha256: string, name = 'content.pak'): PackSummary {
  return {
    packId: sha256,
    name,
    sha256,
    size: 5,
    uploadedBy: 'admin@example.com',
    uploadedAt: '2026-09-20T00:00:00Z',
  }
}

describe('defaultVersionSelection', () => {
  it('takes every namespace, client and server, at its latest version', () => {
    const selection = defaultVersionSelection(
      [namespace('client.a', 'client'), namespace('server.x', 'server')],
      { 'client.a': [3, 2], 'server.x': [7, 6] },
    )
    expect(selection).toEqual({ 'client.a': 3, 'server.x': 7 })
  })

  it('selects null for a namespace with no versions', () => {
    const selection = defaultVersionSelection(
      [namespace('client.a', 'client'), namespace('empty.ns', 'client')],
      { 'client.a': [1] },
    )
    expect(selection).toEqual({ 'client.a': 1, 'empty.ns': null })
  })
})

describe('headVersionSelection', () => {
  const ns = [
    namespace('client.a', 'client'),
    namespace('client.b', 'client'),
    namespace('server.x', 'server'),
  ]
  const versions = { 'client.a': [3, 2, 1], 'client.b': [1], 'server.x': [7, 6] }

  it('starts from exactly what the head ships, so a saved but unreleased version does not ride along', () => {
    const head = release(
      manifest({ config: { 'client.a': { version: 2, sha256: 'a'.repeat(64), size: 1 } } }),
      manifest({ config: { 'server.x': { version: 6, sha256: 'b'.repeat(64), size: 1 } } }),
    )
    expect(headVersionSelection(head, ns, versions)).toEqual({
      'client.a': 2,
      'client.b': null,
      'server.x': 6,
    })
  })

  it('falls back to the newest versions for a channel with no release yet', () => {
    expect(headVersionSelection(null, ns, versions)).toEqual({
      'client.a': 3,
      'client.b': 1,
      'server.x': 7,
    })
  })

  it('names a newer saved version, and nothing when the selection is the newest', () => {
    expect(newerSaved(2, [3, 2, 1])).toBe(3)
    expect(newerSaved(null, [1])).toBe(1)
    expect(newerSaved(3, [3, 2])).toBeNull()
    expect(newerSaved(null, [])).toBeNull()
  })
})

describe('buildDraftManifests', () => {
  const namespaces = [namespace('client.a', 'client'), namespace('server.x', 'server')]
  const head = release(
    manifest({
      config: { 'client.a': { version: 3, sha256: 'c3', size: 10 } },
      packs: [{ name: 'content.pak', sha256: 'p1', size: 5 }],
    }),
    manifest({ config: { 'server.x': { version: 7, sha256: 's7', size: 20 } } }),
  )

  it('splits namespaces by audience and puts the packs only in the client manifest', () => {
    const drafts = buildDraftManifests(
      'dev',
      head,
      {
        versions: { 'client.a': 3, 'server.x': 7 },
        packShas: ['p1'],
        minClientVersion: '1.0.0',
      },
      [pack('p1')],
      namespaces,
    )

    expect(Object.keys(drafts.client.config)).toEqual(['client.a'])
    expect(Object.keys(drafts.server.config)).toEqual(['server.x'])
    expect(drafts.client.packs).toEqual([{ name: 'content.pak', sha256: 'p1', size: 5 }])
    expect(drafts.server.packs).toEqual([])
  })

  it('keeps the head hash for an unchanged version on either side', () => {
    const drafts = buildDraftManifests(
      'dev',
      head,
      {
        versions: { 'client.a': 3, 'server.x': 7 },
        packShas: [],
        minClientVersion: '1.0.0',
      },
      [],
      namespaces,
    )

    expect(drafts.client.config['client.a']).toEqual({ version: 3, sha256: 'c3', size: 10 })
    expect(drafts.server.config['server.x']).toEqual({ version: 7, sha256: 's7', size: 20 })
  })

  it('uses a placeholder hash for a moved version, and treats a null server head as empty', () => {
    const moved = buildDraftManifests(
      'dev',
      head,
      {
        versions: { 'server.x': 8 },
        packShas: [],
        minClientVersion: '1.0.0',
      },
      [],
      namespaces,
    )
    expect(moved.server.config['server.x']).toEqual({ version: 8, sha256: '', size: 0 })

    const noServerHead = buildDraftManifests(
      'dev',
      release(manifest(), null),
      { versions: { 'server.x': 7 }, packShas: [], minClientVersion: '1.0.0' },
      [],
      namespaces,
    )
    expect(noServerHead.server.config['server.x']).toEqual({ version: 7, sha256: '', size: 0 })
  })
})

describe('change detection', () => {
  it('sees a server-only change even when the client manifest is untouched', () => {
    const namespaces = [namespace('client.a', 'client'), namespace('server.x', 'server')]
    const head = release(
      manifest({ config: { 'client.a': { version: 1, sha256: 'c1', size: 1 } } }),
      manifest({ config: { 'server.x': { version: 7, sha256: 's7', size: 20 } } }),
    )
    const drafts = buildDraftManifests(
      'dev',
      head,
      {
        versions: { 'client.a': 1, 'server.x': 8 },
        packShas: [],
        minClientVersion: '1.0.0',
      },
      [],
      namespaces,
    )

    const clientDiff = diffManifests(head.manifest, drafts.client)
    const serverDiff = diffManifests(head.serverManifest, drafts.server)

    expect(manifestHasChanges(clientDiff)).toBe(false)
    expect(manifestsHaveChanges(clientDiff, serverDiff)).toBe(true)
  })
})

describe('releaseRemovals and buildPublishBody', () => {
  const gate = { latest_version: '1.3.0', min_version: { default: '1.2.0' } }
  const packed = (): Release => ({
    ...release(
      manifest({ packs: [{ name: 'levels.pck', sha256: 'aa'.repeat(32), size: 1 }] }),
      null,
    ),
    clientUpdate: gate,
  })

  it('reports every pack removed only when the release carries none at all', () => {
    expect(releaseRemovals(packed(), [], true)).toEqual({ allPacks: 1, clientUpdate: false })
    expect(releaseRemovals(packed(), ['bb'.repeat(32)], true).allPacks).toBe(0)
    expect(releaseRemovals(release(manifest(), null), [], true).allPacks).toBe(0)
  })

  it('reports the gate removed when it is unticked, and only when the head has one', () => {
    expect(releaseRemovals(packed(), ['aa'.repeat(32)], false).clientUpdate).toBe(true)
    expect(releaseRemovals(release(manifest(), null), [], false).clientUpdate).toBe(false)
  })

  it('carries the gate and its minimum, and confirms nothing that removes nothing', () => {
    const body = buildPublishBody({
      head: packed(),
      versions: [],
      packShas: ['aa'.repeat(32)],
      minClientVersion: '9.9.9',
      message: ' notes ',
      keepGate: true,
      confirmRemovals: true,
    })
    expect(body.client_update).toEqual(gate)
    expect(body.min_client_version).toBe('1.2.0')
    expect(body.message).toBe('notes')
    expect(body.confirm_removals).toBeUndefined()
    expect(gateMinimum(gate)).toBe('1.2.0')
    expect(gateMinimum(null)).toBe('')
  })

  it('sends the confirmation with a removal, and null for a dropped gate', () => {
    const body = buildPublishBody({
      head: packed(),
      versions: [],
      packShas: [],
      minClientVersion: '1.0.0',
      message: 'drop',
      keepGate: false,
      confirmRemovals: true,
    })
    expect(body.client_update).toBeNull()
    expect(body.min_client_version).toBe('1.0.0')
    expect(body.confirm_removals).toBe(true)
  })
})
