import { http, HttpResponse } from 'msw'
import { beforeEach, describe, expect, it } from 'vitest'

import { resetClient } from '@/api/client'
import { ApiError } from '@/api/errors'
import { describeFailure } from '@/api/messages'
import { getPlayer, getTimeline, listPlayers, playerTag } from '@/api/players'
import { server } from '@/mocks/server'

/**
 * The Session staff client against the fixture API, whose bodies are the shapes
 * `internal/api/admin.go` and `timeline.go` write (see src/mocks/playersEconomy.ts).
 */

const MIKA = '0a7e0000-0000-4000-8000-000000000001'

beforeEach(() => resetClient())

describe('listPlayers', () => {
  it('reads a page: rows, status, party and the cursor', async () => {
    const page = await listPlayers({ limit: 5 })
    expect(page.items).toHaveLength(5)
    expect(page.nextCursor).not.toBeNull()
    const first = page.items[0]
    expect(first.id).toMatch(/^[0-9a-f-]{36}$/)
    expect(first.displayName).not.toBe('')
    expect(typeof first.discriminator).toBe('number')
  })

  it('sends q, status, cursor and limit as the API names them', async () => {
    let seen = ''
    server.use(
      http.get('/api/admin/session/players', ({ request }) => {
        seen = new URL(request.url).search
        return HttpResponse.json({ items: [], next_cursor: null })
      }),
    )
    await listPlayers({ q: 'Mika#0042', status: 'online', cursor: 'abc', limit: 25 })
    const params = new URLSearchParams(seen)
    expect(params.get('q')).toBe('Mika#0042')
    expect(params.get('status')).toBe('online')
    expect(params.get('cursor')).toBe('abc')
    expect(params.get('limit')).toBe('25')
  })

  it('omits empty parameters', async () => {
    let seen = 'unset'
    server.use(
      http.get('/api/admin/session/players', ({ request }) => {
        seen = new URL(request.url).search
        return HttpResponse.json({ items: [], next_cursor: null })
      }),
    )
    await listPlayers({ q: '', status: '', cursor: null })
    expect(seen).toBe('')
  })

  it('follows a search by name prefix and by Name#tag', async () => {
    expect((await listPlayers({ q: 'mik' })).items.map((p) => playerTag(p))).toEqual(['Mika#0042'])
    expect((await listPlayers({ q: 'Mika#42' })).items).toHaveLength(1)
    expect((await listPlayers({ q: 'Mika#43' })).items).toHaveLength(0)
  })

  it('carries a null last_seen_at and party_id as null', async () => {
    const ren = (await listPlayers({ q: 'Ren' })).items[0]
    expect(ren.lastSeenAt).toBeNull()
    expect(ren.partyId).toBeNull()
    expect(ren.status).toBe('offline')
  })

  it('is an ApiError, not undefined rows, when the answer is not a page', async () => {
    server.use(http.get('/api/admin/session/players', () => HttpResponse.json({ nope: true })))
    await expect(listPlayers()).rejects.toMatchObject({ code: 'internal' })
  })

  it('maps a 400 and a 403 onto their codes', async () => {
    await expect(listPlayers({ limit: 500 })).rejects.toMatchObject({
      status: 400,
      code: 'validation_failed',
    })
    server.use(
      http.get('/api/admin/session/players', () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'no', request_id: 'req_1' } },
          { status: 403 },
        ),
      ),
    )
    const error = await listPlayers().catch((e: unknown) => e)
    expect(error).toBeInstanceOf(ApiError)
    expect(describeFailure(error)).toMatchObject({ forbidden: true, reference: 'req_1' })
  })
})

describe('getPlayer', () => {
  it('reads the detail and its party', async () => {
    const player = await getPlayer(MIKA)
    expect(playerTag(player)).toBe('Mika#0042')
    expect(player.status).toBe('in_game')
    expect(player.sessionStartedAt).toBeNull()
    expect(player.createdAt).toMatch(/^2026-09-/)
    expect(player.nameChangedAt).toBe('2026-10-02T09:30:00Z')
    expect(player.ext).toEqual({ level: 12, title: 'Tail Wagger' })
    expect(player.party?.members.map((m) => m.displayName)).toEqual(['Mika', 'Tobias'])
  })

  it('reads linked accounts: a list, an empty list for none, null when Session sent none', async () => {
    const mika = await getPlayer(MIKA)
    expect(mika.linkedAccounts?.map((a) => a.method)).toEqual(['device', 'steam'])
    expect(mika.linkedAccounts?.[0].displayHint).toBeNull()
    expect(mika.linkedAccounts?.[1]).toEqual({
      method: 'steam',
      linkedAt: '2026-11-17T09:31:40Z',
      lastLoginAt: null,
      displayHint: '76561197960287930',
    })
    const sol = await getPlayer('0a7e0000-0000-4000-8000-000000000003')
    expect(sol.linkedAccounts).toEqual([])
    const ren = await getPlayer('0a7e0000-0000-4000-8000-000000000002')
    expect(ren.linkedAccounts).toBeNull()
  })

  it('reads a player in no party as party: null', async () => {
    const ren = await getPlayer('0a7e0000-0000-4000-8000-000000000002')
    expect(ren.party).toBeNull()
    expect(ren.lastSeenAt).toBeNull()
    expect(ren.nameChangedAt).toBeNull()
    expect(ren.ext).toEqual({})
  })

  it('maps player_not_found and says so in words', async () => {
    const error = await getPlayer('0a7e0000-0000-4000-8000-0000000000ff').catch((e: unknown) => e)
    expect(error).toMatchObject({ status: 404, code: 'player_not_found' })
    expect(describeFailure(error).summary).toBe('There is no player with that id.')
  })

  it('maps a malformed id to validation_failed', async () => {
    await expect(getPlayer('not-a-uuid')).rejects.toMatchObject({ code: 'validation_failed' })
  })

  it('pads the discriminator to four digits', () => {
    expect(playerTag({ displayName: 'Sol', discriminator: 7 })).toBe('Sol#0007')
  })
})

describe('getTimeline', () => {
  it('reads events newest first with the fields Session fills', async () => {
    const page = await getTimeline(MIKA)
    expect(page.events[0].kind).toBe('match_started')
    expect(page.events[0].detail).toEqual({
      partyId: 'pty-01',
      matchId: 'm-7f31',
      status: '',
      reason: '',
    })
    expect(page.nextCursor).toBeNull()
  })

  it('reads an unknown player as an empty timeline, as Session does', async () => {
    const page = await getTimeline('0a7e0000-0000-4000-8000-0000000000ee')
    expect(page.events).toEqual([])
  })

  it('rejects a body with no events array', async () => {
    server.use(
      http.get('/api/admin/session/players/:id/timeline', () => HttpResponse.json({ events: 3 })),
    )
    await expect(getTimeline(MIKA)).rejects.toMatchObject({ code: 'internal' })
  })
})
