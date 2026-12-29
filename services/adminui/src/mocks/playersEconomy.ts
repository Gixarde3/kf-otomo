import { http, HttpResponse } from 'msw'

import economyLedgerFixture from '@/mocks/fixtures/economy-ledger.json'
import economyPlayersFixture from '@/mocks/fixtures/economy-players.json'
import economyReconciliationFixture from '@/mocks/fixtures/economy-reconciliation.json'
import sessionPlayerDetailFixture from '@/mocks/fixtures/session-player-detail.json'
import sessionPlayersFixture from '@/mocks/fixtures/session-players.json'
import sessionTimelineFixture from '@/mocks/fixtures/session-timeline.json'

/**
 * The fixture API for the players and economy pages.
 *
 * Every body is the shape the Go handler writes, read from the source rather than
 * invented:
 *
 *  - `session-players.json`: `playerPage` / `playerRow` in
 *    services/session/internal/api/admin.go (`items`, `next_cursor`).
 *  - `session-player-detail.json`: `playerDetail` / `adminParty` in the same file,
 *    including `created_at`, `name_changed_at` (null until a rename) and `ext`.
 *  - `session-timeline.json`: `timelinePage` / `timelineEvent` / `timelineDetail` in
 *    services/session/internal/api/timeline.go.
 *  - `economy-players.json`: `AdminPlayer` in services/economy/internal/api/admin.go
 *    (`player_id`, `balances`, `items`, `tracks`), with `ledger.Balance`,
 *    `store.ItemOwned` + `attrs.Attrs` (store/inventory.go, attrs/attrs.go) and
 *    `ledger.TrackState` / `StepState` (ledger/operations.go).
 *    plus `item_attrs` (`attrView`: `name`, `type`, `min`/`max` when declared, `description`).
 *  - the entitlement list: `AdminEntitlements` and `entitlementView` (admin.go), over
 *    `entitlement.Entitlement` (`id`, `kind`, `class`, `source`, `available_at`, `claimed_at`,
 *    `meta`, `created_at`), and `early_claim_price` `{cost: [{currency, amount}]}` only on an open
 *    row whose kind offers an early claim. Built from the clock at request time so the open and
 *    available-now states stay true whenever the fixture is read.
 *  - `economy-ledger.json`: `AdminLedger` and `store.LedgerRow` (store/ledger.go).
 *  - `economy-reconciliation.json`: `AdminReconciliation` and `store.Imbalance`
 *    (store/reconcile.go), keys `account_id`, `player_id` (null for a system account),
 *    `owner_kind`, `currency`, `cached`, `entries`, `reason`; the healthy answer is `{"imbalances":null,"count":0}` because a nil slice
 *    marshals as null.
 *  - a grant: `AdminGrant`, `adminGrantBody` (admin.go) and `ledger.Result` /
 *    `ledgerResponse` (ledger/ledger.go, api/ledger.go). The body decodes strictly: an
 *    `amount` is refused as an unknown field, a missing reason is `missing_reason`, a
 *    missing key is `missing_idempotency_key`, an unconfigured class is 422
 *    `unknown_reward_class`, and a key reused for another grant is 409.
 *  - store purchases: the staff purchase list (`player_id`, `purchases`, `debts`), each a
 *    StaffPurchaseView (the PurchaseView fields plus `player_id` and `events`), and the refund
 *    and regrant answers `{changed, purchase}`. A refund takes back what the wallet still
 *    holds and records the rest as a shortfall, and under the `debt` policy as a debt; a
 *    regrant pays the grant again. Each writes a `staff_refund` / `staff_regrant` event with
 *    actor `staff:usr_liveops` and the reason. A blank reason is `missing_reason`, an unknown
 *    purchase is `purchase_not_found`.
 *
 * Roles are not enforced here, as everywhere in this fixture API: the gateway's refusal
 * of a viewer on `POST /grants` is the gateway's, and a test that wants a 403 registers
 * one with `server.use`.
 */

const SESSION = '/api/admin/session'
const ECONOMY = '/api/admin/economy'

let requestSeq = 0

function fail(status: number, code: string, message: string) {
  requestSeq += 1
  return HttpResponse.json(
    {
      error: { code, message, request_id: `req_pe_${requestSeq.toString(16).padStart(8, '0')}` },
    },
    { status },
  )
}

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

