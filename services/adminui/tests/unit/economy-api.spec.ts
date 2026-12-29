import { http, HttpResponse } from 'msw'
import { beforeEach, describe, expect, it } from 'vitest'

import { resetClient } from '@/api/client'
import {
  getEconomyPlayer,
  getEntitlements,
  getLedger,
  getReconciliation,
  grantBody,
  grantProblems,
  grantReward,
  listRewardClasses,
  newIdempotencyKey,
} from '@/api/economy'
import { describeFailure } from '@/api/messages'
import { resetPlayersEconomyMock, setReconciliationHealthy } from '@/mocks/playersEconomy'
import { server } from '@/mocks/server'

/**
 * The Economy staff client. The fixture bodies are the shapes `internal/api/admin.go`
 * writes; the cases that matter most are the ones Go makes surprising: a nil slice is
 * `null`, and a system account's reconciliation `player_id` is an explicit `null`.
 */

const MIKA = '0a7e0000-0000-4000-8000-000000000001'
const REN = '0a7e0000-0000-4000-8000-000000000002'

beforeEach(() => {
  resetClient()
  resetPlayersEconomyMock()
})

describe('getEconomyPlayer', () => {
  it('reads wallet, inventory with attrs, and tracks', async () => {
    const player = await getEconomyPlayer(MIKA)
    expect(player.balances).toEqual([
      { currency: 'coins', balance: 4200 },
      { currency: 'gems', balance: 35 },
    ])
    const sampleItem = player.items.find((item) => item.item === 'sample_a')
    expect(sampleItem?.attrs).toEqual({ grade: 7 })
    expect(sampleItem?.stackable).toBe(false)
    const box = player.items.find((item) => item.item === 'box_daily')
    expect(box?.attrs).toEqual({ uses: 3, ready_at: '2026-11-05T00:00:00Z' })
    // What an item holds is kept whole, including a name the instance no longer declares.
    expect(player.items.find((item) => item.item === 'sample_b')?.attrs).toEqual({
      grade: 12,
      retired_stat: 2,
    })
    expect(player.items.find((item) => item.item === 'token_fragment')?.qty).toBe(240)
    // A plain row has no ref, whether the server sent an empty one or none at all.
    expect(player.items.find((item) => item.item === 'token_fragment')?.uniqueRef).toBe('')
    expect(sampleItem?.uniqueRef).toBe('')
    // Copies of one instanced item are separate rows, told apart by their ref, each with its own attrs.
    const copies = player.items.filter((item) => item.item === 'sample_copy')
    expect(copies.map((copy) => [copy.uniqueRef, copy.attrs])).toEqual([
      ['9aa0t3m1x7pw', { grade: 9 }],
      ['k3f9a2c17d0q', { grade: 3 }],
    ])

    const weekly = player.tracks.find((track) => track.id === 'weekly_wins')
    expect(weekly?.steps.map((step) => [step.claimed, step.claimable, step.reached])).toEqual([
      [true, false, true],
      [false, true, true],
      [false, false, false],
    ])
    expect(weekly?.steps[0].class).toBe('weekly_bronze')
  })

  it('reads the declared item attributes: name, type, and bounds only when declared', async () => {
    const player = await getEconomyPlayer(MIKA)
    expect(player.itemAttrs).toEqual([
      { name: 'grade', type: 'integer', min: 0, max: 50, description: 'Raised by upgrades.' },
      { name: 'ready_at', type: 'timestamp', min: null, max: null, description: '' },
      { name: 'uses', type: 'integer', min: 0, max: null, description: '' },
    ])
  })

  it('reads an answer with no item_attrs (an older service) as nothing declared', async () => {
    server.use(
      http.get('/api/admin/economy/players/:id', () =>
        HttpResponse.json({ player_id: REN, balances: [], items: [], tracks: [] }),
      ),
    )
    expect((await getEconomyPlayer(REN)).itemAttrs).toEqual([])
  })

  it('reads null lists as empty, because a nil Go slice marshals as null', async () => {
    server.use(
      http.get('/api/admin/economy/players/:id', () =>
        HttpResponse.json({ player_id: REN, balances: [], items: null, tracks: null }),
      ),
    )
    const player = await getEconomyPlayer(REN)
    expect(player.items).toEqual([])
    expect(player.tracks).toEqual([])
  })

  it('rejects a list that is neither an array nor null', async () => {
    server.use(
      http.get('/api/admin/economy/players/:id', () =>
        HttpResponse.json({ player_id: REN, balances: 'lots', items: [], tracks: [] }),
      ),
    )
    await expect(getEconomyPlayer(REN)).rejects.toMatchObject({ code: 'internal' })
  })

  it('maps invalid_path for a malformed id', async () => {
    await expect(getEconomyPlayer('nope')).rejects.toMatchObject({
      status: 400,
      code: 'invalid_path',
    })
  })
})

