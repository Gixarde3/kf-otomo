import { http, HttpResponse } from 'msw'
import { beforeEach, describe, expect, it } from 'vitest'

import { resetClient } from '@/api/client'
import { describeFailure } from '@/api/messages'
import {
  browseRecordings,
  getCurationStatus,
  getRecordingKeys,
  previewIssues,
  previewRule,
} from '@/api/patch'
import type { WireRule } from '@/curation/rule'
import { server } from '@/mocks/server'

/**
 * The Patch staff client. The fixture bodies are the shapes services/patch writes
 * (internal/curation and internal/api/curation.go); the cases that matter are the ones
 * that decide what the page can trust: the status states, the preview's validation
 * faults in `details.fields`, and a refused preview that is not a validation fault.
 */

const RULE: WireRule = {
  name: 'highlights',
  enabled: true,
  window: '1d',
  refresh: '3h',
  limit: 3,
  filters: [{ tag: { equals: 'featured' } }],
  order: { meta: 'score', direction: 'desc' },
}

beforeEach(() => {
  resetClient()
})

describe('getCurationStatus', () => {
  it('reads the rules with their state, computation and size', async () => {
    const status = await getCurationStatus()
    expect(status).toMatchObject({ loaded: true, version: 3, loadError: null })
    expect(status.rules).toHaveLength(2)
    expect(status.rules[0]).toMatchObject({
      name: 'highlights',
      enabled: true,
      state: 'serving',
      computedAt: '2026-11-04T07:30:00Z',
      size: 3,
      nextRefreshAt: '2026-11-04T10:30:00Z',
      errors: [],
    })
    expect(status.rules[0].rule.order).toEqual({ meta: 'score', direction: 'desc' })
    // A rule that never ran has explicit nulls, not zeros.
    expect(status.rules[1]).toMatchObject({
      state: 'disabled',
      computedAt: null,
      size: null,
      nextRefreshAt: null,
    })
    expect(status.rules[1].rule.order).toBeUndefined()
  })

  it('reads a load error and an errored rule with its field paths', async () => {
    server.use(
      http.get('/api/admin/patch/curation', () =>
        HttpResponse.json({
          loaded: true,
          version: 4,
          load_error: 'curated: patch.curation version 5 hashes to x',
          rules: [
            {
              name: 'broken',
              enabled: true,
              state: 'error',
              rule: { name: 'broken', enabled: true, window: 'x', refresh: '1h', limit: 1 },
              errors: [{ path: 'lists[0].window', message: 'must be a whole number and one unit' }],
              computed_at: null,
              size: null,
              next_refresh_at: null,
            },
          ],
        }),
      ),
    )
    const status = await getCurationStatus()
    expect(status.loadError).toContain('version 5')
    expect(status.rules[0].state).toBe('error')
    expect(status.rules[0].errors).toEqual([
      { path: 'lists[0].window', message: 'must be a whole number and one unit' },
    ])
    // A rule echoed without filters still has a list to iterate.
    expect(status.rules[0].rule.filters).toEqual([])
  })

  it('treats a state it does not know as an error rather than as healthy', async () => {
    server.use(
      http.get('/api/admin/patch/curation', () =>
        HttpResponse.json({
          loaded: true,
          version: 1,
          load_error: null,
          rules: [{ name: 'x', enabled: true, state: 'novel', rule: {}, errors: [] }],
        }),
      ),
    )
    expect((await getCurationStatus()).rules[0].state).toBe('error')
  })

  it('reads an empty answer before the first load', async () => {
    server.use(
      http.get('/api/admin/patch/curation', () =>
        HttpResponse.json({ loaded: false, version: 0, load_error: null, rules: [] }),
      ),
    )
    expect(await getCurationStatus()).toEqual({
      loaded: false,
      version: 0,
      loadError: null,
      rules: [],
    })
  })
})