interface PlayerRowFixture {
  player_id: string
  display_name: string
  discriminator: number
  status: string
  party_id: string | null
  last_seen_at: string | null
}

const PLAYERS = sessionPlayersFixture.items as PlayerRowFixture[]
const DETAILS = sessionPlayerDetailFixture as Record<string, unknown>
const TIMELINES = sessionTimelineFixture as Record<string, unknown>

const STATUSES = new Set(['online', 'in_menus', 'in_game', 'away', 'offline'])
const DEFAULT_PLAYER_LIMIT = 50
const MAX_PLAYER_LIMIT = 200

function encodeCursor(after: number): string {
  return btoa(JSON.stringify({ after }))
    .replaceAll('+', '-')
    .replaceAll('/', '_')
    .replaceAll('=', '')
}

function decodeCursor(raw: string): number | null {
  try {
    const parsed = JSON.parse(atob(raw.replaceAll('-', '+').replaceAll('_', '/'))) as {
      after?: unknown
    }
    return typeof parsed.after === 'number' && parsed.after >= 0 ? parsed.after : null
  } catch {
    return null
  }
}

function matchesQuery(player: PlayerRowFixture, q: string): boolean {
  if (q === '') return true
  if (UUID.test(q)) return player.player_id === q.toLowerCase()
  const hash = q.indexOf('#')
  if (hash !== -1) {
    const name = q.slice(0, hash).toLowerCase()
    const disc = Number(q.slice(hash + 1))
    return player.display_name.toLowerCase() === name && player.discriminator === disc
  }
  return player.display_name.toLowerCase().startsWith(q.toLowerCase())
}

// ---------------------------------------------------------------------------
// Economy state: a grant changes the wallet and the journal the pages read back.
// ---------------------------------------------------------------------------

interface Balance {
  currency: string
  balance: number
}
interface EconomyPlayerFixture {
  player_id: string
  balances: Balance[]
  items: unknown[]
  tracks: unknown[]
  item_attrs: unknown[]
}
interface LedgerRowFixture {
  id: string
  txn_id: string
  currency: string
  owner_kind: string
  delta: number
  reason: string
  ref?: string
  created_at: string
}

/** The configured reward classes, standing in for `economy.rules` `classes`. */
export const MOCK_REWARD_CLASSES: Record<string, { currency: string; amount: number }[]> = {
  compensation_small: [{ currency: 'coins', amount: 500 }],
  event_reward_s3: [
    { currency: 'coins', amount: 1000 },
    { currency: 'gems', amount: 10 },
  ],
  starter_pack: [{ currency: 'coins', amount: 3000 }],
  welcome_back: [{ currency: 'gems', amount: 25 }],
}

const GRANT_FIELDS = new Set(['player_id', 'class', 'reason', 'idempotency_key', 'ref'])

interface StoredGrant {
  signature: string
  body: Record<string, unknown>
}

let economy: Map<string, EconomyPlayerFixture>
let ledgerRows: Map<string, LedgerRowFixture[]>
let grants: Map<string, StoredGrant>
let reconciliationHealthy = false
let seq = 0
let purchases: Map<string, PurchaseFixture>

/** Parties a staff disband has removed, so the list and the detail stop reporting them. */
let disbanded: Set<string>

/** The `party_disbanded` events a disband put on each member's timeline, newest first. */
let disbandEvents: Map<string, unknown[]>

/** What a disband wrote to Session's audit, newest first, for the merged audit page to list. */
export const sessionAuditEntries: {
  id: number
  at: string
  actor_id: string
  actor_name: string
  source: string
  action: string
  target: string
  details: Record<string, unknown>
}[] = []

interface AmountFixture {
  currency: string
  amount: number
}
interface ItemQtyFixture {
  item: string
  qty: number
}
interface PurchaseEventFixture {
  id: string
  kind: string
  actor: string
  reason: string
  detail: Record<string, unknown>
  created_at: string
}
interface ReversalFixture {
  policy: string
  taken: AmountFixture[]
  shortfall: AmountFixture[] | null
  items_taken: ItemQtyFixture[] | null
  items_short: ItemQtyFixture[] | null
  debt: AmountFixture[] | null
  at: string
}
interface PurchaseFixture {
  id: string
  player_id: string
  store: string
  transaction_id: string
  original_id: string
  product_id: string
  store_product_id: string
  quantity: number
  state: string
  held_reason: string
  environment: string
  price_micros: number
  price_currency: string
  value: number
  review: boolean
  purchased_at: string
  created_at: string
  updated_at: string
  granted: { currencies: AmountFixture[] | null; items: ItemQtyFixture[] | null }
  reversal: ReversalFixture | null
  events: PurchaseEventFixture[] | null
}

