import { describe, expect, it, vi } from 'vitest'

import { getReleaseSuggestion } from '@/api/config'
import {
  audienceSentence,
  changeCounts,
  channelLabel,
  releaseNotesText,
  reviewLines,
  undoSentence,
  useSuggestedField,
} from '@/config/releaseSuggest'
import { mockSuggestion, type MockSuggestInput } from '@/mocks/releaseSuggest'

describe('useSuggestedField', () => {
  it('fills an empty field and marks it suggested', () => {
    const f = useSuggestedField()
    f.apply('Update a')
    expect(f.value.value).toBe('Update a')
    expect(f.isSuggested.value).toBe(true)
    expect(f.isEdited.value).toBe(false)
  })

  it('follows later suggestions until the person edits, then stops', () => {
    const f = useSuggestedField()
    f.apply('one')
    f.apply('two')
    expect(f.value.value).toBe('two')

    f.value.value = 'mine'
    expect(f.isEdited.value).toBe(true)
    f.apply('three')
    expect(f.value.value).toBe('mine')
    expect(f.suggestion.value).toBe('three')

    f.reset()
    expect(f.value.value).toBe('three')
    expect(f.isSuggested.value).toBe(true)
  })

  it('does not call an empty suggestion a suggestion', () => {
    const f = useSuggestedField()
    f.apply('')
    expect(f.isSuggested.value).toBe(false)
    expect(f.isEdited.value).toBe(false)
  })
})

describe('plain-language copy', () => {
  it('names each channel the way staff say it, and passes an unknown one through', () => {
    expect(channelLabel('dev')).toBe('Test (dev)')
    expect(channelLabel('staging')).toBe('Pre-release (staging)')
    expect(channelLabel('live')).toBe('Live (real players)')
    expect(channelLabel('qa')).toBe('qa')
  })

  it('says who is affected, and only live reaches players', () => {
    expect(audienceSentence('dev')).toContain('Real players are not affected')
    expect(audienceSentence('staging')).toContain('Real players are not affected')
    expect(audienceSentence('live')).toContain('Real players get this')
  })

  it('tells a non-admin who can undo, instead of showing a dead button', () => {
    expect(undoSentence('live', true)).toContain('You can undo')
    expect(undoSentence('live', false)).toContain('administrator')
  })

  it('describes counts without jargon', () => {
    const base = {
      namespace: 'a',
      audience: 'client',
      fromVersion: 1,
      toVersion: 2,
      paths: [],
    }
    expect(changeCounts({ ...base, status: 'changed', added: 2, removed: 0, changed: 1 })).toBe(
      '2 added, 1 value changed',
    )
    expect(changeCounts({ ...base, status: 'changed', added: 0, removed: 3, changed: 0 })).toBe(
      '3 removed',
    )
    expect(changeCounts({ ...base, status: 'changed', added: 0, removed: 0, changed: 0 })).toBe(
      'new version',
    )
    expect(changeCounts({ ...base, status: 'added', added: 0, removed: 0, changed: 0 })).toBe(
      'newly included',
    )
  })

  it('lists changes and packs for the review step, and nothing without a suggestion', () => {
    expect(reviewLines(null)).toEqual([])
    const lines = reviewLines({
      channel: 'dev',
      baseReleaseId: 1,
      nextVersion: '1.0.0',
      title: '',
      body: '',
      message: '',
      changes: [
        {
          namespace: 'loot',
          audience: 'client',
          status: 'removed',
          fromVersion: 1,
          toVersion: 0,
          added: 0,
          removed: 0,
          changed: 0,
          paths: [],
        },
      ],
      packsAdded: ['spring.pack'],
      packsRemoved: [],
      warnings: [],
    })
    expect(lines).toEqual(['loot: no longer included', 'Content packs added: spring.pack'])
  })

  it('builds release notes for pasting', () => {
    const text = releaseNotesText({
      channel: 'live',
      releaseId: 9,
      message: '  Fix the shop  ',
      minClientVersion: '1.4.0',
      publishedBy: 'ana@example.com',
      at: '2026-11-07T10:00:00Z',
    })
    expect(text.split('\n')).toEqual([
      'Release 9 on Live (real players)',
      '',
      'Fix the shop',
      '',
      'Oldest allowed game version: 1.4.0',
      'Published by: ana@example.com',
      'Published at: 2026-11-07T10:00:00Z',
    ])
  })
})

