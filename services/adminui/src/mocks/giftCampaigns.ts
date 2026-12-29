import { http, HttpResponse } from 'msw'

import economyPlayersFixture from '@/mocks/fixtures/economy-players.json'

/**
 * The fixture API for the Gifts page, coded against Economy's `internal/api/gifts.go`: the gift
 * options, the campaign list and detail, sending and cancelling. Validation mirrors
 * `gift.CampaignRequest.Validate` and `store.Gifts.CreateCampaign` closely enough that the
 * page's error paths can be exercised: an unknown player id is `422 unknown_players` naming the
 * ids, a kind that is not a gift kind is `422 kind_not_gift`, a key reused for a different
 * campaign is `409 idempotency_key_reused`, a second cancel `409 campaign_cancelled`.
 *
 * Players "receive" a campaign in the mock the moment it is open: `delivered` counts the known
 * fixture players in its audience, and `opened` half of them, so the counts render.
 */

const ECONOMY = '/api/admin/economy'

let requestSeq = 0

function fail(status: number, code: string, message: string) {
  requestSeq += 1
  return HttpResponse.json(
    {
      error: { code, message, request_id: `req_gift_${requestSeq.toString(16).padStart(8, '0')}` },
    },
    { status },
  )
}

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

export const MOCK_GIFT_OPTIONS = [
  {
    kind: 'gift',
    description: 'staff gifts and compensation',
    classes: [
      {
        class: 'gift.compensation.small',
        contents: [
          { item: 'resource.water_essence', amount: 20 },
          { item: 'resource.fire_essence', amount: 20 },
          { item: 'resource.nature_essence', amount: 20 },
        ],
      },
      {
        class: 'gift.compensation.large',
        contents: [
          { item: 'resource.water_essence', amount: 60 },
          { item: 'resource.fire_essence', amount: 60 },
          { item: 'resource.nature_essence', amount: 60 },
        ],
      },
    ],
  },
]

const KNOWN_PLAYERS = new Set(Object.keys(economyPlayersFixture as Record<string, unknown>))

interface CampaignFixture {
  id: string
  title: string
  message: string
  kind: string
  class: string
  contents: unknown[]
  audience: 'all' | 'players'
  recipients: number
  eligible_before: string | null
  starts_at: string
  ends_at: string
  reason: string
  created_by: string
  created_at: string
  cancelled_at: string | null
  cancelled_by?: string
  cancel_reason?: string
  delivered: number
  opened: number
  withdrawn: number
  idempotency: string
  player_ids: string[]
}

let campaigns: CampaignFixture[]
let seq = 0

function statusOf(c: CampaignFixture, now = Date.now()): string {
  if (c.cancelled_at !== null) return 'cancelled'
  if (now < Date.parse(c.starts_at)) return 'scheduled'
  if (now < Date.parse(c.ends_at)) return 'open'
  return 'ended'
}

function view(c: CampaignFixture): Record<string, unknown> {
  const { idempotency: _key, player_ids: _ids, ...rest } = c
  void _key
  void _ids
  return { ...rest, status: statusOf(c) }
}

export function resetGiftCampaignsMock(): void {
  const now = Date.now()
  const hour = 3_600_000
  campaigns = [
    {
      id: '6f1f2b7e-3c1a-4f0e-9a51-2d1e7c9b0a11',
      title: 'Thanks for waiting out the maintenance',
      message: 'The servers were down longer than planned. Here is a little something.',
      kind: 'gift',
      class: 'gift.compensation.small',
      contents: MOCK_GIFT_OPTIONS[0].classes[0].contents,
      audience: 'all',
      recipients: 0,
      eligible_before: new Date(now - 6 * hour).toISOString(),
      starts_at: new Date(now - 6 * hour).toISOString(),
      ends_at: new Date(now + 66 * hour).toISOString(),
      reason: 'maintenance on 2026-11-27 ran 3 hours over',
      created_by: 'Rin',
      created_at: new Date(now - 6 * hour).toISOString(),
      cancelled_at: null,
      delivered: 412,
      opened: 377,
      withdrawn: 0,
      idempotency: 'seed-1',
      player_ids: [],
    },
  ]
  seq = 0
}
resetGiftCampaignsMock()

async function readBody(request: Request): Promise<Record<string, unknown> | null> {
  try {
    const parsed: unknown = await request.json()
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) return null
    return parsed as Record<string, unknown>
  } catch {
    return null
  }
}

const CAMPAIGN_FIELDS = new Set([
  'title',
  'message',
  'kind',
  'class',
  'audience',
  'player_ids',
  'starts_at',
  'ends_at',
  'existing_players_only',
  'reason',
  'idempotency_key',
])