/** The refund policy each mock product is configured with (`clawback`, `flag` or `debt`). */
const PRODUCT_POLICIES: Record<string, string> = {
  'gems.100': 'debt',
  'gems.500': 'flag',
  'starter.bundle': 'clawback',
}

const MIKA_ID = '0a7e0000-0000-4000-8000-000000000001'

function storeEvent(n: number, kind: string, actor: string, at: string, reason = '') {
  return { id: fakeUuid(n), kind, actor, reason, detail: {}, created_at: at }
}

/**
 * Mika's purchases, newest first: a granted one; one the store refunded after some of the
 * gems were spent (a flagged shortfall, so it is marked for review); and one held by the
 * minor spend limit, with no price reported. Nobody else has any.
 */
function seedPurchases(): PurchaseFixture[] {
  return [
    {
      id: fakeUuid(0xb0003),
      player_id: MIKA_ID,
      store: 'apple',
      transaction_id: '2000000812345678',
      original_id: '2000000812345678',
      product_id: 'gems.100',
      store_product_id: 'com.example.gems100',
      quantity: 1,
      state: 'granted',
      held_reason: '',
      environment: 'production',
      price_micros: 1_990_000,
      price_currency: 'EUR',
      value: 199,
      review: false,
      purchased_at: '2026-11-20T18:04:00Z',
      created_at: '2026-11-20T18:04:02Z',
      updated_at: '2026-11-20T18:04:02Z',
      granted: { currencies: [{ currency: 'gems', amount: 100 }], items: null },
      reversal: null,
      events: [
        storeEvent(0xc0005, 'verified', 'store', '2026-11-20T18:04:02Z'),
        storeEvent(0xc0006, 'granted', 'system', '2026-11-20T18:04:02Z'),
      ],
    },
    {
      id: fakeUuid(0xb0002),
      player_id: MIKA_ID,
      store: 'google',
      transaction_id: 'GPA.3312-0000-1111-22222',
      original_id: 'tok_mock_play_purchase',
      product_id: 'gems.500',
      store_product_id: 'gems_500',
      quantity: 1,
      state: 'refunded',
      held_reason: '',
      environment: 'production',
      price_micros: 8_990_000,
      price_currency: 'EUR',
      value: 899,
      review: true,
      purchased_at: '2026-11-02T12:00:00Z',
      created_at: '2026-11-02T12:00:03Z',
      updated_at: '2026-11-09T07:30:00Z',
      granted: {
        currencies: [{ currency: 'gems', amount: 500 }],
        items: [{ item: 'frame_gold', qty: 1 }],
      },
      reversal: {
        policy: 'flag',
        taken: [{ currency: 'gems', amount: 460 }],
        shortfall: [{ currency: 'gems', amount: 40 }],
        items_taken: [{ item: 'frame_gold', qty: 1 }],
        items_short: null,
        debt: null,
        at: '2026-11-09T07:30:00Z',
      },
      events: [
        storeEvent(0xc0002, 'verified', 'store', '2026-11-02T12:00:03Z'),
        storeEvent(0xc0003, 'granted', 'system', '2026-11-02T12:00:03Z'),
        storeEvent(0xc0004, 'refund', 'store', '2026-11-09T07:30:00Z', 'voided purchase'),
      ],
    },
    {
      id: fakeUuid(0xb0001),
      player_id: MIKA_ID,
      store: 'stripe',
      transaction_id: 'pi_mock_0001',
      original_id: 'cs_mock_0001',
      product_id: 'starter.bundle',
      store_product_id: 'price_mock_starter',
      quantity: 1,
      state: 'held',
      held_reason: 'minor_spend_limit',
      environment: 'test',
      price_micros: 0,
      price_currency: '',
      value: 499,
      review: true,
      purchased_at: '2026-10-28T09:15:00Z',
      created_at: '2026-10-28T09:15:01Z',
      updated_at: '2026-10-28T09:15:01Z',
      granted: { currencies: [{ currency: 'coins', amount: 3000 }], items: null },
      reversal: null,
      events: [storeEvent(0xc0001, 'held', 'system', '2026-10-28T09:15:01Z', 'minor_spend_limit')],
    },
  ]
}