function input(over: Partial<MockSuggestInput> = {}): MockSuggestInput {
  return {
    channel: 'dev',
    headId: 3,
    headMinClient: '1.1.0',
    headVersions: { 'balance.weapons': 1 },
    headPacks: [],
    allPacks: [],
    namespaces: [
      {
        name: 'balance.weapons',
        audience: 'client',
        versions: [
          { version: 1, document: { damage: 5, secretToken: 'KEEP-OUT' } },
          { version: 2, document: { damage: 6, secretToken: 'CHANGED', extra: true } },
        ],
      },
    ],
    versions: '',
    packs: null,
    minClient: '',
    ...over,
  }
}

describe('the sandbox suggestion', () => {
  it('summarises the diff with counts and paths but never values', () => {
    const out = mockSuggestion(input())
    expect(out.suggested_title).toBe('Update balance.weapons (+1, 2 changed)')
    expect(out.changes[0]).toMatchObject({ added: 1, changed: 2, removed: 0 })
    expect(JSON.stringify(out)).not.toContain('KEEP-OUT')
    expect(JSON.stringify(out)).not.toContain('CHANGED')
    expect(out.next_version).toBe('1.1.0')
  })

  it('warns when nothing changes, and honours a pinned version', () => {
    const out = mockSuggestion(input({ versions: 'balance.weapons:1' }))
    expect(out.changes).toEqual([])
    expect(out.suggested_title).toBe('Republish current settings')
    expect(out.warnings[0]).toContain('Nothing would change')
  })

  it('warns when the minimum client version is lowered', () => {
    const out = mockSuggestion(input({ minClient: '1.0.0' }))
    expect(out.next_version).toBe('1.0.0')
    expect(out.warnings.join(' ')).toContain('Lowers the oldest allowed game version')
  })

  it('names added and removed packs', () => {
    const out = mockSuggestion(
      input({
        versions: 'balance.weapons:1',
        headPacks: [{ name: 'old.pack', sha256: 'a'.repeat(64) }],
        allPacks: [
          { name: 'old.pack', sha256: 'a'.repeat(64) },
          { name: 'new.pack', sha256: 'b'.repeat(64) },
        ],
        packs: 'b'.repeat(64),
      }),
    )
    expect(out.packs_added).toEqual(['new.pack'])
    expect(out.packs_removed).toEqual(['old.pack'])
    expect(out.suggested_title).toBe('Update 2 packs')
  })

  it('keeps the title within 72 characters however many namespaces change', () => {
    const many = Array.from({ length: 40 }, (_, i) => ({
      name: `namespace_${i}`,
      audience: 'client',
      versions: [
        { version: 1, document: { a: 1 } },
        { version: 2, document: { a: 2 } },
      ],
    }))
    const out = mockSuggestion(
      input({
        namespaces: many,
        headVersions: Object.fromEntries(many.map((n) => [n.name, 1])),
      }),
    )
    expect([...out.suggested_title].length).toBeLessThanOrEqual(72)
    expect(out.suggested_title).toContain('more')
    expect([...out.suggested_message].length).toBeLessThanOrEqual(500)
  })
})

describe('getReleaseSuggestion', () => {
  it('sends the channel and the form selection as the query and reads the contract', async () => {
    const seen: string[] = []

    vi.stubGlobal('fetch', async (url: RequestInfo | URL) => {
      seen.push(String(url))
      return new Response(
        JSON.stringify({
          channel: 'live',
          base_release_id: 7,
          next_version: '1.4.0',
          suggested_title: 'T',
          suggested_body: 'B',
          suggested_message: 'T\n\nB',
          changes: [
            {
              namespace: 'a',
              audience: 'client',
              status: 'changed',
              from_version: 1,
              to_version: 2,
              added: 1,
              removed: 0,
              changed: 2,
              paths: ['x.y'],
            },
          ],
          packs_added: [],
          packs_removed: ['p'],
          warnings: ['w'],
        }),
        { status: 200, headers: { 'content-type': 'application/json' } },
      )
    })
    try {
      const got = await getReleaseSuggestion('live', {
        versions: { a: 2, b: null },
        packShas: ['aa', 'bb'],
        minClientVersion: '1.4.0',
      })
      expect(seen[0]).toContain('/releases/suggest?')
      const query = new URL(seen[0], 'http://x').searchParams
      expect(query.get('channel')).toBe('live')
      expect(query.get('versions')).toBe('a:2,b:none')
      expect(query.get('packs')).toBe('aa,bb')
      expect(query.get('min_client_version')).toBe('1.4.0')
      expect(got).toMatchObject({
        baseReleaseId: 7,
        nextVersion: '1.4.0',
        title: 'T',
        message: 'T\n\nB',
        packsRemoved: ['p'],
        warnings: ['w'],
      })
      expect(got.changes[0]).toMatchObject({ namespace: 'a', changed: 2, paths: ['x.y'] })
    } finally {
      vi.unstubAllGlobals()
    }
  })
})