export const giftCampaignHandlers = [
  http.get(`${ECONOMY}/gift-options`, () => HttpResponse.json({ kinds: MOCK_GIFT_OPTIONS })),

  http.get(`${ECONOMY}/gift-campaigns`, ({ request }) => {
    const all = new URL(request.url).searchParams.get('include_ended') === 'true'
    const rows = campaigns
      .filter((c) => all || (c.cancelled_at === null && Date.parse(c.ends_at) > Date.now()))
      .slice()
      .reverse()
      .map(view)
    return HttpResponse.json({ campaigns: rows })
  }),

  http.get(`${ECONOMY}/gift-campaigns/:id`, ({ params }) => {
    const c = campaigns.find((row) => row.id === params.id)
    if (c === undefined) return fail(404, 'campaign_not_found', 'no such gift campaign')
    return HttpResponse.json({ campaign: view(c), player_ids: c.player_ids })
  }),

  http.post(`${ECONOMY}/gift-campaigns`, async ({ request }) => {
    const body = await readBody(request)
    if (body === null) return fail(400, 'invalid_body', 'the body is not a valid gift campaign')
    for (const key of Object.keys(body)) {
      if (!CAMPAIGN_FIELDS.has(key)) {
        return fail(
          400,
          'invalid_body',
          `the body is not a valid gift campaign: json: unknown field "${key}"`,
        )
      }
    }
    const text = (k: string) => (typeof body[k] === 'string' ? (body[k] as string).trim() : '')
    const key = text('idempotency_key')
    const existing = campaigns.find((c) => c.idempotency === key)
    if (existing !== undefined) {
      if (existing.class !== text('class') || existing.title !== text('title')) {
        return fail(409, 'idempotency_key_reused', `"${key}" already made campaign ${existing.id}`)
      }
      return HttpResponse.json({ campaign: view(existing), replayed: true })
    }
    if (text('title') === '')
      return fail(400, 'invalid_request', 'invalid gift campaign request: title is required')
    if (text('reason') === '') {
      return fail(400, 'invalid_request', 'invalid gift campaign request: a reason is required')
    }
    const kind = MOCK_GIFT_OPTIONS.find((k) => k.kind === text('kind'))
    if (kind === undefined)
      return fail(422, 'kind_not_gift', `"${text('kind')}" is not a gift kind`)
    const cls = kind.classes.find((c) => c.class === text('class'))
    if (cls === undefined)
      return fail(422, 'class_not_allowed', `${kind.kind} does not pay "${text('class')}"`)
    const audience = text('audience')
    const ids = Array.isArray(body.player_ids) ? (body.player_ids as unknown[]).map(String) : []
    if (audience === 'players') {
      const bad = ids.filter((id) => !UUID.test(id))
      if (bad.length > 0) return fail(400, 'invalid_body', `player_ids must be UUIDs: ${bad[0]}`)
      const unknown = ids.filter((id) => !KNOWN_PLAYERS.has(id))
      if (unknown.length > 0) {
        return fail(
          422,
          'unknown_players',
          `${unknown.length} players are unknown: ${unknown.slice(0, 10).join(', ')}`,
        )
      }
    } else if (audience !== 'all') {
      return fail(
        400,
        'invalid_request',
        'invalid gift campaign request: audience must be "all" or "players"',
      )
    }
    const now = Date.now()
    const startsAt = text('starts_at') === '' ? new Date(now).toISOString() : text('starts_at')
    const endsAt = text('ends_at')
    if (Number.isNaN(Date.parse(endsAt)) || Date.parse(endsAt) <= now) {
      return fail(400, 'invalid_request', 'invalid gift campaign request: ends_at is in the past')
    }
    seq += 1
    const c: CampaignFixture = {
      id: `00000000-0000-4000-8000-${seq.toString(16).padStart(12, '0')}`,
      title: text('title'),
      message: text('message'),
      kind: kind.kind,
      class: cls.class,
      contents: cls.contents,
      audience: audience as 'all' | 'players',
      recipients: audience === 'players' ? ids.length : 0,
      eligible_before: audience === 'all' && body.existing_players_only === true ? startsAt : null,
      starts_at: startsAt,
      ends_at: endsAt,
      reason: text('reason'),
      created_by: 'You',
      created_at: new Date(now).toISOString(),
      cancelled_at: null,
      delivered: 0,
      opened: 0,
      withdrawn: 0,
      idempotency: key,
      player_ids: audience === 'players' ? ids : [],
    }
    campaigns.push(c)
    return HttpResponse.json({ campaign: view(c), replayed: false })
  }),

  http.post(`${ECONOMY}/gift-campaigns/:id/cancel`, async ({ params, request }) => {
    const c = campaigns.find((row) => row.id === params.id)
    if (c === undefined) return fail(404, 'campaign_not_found', 'no such gift campaign')
    const body = await readBody(request)
    const reason = typeof body?.reason === 'string' ? body.reason.trim() : ''
    if (reason === '')
      return fail(400, 'invalid_request', 'invalid gift campaign request: a reason is required')
    if (c.cancelled_at !== null)
      return fail(409, 'campaign_cancelled', `${c.id} was already cancelled`)
    if (Date.parse(c.ends_at) <= Date.now())
      return fail(409, 'campaign_ended', `${c.id} already ended`)
    c.cancelled_at = new Date().toISOString()
    c.cancelled_by = 'You'
    c.cancel_reason = reason
    c.withdrawn = c.delivered - c.opened
    return HttpResponse.json({ campaign: view(c) })
  }),
]