/** What a player owes across their reversed purchases, by currency. */
function debtsOf(playerId: string): AmountFixture[] {
  const owed = new Map<string, number>()
  for (const row of purchases.values()) {
    if (row.player_id !== playerId) continue
    for (const debt of row.reversal?.debt ?? []) {
      owed.set(debt.currency, (owed.get(debt.currency) ?? 0) + debt.amount)
    }
  }
  return [...owed.entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([currency, amount]) => ({ currency, amount }))
}

function purchaseEvent(kind: string, reason: string, at: string): PurchaseEventFixture {
  seq += 1
  return storeEvent(0xd0000 + seq, kind, 'staff:usr_liveops', at, reason)
}

/** Moves `delta` of a currency in a player's wallet and journal, as a staff purchase act does. */
function moveWallet(playerId: string, currency: string, delta: number, reason: string, at: string) {
  const wallet = playerEconomy(playerId)
  let balance = wallet.balances.find((candidate) => candidate.currency === currency)
  if (balance === undefined) {
    balance = { currency, balance: 0 }
    wallet.balances.push(balance)
    wallet.balances.sort((a, b) => a.currency.localeCompare(b.currency))
  }
  balance.balance += delta
  seq += 1
  const journal = ledgerRows.get(playerId) ?? []
  journal.unshift({
    id: fakeUuid(0x80000 + seq * 2),
    txn_id: fakeUuid(0x70000 + seq),
    currency,
    owner_kind: 'player',
    delta,
    reason,
    ref: 'staff:usr_liveops',
    created_at: at,
  })
  ledgerRows.set(playerId, journal)
}

/** Puts the economy fixtures back as shipped. Tests call it between cases. */
export function resetPlayersEconomyMock(): void {
  disbanded = new Set()
  disbandEvents = new Map()
  sessionAuditEntries.length = 0
  economy = new Map(
    Object.entries(economyPlayersFixture as Record<string, EconomyPlayerFixture>).map(
      ([id, value]) => [id, structuredClone(value)],
    ),
  )
  ledgerRows = new Map(
    Object.entries(economyLedgerFixture as Record<string, { entries: LedgerRowFixture[] }>).map(
      ([id, value]) => [id, structuredClone(value.entries)],
    ),
  )
  grants = new Map()
  purchases = new Map(seedPurchases().map((row) => [row.id, row]))
  reconciliationHealthy = false
  seq = 0
}
resetPlayersEconomyMock()

/** Makes the next reconciliation answer the healthy `null` one, for a test or a screenshot. */
export function setReconciliationHealthy(healthy: boolean): void {
  reconciliationHealthy = healthy
}

interface EntitlementFixture {
  id: string
  kind: string
  class: string
  source: string
  available_at: string
  claimed_at: string | null
  meta: Record<string, unknown>
  created_at: string
}

/** Kinds that offer an early claim: `cost` charged per started `perHours` still to wait. */
const EARLY_CLAIM_KINDS: Record<string, { currency: string; amount: number; perHours: number }> = {
  daily_box: { currency: 'coins', amount: 40, perHours: 1 },
}

const HOUR = 3_600_000

/** The mock player's rows, newest first, dated from `now`. Only Mika has any. */
function entitlementsFor(playerId: string, now: number): EntitlementFixture[] {
  if (playerId !== '0a7e0000-0000-4000-8000-000000000001') return []
  const at = (offsetHours: number) => new Date(now + offsetHours * HOUR).toISOString()
  return [
    {
      id: fakeUuid(0xe0004),
      kind: 'daily_box',
      class: 'reward_small',
      source: 'schedule',
      available_at: at(20),
      claimed_at: null,
      meta: { slot: 2, label: 'Daily box' },
      created_at: at(-1),
    },
    {
      id: fakeUuid(0xe0003),
      kind: 'daily_box',
      class: 'reward_small',
      source: 'schedule',
      available_at: at(2.5),
      claimed_at: null,
      meta: { slot: 1, label: 'Daily box' },
      created_at: at(-20),
    },
    {
      id: fakeUuid(0xe0002),
      kind: 'event_mail',
      class: 'compensation_small',
      source: 'ops',
      available_at: at(-48),
      claimed_at: null,
      meta: { subject: 'Maintenance make-good', ticket: 1042, tags: ['outage', 'oct'] },
      created_at: at(-50),
    },
    {
      id: fakeUuid(0xe0001),
      kind: 'season_chest',
      class: 'event_reward_s3',
      source: 'season_3',
      available_at: at(-144),
      claimed_at: at(-130),
      meta: {},
      created_at: at(-170),
    },
  ]
}