describe('previewRule', () => {
  it('posts the rule and reads the ordered recordings with tags and a meta excerpt', async () => {
    let sent: unknown = null
    server.use(
      http.post('/api/admin/patch/curation/preview', async ({ request }) => {
        sent = await request.json()
        return HttpResponse.json({
          count: 1,
          recordings: [
            {
              recording_id: 'rec-1',
              created_at: '2026-11-04T09:00:00Z',
              tags: ['featured'],
              meta: { score: 930, mode: 'a', ranked: true, nested: { x: 1 } },
            },
          ],
        })
      }),
    )
    const rows = await previewRule(RULE)
    expect(sent).toEqual(RULE)
    expect(rows).toEqual([
      {
        recordingId: 'rec-1',
        createdAt: '2026-11-04T09:00:00Z',
        tags: ['featured'],
        // An object is not an excerpt value; the client drops what it cannot show.
        meta: { score: 930, mode: 'a', ranked: true },
      },
    ])
  })

  it('previews against the fixture evaluator: filters hold, order is numeric, ties are newest first', async () => {
    const rows = await previewRule(RULE)
    // Fixture recordings tagged featured inside one day: 0001 (930), 0004 (655), 0002 (410);
    // 0007 is featured too but its score is a string, so it is outside the limit-3 head.
    expect(rows.map((r) => r.recordingId)).toEqual(['rec-0001', 'rec-0004', 'rec-0002'])
    expect(rows[0].meta.score).toBe(930)
  })

  it('exposes the per-field faults of a refused rule', async () => {
    let caught: unknown
    try {
      await previewRule({ ...RULE, name: 'Bad Name' })
    } catch (error) {
      caught = error
    }
    const issues = previewIssues(caught)
    expect(issues).toEqual([{ path: 'name', message: expect.stringContaining('must match') }])
  })

  it('does not call another refusal a field fault', async () => {
    server.use(
      http.post('/api/admin/patch/curation/preview', () =>
        HttpResponse.json(
          {
            error: {
              code: 'rule_too_expensive',
              message: 'the rule took too long to evaluate',
              request_id: 'req_1',
            },
          },
          { status: 422 },
        ),
      ),
    )
    let caught: unknown
    try {
      await previewRule(RULE)
    } catch (error) {
      caught = error
    }
    expect(previewIssues(caught)).toBeNull()
    expect(describeFailure(caught).summary).toContain('takes too long')
  })

  it('treats a viewer-level refusal as forbidden', async () => {
    server.use(
      http.post('/api/admin/patch/curation/preview', () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'no', request_id: 'r' } },
          { status: 403 },
        ),
      ),
    )
    await expect(previewRule(RULE)).rejects.toMatchObject({ code: 'insufficient_role' })
  })
})

describe('browseRecordings', () => {
  it('lists the newest recordings, and passes tag and limit', async () => {
    const seen: string[] = []
    server.events.on('request:start', ({ request }) => seen.push(new URL(request.url).search))
    const rows = await browseRecordings({ tag: 'mode:a', limit: 2 })
    server.events.removeAllListeners()
    expect(seen).toContain('?tag=mode%3Aa&limit=2')
    expect(rows.map((r) => r.recordingId)).toEqual(['rec-0001', 'rec-0003'])
    expect(rows[1].meta).toEqual({ mode: 'a', players: 8, ranked: true, score: 720 })
  })

  it('reads an empty page', async () => {
    expect(await browseRecordings({ tag: 'never-used' })).toEqual([])
  })
})

describe('getRecordingKeys', () => {
  it('reads tag prefixes, tags and meta keys with the types seen', async () => {
    const keys = await getRecordingKeys(500)
    expect(keys.sampled).toBe(8)
    expect(keys.tagPrefixes).toEqual([
      { value: 'mode:', count: 5 },
      { value: 'region:', count: 3 },
    ])
    expect(keys.tags[0]).toEqual({ value: 'featured', count: 4 })
    expect(keys.metaKeys.find((k) => k.value === 'score')).toEqual({
      value: 'score',
      count: 6,
      types: ['number', 'string'],
    })
  })

  it('refuses a sample size the service refuses', async () => {
    await expect(getRecordingKeys(5000)).rejects.toMatchObject({ code: 'validation_failed' })
  })
})