describe('getLedger', () => {
  it('reads the journal newest first, with a signed delta and an optional ref', async () => {
    const rows = await getLedger(MIKA)
    expect(rows[0]).toMatchObject({ currency: 'coins', delta: -800, ref: 'offer:arc_rifle_skin' })
    expect(rows[1].ref).toBe('')
    expect(rows.every((row) => row.ownerKind === 'player')).toBe(true)
    const times = rows.map((row) => Date.parse(row.createdAt))
    expect(times).toEqual([...times].sort((a, b) => b - a))
  })

  it('asks for a limit, which is all the route takes', async () => {
    let seen = ''
    server.use(
      http.get('/api/admin/economy/players/:id/ledger', ({ request }) => {
        seen = new URL(request.url).search
        return HttpResponse.json({ player_id: MIKA, entries: [] })
      }),
    )
    await getLedger(MIKA, 300)
    expect(seen).toBe('?limit=300')
  })

  it('maps the limit refusal', async () => {
    await expect(getLedger(MIKA, 5000)).rejects.toMatchObject({
      status: 400,
      code: 'invalid_request',
    })
  })
})

describe('getReconciliation', () => {
  it('reads the snake_case keys Imbalance is marshalled with', async () => {
    const report = await getReconciliation()
    expect(report.count).toBe(2)
    expect(report.imbalances[0]).toEqual({
      accountId: 'b3c1f0a2-5d4e-4a7b-9c10-2f6e8d7a1b01',
      playerId: '0a7e0000-0000-4000-8000-000000000001',
      ownerKind: 'player',
      currency: 'coins',
      cached: 1200,
      entries: 1150,
      reason: 'cached balance does not equal the sum of entries',
    })
  })

  it('reads a null player_id as a system account', async () => {
    server.use(
      http.get('/api/admin/economy/reconciliation', () =>
        HttpResponse.json({
          imbalances: [
            {
              account_id: 'a1a1a1a1-5d4e-4a7b-9c10-2f6e8d7a1b09',
              player_id: null,
              owner_kind: 'system:faucet',
              currency: 'coins',
              cached: 0,
              entries: -5,
              reason: 'r',
            },
          ],
          count: 1,
        }),
      ),
    )
    expect((await getReconciliation()).imbalances[0].playerId).toBeNull()
  })

  it('reads the healthy answer, imbalances: null, as an empty report', async () => {
    setReconciliationHealthy(true)
    expect(await getReconciliation()).toEqual({ imbalances: [], count: 0 })
  })
})

describe('the grant body', () => {
  const input = {
    playerId: MIKA,
    class: ' starter_pack ',
    reason: ' compensation for the outage ',
    idempotencyKey: 'admin-grant-1',
    ref: '',
  }

  it('names the class and carries no amount, and trims the free text', () => {
    const body = grantBody(input)
    expect(body).toEqual({
      player_id: MIKA,
      class: 'starter_pack',
      reason: 'compensation for the outage',
      idempotency_key: 'admin-grant-1',
    })
    expect(Object.keys(body)).not.toContain('amount')
    expect(JSON.stringify(body)).not.toMatch(/amount|qty|quantity|delta/)
  })

  it('includes a ref only when there is one', () => {
    expect(grantBody({ ...input, ref: ' ticket 4821 ' }).ref).toBe('ticket 4821')
    expect('ref' in grantBody({ ...input, ref: '   ' })).toBe(false)
  })

  it('refuses to build a body without a reason or a class', () => {
    expect(() => grantBody({ ...input, reason: '   ' })).toThrow(/reason/i)
    expect(() => grantBody({ ...input, class: '' })).toThrow(/class/i)
    expect(grantProblems({ class: '', reason: '' })).toEqual({
      class: expect.stringMatching(/class/i),
      reason: expect.stringMatching(/reason/i),
    })
    expect(grantProblems({ class: 'a', reason: 'b' })).toEqual({})
  })

  it('makes a different key each time', () => {
    const keys = new Set(Array.from({ length: 20 }, () => newIdempotencyKey()))
    expect(keys.size).toBe(20)
    for (const key of keys) expect(key).toMatch(/^admin-grant-.{8,}/)
  })
})