/** The price the service computes: cost x ceil(remaining / per), nothing once the row is due. */
function earlyClaimPrice(row: EntitlementFixture, now: number): { cost: unknown[] } | undefined {
  const rule = EARLY_CLAIM_KINDS[row.kind]
  if (rule === undefined || row.claimed_at !== null) return undefined
  const remaining = Date.parse(row.available_at) - now
  if (remaining <= 0) return { cost: [] }
  const steps = Math.ceil(remaining / (rule.perHours * HOUR))
  return { cost: [{ currency: rule.currency, amount: rule.amount * steps }] }
}

function fakeUuid(n: number): string {
  return `00000000-0000-4000-8000-${n.toString(16).padStart(12, '0')}`
}

function playerEconomy(id: string): EconomyPlayerFixture {
  let found = economy.get(id)
  if (found === undefined) {
    // Economy reads an unknown player as a player with nothing, not as a 404.
    found = { player_id: id, balances: [], items: [], tracks: [], item_attrs: [] }
    economy.set(id, found)
  }
  return found
}

export const playersEconomyHandlers = [
  // The reward classes the grant dialog suggests: Config's `economy.rules` draft, `classes`.
  // Registered ahead of the generic draft handler so this namespace is answered here.
  http.get('/api/admin/config/namespaces/economy.rules/draft', () =>
    HttpResponse.json({
      namespace: 'economy.rules',
      document: {
        classes: Object.fromEntries(
          Object.entries(MOCK_REWARD_CLASSES).map(([name, grantsFor]) => [name, grantsFor]),
        ),
      },
      revision: 4,
      base_version: 3,
      updated_by: 'usr_liveops',
      updated_by_name: 'Live Ops',
      updated_at: '2026-11-01T10:00:00Z',
    }),
  ),

  http.get(`${SESSION}/players`, ({ request }) => {
    const url = new URL(request.url)
    let limit = DEFAULT_PLAYER_LIMIT
    const rawLimit = url.searchParams.get('limit')
    if (rawLimit !== null) {
      const n = Number(rawLimit)
      if (!Number.isInteger(n) || n < 1 || n > MAX_PLAYER_LIMIT) {
        return fail(
          400,
          'validation_failed',
          `limit must be an integer between 1 and ${MAX_PLAYER_LIMIT}`,
        )
      }
      limit = n
    }
    const status = url.searchParams.get('status') ?? ''
    if (status !== '' && !STATUSES.has(status)) {
      return fail(
        400,
        'validation_failed',
        'status must be online, in_menus, in_game, away or offline',
      )
    }
    let start = 0
    const rawCursor = url.searchParams.get('cursor')
    if (rawCursor !== null) {
      const after = decodeCursor(rawCursor)
      if (after === null) return fail(400, 'validation_failed', 'cursor is malformed')
      start = after
    }
    const q = (url.searchParams.get('q') ?? '').trim()
    const all = PLAYERS.filter(
      (player) => matchesQuery(player, q) && (status === '' || player.status === status),
    )
    const page = all
      .slice(start, start + limit)
      .map((row) =>
        row.party_id !== null && disbanded.has(row.party_id) ? { ...row, party_id: null } : row,
      )
    const next = start + limit < all.length ? encodeCursor(start + limit) : null
    return HttpResponse.json({ items: page, next_cursor: next })
  }),

  http.get(`${SESSION}/players/:id`, ({ params }) => {
    const id = String(params.id)
    if (!UUID.test(id)) return fail(400, 'validation_failed', 'id must be a player UUID')
    const detail = DETAILS[id.toLowerCase()]
    if (detail === undefined) return fail(404, 'player_not_found', 'no such player')
    const party = (detail as { party?: { id?: string } | null }).party
    if (
      party !== null &&
      party !== undefined &&
      party.id !== undefined &&
      disbanded.has(party.id)
    ) {
      return HttpResponse.json({ ...(detail as object), party: null })
    }
    return HttpResponse.json(detail)
  }),

  // Force-disband (SE-7): live_ops. The reason is at least 8 characters, the member count the
  // operator saw must still hold (409 stale_party), and a party that is gone is 404. A success
  // writes an audit row and puts a `party_disbanded` event on each member's timeline.
  http.post(`${SESSION}/parties/:partyId/disband`, async ({ params, request }) => {
    const partyId = String(params.partyId)
    let body: { reason?: unknown; expected_member_count?: unknown }
    try {
      body = (await request.json()) as typeof body
    } catch {
      return fail(400, 'validation_failed', 'the body could not be read')
    }
    const reason = typeof body.reason === 'string' ? body.reason.trim() : ''
    if ([...reason].length < 8) {
      return fail(422, 'reason_required', 'reason must be at least 8 characters')
    }
    if ([...reason].length > 500) {
      return fail(400, 'validation_failed', 'reason must be at most 500 characters')
    }
    const expected = body.expected_member_count
    if (typeof expected !== 'number' || !Number.isInteger(expected) || expected < 1) {
      return fail(422, 'validation_failed', 'expected_member_count must be at least 1')
    }

    const members = Object.values(DETAILS)
      .map((detail) => (detail as { party?: { id?: string; members?: unknown[] } | null }).party)
      .filter((party) => party !== null && party !== undefined && party.id === partyId)
    const party = members[0]
    if (party === undefined || party === null || disbanded.has(partyId)) {
      return fail(404, 'party_not_found', 'no such party')
    }
    const who = (party.members ?? []) as {
      player_id: string
      display_name: string
      discriminator: number
    }[]
    if (who.length !== expected) {
      requestSeq += 1
      return HttpResponse.json(
        {
          error: {
            code: 'stale_party',
            message: "the party's members have changed",
            request_id: `req_pe_${requestSeq.toString(16).padStart(8, '0')}`,
            details: { current_member_count: who.length },
          },
        },
        { status: 409 },
      )
    }

    disbanded.add(partyId)
    const at = new Date().toISOString()
    const auditId = 900 + sessionAuditEntries.length + 1
    sessionAuditEntries.unshift({
      id: auditId,
      at,
      actor_id: 'usr_liveops',
      actor_name: 'Live Ops',
      source: 'session',
      action: 'party.force_disband',
      target: partyId,
      details: { reason, members: who.length },
    })
    for (const member of who) {
      const event = { at, kind: 'party_disbanded', detail: { party_id: partyId, reason: 'staff' } }
      disbandEvents.set(member.player_id, [event, ...(disbandEvents.get(member.player_id) ?? [])])
    }
    return HttpResponse.json({
      party_id: partyId,
      disbanded_at: at,
      audit_id: String(auditId),
      members: who.map((m) => ({
        player_id: m.player_id,
        display_name: m.display_name,
        discriminator: m.discriminator,
      })),
    })
  }),

  http.get(`${SESSION}/players/:id/timeline`, ({ params }) => {
    const id = String(params.id)
    if (!UUID.test(id)) return fail(400, 'validation_failed', 'id must be a player UUID')
    // An unknown player has an empty timeline, not a 404 (timeline.go).
    const key = id.toLowerCase()
    const base = (TIMELINES[key] ?? { events: [], next_cursor: null }) as { events: unknown[] }
    const added = disbandEvents.get(key) ?? []
    return HttpResponse.json({ ...base, events: [...added, ...base.events] })
  }),

  http.get(`${ECONOMY}/players/:id`, ({ params }) => {
    const id = String(params.id)
    if (!UUID.test(id)) return fail(400, 'invalid_path', 'id must be a UUID')
    return HttpResponse.json(playerEconomy(id.toLowerCase()))
  }),

  http.get(`${ECONOMY}/players/:id/entitlements`, ({ params, request }) => {
    const id = String(params.id)
    if (!UUID.test(id)) return fail(400, 'invalid_path', 'id must be a UUID')
    const raw = new URL(request.url).searchParams.get('include_claimed')
    if (
      raw !== null &&
      !['1', 't', 'T', 'TRUE', 'true', 'True', '0', 'f', 'F', 'FALSE', 'false', 'False'].includes(
        raw,
      )
    ) {
      return fail(400, 'invalid_request', 'include_claimed must be true or false')
    }
    const includeClaimed = raw !== null && ['1', 't', 'T', 'TRUE', 'true', 'True'].includes(raw)
    const now = Date.now()
    const rows = entitlementsFor(id.toLowerCase(), now)
      .filter((row) => includeClaimed || row.claimed_at === null)
      .map((row) => {
        const price = earlyClaimPrice(row, now)
        return price === undefined ? row : { ...row, early_claim_price: price }
      })
    return HttpResponse.json({ player_id: id.toLowerCase(), entitlements: rows })
  }),

  http.get(`${ECONOMY}/players/:id/ledger`, ({ params, request }) => {
    const id = String(params.id)
    if (!UUID.test(id)) return fail(400, 'invalid_path', 'id must be a UUID')
    let limit = 100
    const rawLimit = new URL(request.url).searchParams.get('limit')
    if (rawLimit !== null) {
      const n = Number(rawLimit)
      if (!Number.isInteger(n) || n <= 0 || n > 1000) {
        return fail(400, 'invalid_request', 'limit must be 1-1000')
      }
      limit = n
    }
    const rows = ledgerRows.get(id.toLowerCase()) ?? []
    return HttpResponse.json({ player_id: id.toLowerCase(), entries: rows.slice(0, limit) })
  }),

  http.get(`${ECONOMY}/reconciliation`, () =>
    reconciliationHealthy
      ? HttpResponse.json({ imbalances: null, count: 0 })
      : HttpResponse.json(economyReconciliationFixture),
  ),

  http.post(`${ECONOMY}/grants`, async ({ request }) => {
    let body: Record<string, unknown>
    try {
      const parsed: unknown = await request.json()
      if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) throw new Error()
      body = parsed as Record<string, unknown>
    } catch {
      return fail(400, 'invalid_body', 'the body is not a valid grant request: not a JSON object')
    }
    for (const key of Object.keys(body)) {
      if (!GRANT_FIELDS.has(key)) {
        return fail(
          400,
          'invalid_body',
          `the body is not a valid grant request: json: unknown field "${key}"`,
        )
      }
    }
    const reason = typeof body.reason === 'string' ? body.reason : ''
    if (reason === '') {
      return fail(
        400,
        'missing_reason',
        'a staff grant needs a reason: it is the only record of why the value exists',
      )
    }
    const key = typeof body.idempotency_key === 'string' ? body.idempotency_key : ''
    if (key === '') {
      return fail(
        400,
        'missing_idempotency_key',
        'a staff grant needs an idempotency_key: a double click and two grants must be different requests',
      )
    }
    const playerId = typeof body.player_id === 'string' ? body.player_id.toLowerCase() : ''
    if (!UUID.test(playerId)) return fail(400, 'invalid_body', 'player_id must be a UUID')
    const rewardClass = typeof body.class === 'string' ? body.class : ''
    const signature = `${playerId}|${rewardClass}`

    const earlier = grants.get(key)
    if (earlier !== undefined) {
      if (earlier.signature !== signature) {
        return fail(
          409,
          'idempotency_key_reused',
          'this key was already used for a different operation',
        )
      }
      return HttpResponse.json({ replayed: true, ...earlier.body })
    }

    const payouts = MOCK_REWARD_CLASSES[rewardClass]
    if (payouts === undefined) {
      return fail(
        422,
        'unknown_reward_class',
        'the reward class is not configured; the amount comes from configuration, never from the caller',
      )
    }

    const wallet = playerEconomy(playerId)
    const journal = ledgerRows.get(playerId) ?? []
    const entries: unknown[] = []
    const now = new Date().toISOString()
    const ref = `staff:usr_liveops${typeof body.ref === 'string' && body.ref !== '' ? ` (${body.ref})` : ''}`
    for (const payout of payouts) {
      let balance = wallet.balances.find((candidate) => candidate.currency === payout.currency)
      if (balance === undefined) {
        balance = { currency: payout.currency, balance: 0 }
        wallet.balances.push(balance)
        wallet.balances.sort((a, b) => a.currency.localeCompare(b.currency))
      }
      balance.balance += payout.amount
      seq += 1
      const txn = fakeUuid(0x70000 + seq)
      entries.push(
        {
          id: fakeUuid(0x80000 + seq * 2),
          txn_id: txn,
          account_id: fakeUuid(0x90000 + seq * 2),
          owner_kind: 'player',
          currency: payout.currency,
          delta: payout.amount,
          reason,
          ref,
        },
        {
          id: fakeUuid(0x80000 + seq * 2 + 1),
          txn_id: txn,
          account_id: fakeUuid(0xa0000),
          owner_kind: 'faucet',
          currency: payout.currency,
          delta: -payout.amount,
          reason,
          ref,
        },
      )
      journal.unshift({
        id: fakeUuid(0x80000 + seq * 2),
        txn_id: txn,
        currency: payout.currency,
        owner_kind: 'player',
        delta: payout.amount,
        reason,
        ref,
        created_at: now,
      })
    }
    ledgerRows.set(playerId, journal)

    const result = {
      player_id: playerId,
      op: 'grant',
      key,
      class: rewardClass,
      balances: wallet.balances,
      entries,
    }
    grants.set(key, { signature, body: structuredClone(result) })
    return HttpResponse.json({ replayed: false, ...result })
  }),

  http.get(`${ECONOMY}/players/:id/purchases`, ({ params }) => {
    const id = String(params.id)
    if (!UUID.test(id)) return fail(400, 'invalid_path', 'id must be a UUID')
    const key = id.toLowerCase()
    const rows = [...purchases.values()]
      .filter((row) => row.player_id === key)
      .sort((a, b) => b.purchased_at.localeCompare(a.purchased_at))
    return HttpResponse.json({ player_id: key, purchases: rows, debts: debtsOf(key) })
  }),

  // Staff refund and regrant (live_ops). The body is `{reason}` and nothing else.
  http.post(`${ECONOMY}/purchases/:id/:action`, async ({ params, request }) => {
    const action = String(params.action)
    if (action !== 'refund' && action !== 'regrant') {
      return fail(404, 'not_found', 'no such route')
    }
    const id = String(params.id).toLowerCase()
    if (!UUID.test(id)) return fail(400, 'invalid_path', 'id must be a UUID')
    let body: Record<string, unknown>
    try {
      const parsed: unknown = await request.json()
      if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) throw new Error()
      body = parsed as Record<string, unknown>
    } catch {
      return fail(400, 'invalid_body', 'the body is not a JSON object')
    }
    for (const key of Object.keys(body)) {
      if (key !== 'reason') return fail(400, 'invalid_body', `json: unknown field "${key}"`)
    }
    const reason = typeof body.reason === 'string' ? body.reason.trim() : ''
    if (reason === '') return fail(400, 'missing_reason', 'a staff purchase change needs a reason')
    const row = purchases.get(id)
    if (row === undefined) return fail(404, 'purchase_not_found', 'no such purchase')

    const now = new Date().toISOString()
    const currencies = row.granted.currencies ?? []
    if (action === 'refund') {
      if (row.state !== 'granted') return HttpResponse.json({ changed: false, purchase: row })
      const policy = PRODUCT_POLICIES[row.product_id] ?? 'flag'
      const taken: AmountFixture[] = []
      const shortfall: AmountFixture[] = []
      for (const paid of currencies) {
        const wallet = playerEconomy(row.player_id).balances
        const held = wallet.find((b) => b.currency === paid.currency)?.balance ?? 0
        const take = Math.min(Math.max(held, 0), paid.amount)
        if (take > 0) {
          taken.push({ currency: paid.currency, amount: take })
          moveWallet(row.player_id, paid.currency, -take, reason, now)
        }
        if (paid.amount - take > 0) {
          shortfall.push({ currency: paid.currency, amount: paid.amount - take })
        }
      }
      row.state = 'revoked'
      row.reversal = {
        policy,
        taken,
        shortfall,
        items_taken: row.granted.items ?? [],
        items_short: [],
        debt: policy === 'debt' ? shortfall : [],
        at: now,
      }
      row.review = policy === 'flag' && shortfall.length > 0
      row.events = [...(row.events ?? []), purchaseEvent('staff_refund', reason, now)]
      row.updated_at = now
      return HttpResponse.json({ changed: true, purchase: row })
    }

    if (row.state === 'granted') return HttpResponse.json({ changed: false, purchase: row })
    for (const paid of currencies) {
      moveWallet(row.player_id, paid.currency, paid.amount, reason, now)
    }
    row.state = 'granted'
    row.held_reason = ''
    row.reversal = null
    row.review = false
    row.events = [...(row.events ?? []), purchaseEvent('staff_regrant', reason, now)]
    row.updated_at = now
    return HttpResponse.json({ changed: true, purchase: row })
  }),
]