describe('grantReward', () => {
  const base = {
    playerId: MIKA,
    class: 'starter_pack',
    reason: 'compensation for the outage',
    idempotencyKey: 'admin-grant-test',
  }

  it('posts exactly the documented fields to the grants route', async () => {
    let sent: Record<string, unknown> = {}
    let method = ''
    server.use(
      http.post('/api/admin/economy/grants', async ({ request }) => {
        method = request.method
        sent = (await request.json()) as Record<string, unknown>
        return HttpResponse.json({
          replayed: false,
          player_id: MIKA,
          op: 'grant',
          key: 'admin-grant-test',
          class: 'starter_pack',
          balances: [{ currency: 'coins', balance: 7200 }],
          entries: [],
        })
      }),
    )
    const result = await grantReward({ ...base, ref: 'ticket 1' })
    expect(method).toBe('POST')
    expect(Object.keys(sent).sort()).toEqual(
      ['class', 'idempotency_key', 'player_id', 'reason', 'ref'].sort(),
    )
    expect(result.balances).toEqual([{ currency: 'coins', balance: 7200 }])
    expect(result.items).toEqual([])
    expect(result.replayed).toBe(false)
  })

  it('never reaches the network without a reason', async () => {
    let called = false
    server.use(
      http.post('/api/admin/economy/grants', () => {
        called = true
        return HttpResponse.json({})
      }),
    )
    await expect(grantReward({ ...base, reason: '' })).rejects.toThrow(/reason/i)
    expect(called).toBe(false)
  })

  it('pays through the fixture and says replayed when the key is reused', async () => {
    const first = await grantReward(base)
    expect(first.replayed).toBe(false)
    expect(first.balances.find((b) => b.currency === 'coins')?.balance).toBe(7200)
    const again = await grantReward(base)
    expect(again.replayed).toBe(true)
    // Not paid twice.
    expect((await getEconomyPlayer(MIKA)).balances[0].balance).toBe(7200)
  })

  it('maps the economy refusals onto their codes and words', async () => {
    const unknown = await grantReward({ ...base, class: 'nope' }).catch((e: unknown) => e)
    expect(unknown).toMatchObject({ status: 422, code: 'unknown_reward_class' })
    expect(describeFailure(unknown).summary).toBe('That reward class is not configured.')

    await grantReward(base)
    const reused = await grantReward({ ...base, class: 'welcome_back' }).catch((e: unknown) => e)
    expect(reused).toMatchObject({ status: 409, code: 'idempotency_key_reused' })
  })

  it('shows what a server-side amount refusal looks like, which the client cannot cause', async () => {
    // The strict decoder is why the client has no amount to send: an unknown field is a 400.
    const response = await fetch('/api/admin/economy/grants', {
      method: 'POST',
      body: JSON.stringify({
        player_id: MIKA,
        class: 'starter_pack',
        reason: 'r',
        idempotency_key: 'k',
        amount: 5000,
      }),
    })
    expect(response.status).toBe(400)
    const body = (await response.json()) as { error: { code: string; message: string } }
    expect(body.error.code).toBe('invalid_body')
    expect(body.error.message).toContain('amount')
  })

  it('maps missing_reason as the server words it', async () => {
    const response = await fetch('/api/admin/economy/grants', {
      method: 'POST',
      body: JSON.stringify({
        player_id: MIKA,
        class: 'starter_pack',
        reason: '',
        idempotency_key: 'k',
      }),
    })
    expect(response.status).toBe(400)
    expect(((await response.json()) as { error: { code: string } }).error.code).toBe(
      'missing_reason',
    )
  })
})

describe('listRewardClasses', () => {
  it('reads the class names from the economy.rules draft, sorted', async () => {
    expect(await listRewardClasses()).toEqual([
      'compensation_small',
      'event_reward_s3',
      'starter_pack',
      'welcome_back',
    ])
  })

  it('is an empty list when Config refuses or has no such namespace', async () => {
    server.use(
      http.get('/api/admin/config/namespaces/economy.rules/draft', () =>
        HttpResponse.json(
          { error: { code: 'not_found', message: 'no', request_id: 'r' } },
          { status: 404 },
        ),
      ),
    )
    expect(await listRewardClasses()).toEqual([])
  })
})

describe('getEntitlements', () => {
  it('reads the rows as the service writes them, open ones with a price where offered', async () => {
    const rows = await getEntitlements(MIKA)
    expect(rows.map((row) => row.kind)).toEqual(['daily_box', 'daily_box', 'event_mail'])
    const [later, sooner, mail] = rows
    expect(later).toMatchObject({
      class: 'reward_small',
      source: 'schedule',
      claimedAt: null,
      meta: { slot: 2, label: 'Daily box' },
    })
    // 40 coins per started hour still to wait: 20 hours is 800, 2.5 hours is 3 steps.
    expect(later.earlyClaimPrice).toEqual({ cost: [{ currency: 'coins', amount: 800 }] })
    expect(sooner.earlyClaimPrice).toEqual({ cost: [{ currency: 'coins', amount: 120 }] })
    // A kind with no early claim carries no price at all.
    expect(mail.earlyClaimPrice).toBeNull()
  })

  it('asks for claimed rows only when told to, and lists open ones first', async () => {
    const seen: string[] = []
    server.use(
      http.get('/api/admin/economy/players/:id/entitlements', ({ request }) => {
        seen.push(new URL(request.url).search)
        return HttpResponse.json({
          player_id: MIKA,
          entitlements: [
            { id: 'a', claimed_at: '2026-11-03T00:00:00Z' },
            { id: 'b', claimed_at: null },
          ],
        })
      }),
    )
    await getEntitlements(MIKA)
    const rows = await getEntitlements(MIKA, { includeClaimed: true })
    expect(seen).toEqual(['', '?include_claimed=true'])
    expect(rows.map((row) => row.id)).toEqual(['b', 'a'])
    expect(rows[1].claimedAt).toBe('2026-11-03T00:00:00Z')
  })

  it('includes the claimed row, with no price, when asked', async () => {
    const rows = await getEntitlements(MIKA, { includeClaimed: true })
    const claimed = rows.at(-1)
    expect(claimed?.kind).toBe('season_chest')
    expect(claimed?.claimedAt).not.toBeNull()
    expect(claimed?.earlyClaimPrice).toBeNull()
    expect(claimed?.meta).toEqual({})
  })

  it('reads an empty price list as a free early claim, and no rows as none', async () => {
    server.use(
      http.get('/api/admin/economy/players/:id/entitlements', () =>
        HttpResponse.json({
          player_id: REN,
          entitlements: [{ id: 'a', early_claim_price: { cost: [] }, meta: null }],
        }),
      ),
    )
    const [row] = await getEntitlements(REN)
    expect(row.earlyClaimPrice).toEqual({ cost: [] })
    expect(row.meta).toEqual({})
    server.use(
      http.get('/api/admin/economy/players/:id/entitlements', () =>
        HttpResponse.json({ player_id: REN, entitlements: null }),
      ),
    )
    expect(await getEntitlements(REN)).toEqual([])
  })

  it('maps a malformed id, a refusal for a low role and a non-list body', async () => {
    await expect(getEntitlements('nope')).rejects.toMatchObject({
      status: 400,
      code: 'invalid_path',
    })
    server.use(
      http.get('/api/admin/economy/players/:id/entitlements', () =>
        HttpResponse.json({ entitlements: 'many' }),
      ),
    )
    await expect(getEntitlements(REN)).rejects.toMatchObject({ code: 'internal' })
  })
})
