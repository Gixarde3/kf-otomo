import { request } from '@/api/client'
import { getDraft } from '@/api/config'
import { ApiError } from '@/api/errors'
import {
  bool,
  isRecord,
  nullableNum,
  nullableStr,
  num,
  objectIn,
  str,
  wrongShape,
} from '@/api/shape'

/**
 * The staff economy client, coded against Economy's `internal/api/admin.go` and the
 * staff table in `internal/api/routes.go`.
 *
 * Paths are `/api/admin/economy/...`, which gateway_dev forwards unstripped: the reads
 * at `viewer`, `POST .../grants` and the purchase refund and regrant at `live_ops`
 * (services/gateway_dev/internal/router/dev.go).
 *
 * Two things in the Go that a client would not guess:
 *
 *  - `item_attrs` is the declared attribute set (`name`, `type`, `min`/`max` when declared,
 *    `description` when given); each item's `attrs` object holds what it stores, which can
 *    include a name no longer declared. Nothing in this client names an attribute.
 *  - A Go slice that is nil marshals as `null`, not `[]`. `items`, `tracks` and the
 *    reconciliation's `imbalances` can all arrive as `null`, and the healthy
 *    reconciliation answer is exactly `{"imbalances":null,"count":0}`.
 *  - `store.Imbalance` is tagged snake_case: `account_id`, `player_id`, `owner_kind`,
 *    `currency`, `cached`, `entries`, `reason`. `player_id` is the owning player, and
 *    an explicit `null` for a system account (faucet, sink, escrow), which no player owns.
 *
 * The grant body is `{player_id, class, reason, idempotency_key, ref}`. Economy's README
 * calls the key field `key`; the handler's `adminGrantBody` reads `idempotency_key`, and
 * the handler is what answers. The body decodes strictly, so an `amount` is refused as
 * unknown: this client has no way to send one.
 */

const BASE = '/api/admin/economy'

export interface Balance {
  currency: string
  /** Minor units of the currency, as stored. */
  balance: number
}

/**
 * One item attribute the instance declares (`item_attrs` in the staff player read):
 * its name, its type (`integer` or `timestamp`) and the bounds it declared. An absent
 * bound is `null`. The client names no attribute itself; it renders this set.
 */
export interface AttrSpec {
  name: string
  type: string
  min: number | null
  max: number | null
  description: string
}

/**
 * What an item holds, by attribute name: a JSON number for an `integer`, an RFC 3339
 * string for a `timestamp`. Everything stored is here, including a name the instance no
 * longer declares (`attrs.Schema.Present`).
 */
export type ItemAttrs = Record<string, unknown>

/**
 * One row of a player's inventory. An item the instance declares as instanced (design 33) is
 * held as several copies, each its own row with its own `uniqueRef` and its own `attrs`; a
 * plain row's `uniqueRef` is `''`. So `item` alone does not name a row: `item` and
 * `uniqueRef` together do.
 */
export interface OwnedItem {
  item: string
  uniqueRef: string
  qty: number
  stackable: boolean
  attrs: ItemAttrs
  acquiredAt: string
  updatedAt: string
}

export interface TrackStep {
  step: number
  target: number
  class: string
  reached: boolean
  claimed: boolean
  claimable: boolean
}

export interface TrackState {
  id: string
  counter: string
  on: string
  period: string
  value: number
  best: number
  mode: string
  repeat: boolean
  repetition: number
  steps: TrackStep[]
}

export interface EconomyPlayer {
  playerId: string
  balances: Balance[]
  items: OwnedItem[]
  tracks: TrackState[]
  /** The attributes in force, sorted by name. */
  itemAttrs: AttrSpec[]
}

/** What claiming a row early would cost now; `cost` is empty when the row is already due. */
export interface EarlyClaimPrice {
  cost: { currency: string; amount: number }[]
}

export interface PlayerEntitlement {
  id: string
  kind: string
  /** The reward class the row pays (`rule` in the store, `class` on the staff read). */
  class: string
  source: string
  availableAt: string
  /** RFC 3339 once paid; null while open. */
  claimedAt: string | null
  /** The caller's own document, shown as stored. Always an object on the wire. */
  meta: Record<string, unknown>
  createdAt: string
  /** Present only on an open row whose kind offers an early claim. */
  earlyClaimPrice: EarlyClaimPrice | null
}

export interface LedgerEntry {
  id: string
  txnId: string
  currency: string
  ownerKind: string
  /** Signed minor units: positive paid in, negative paid out. */
  delta: number
  reason: string
  ref: string
  createdAt: string
}

export interface Imbalance {
  accountId: string
  /** The owning player; null for a system account, which no player owns. */
  playerId: string | null
  ownerKind: string
  currency: string
  cached: number
  entries: number
  reason: string
}

export interface Reconciliation {
  imbalances: Imbalance[]
  count: number
}

export interface GrantInput {
  playerId: string
  class: string
  reason: string
  idempotencyKey: string
  ref?: string
}

/** The wire body of a grant. There is deliberately no amount in it, and no way to add one. */
export interface GrantBody {
  player_id: string
  class: string
  reason: string
  idempotency_key: string
  ref?: string
}

export interface ItemMove {
  item: string
  qty: number
  total: number
}

export interface GrantEntry {
  id: string
  txnId: string
  accountId: string
  ownerKind: string
  currency: string
  delta: number
  reason: string
  ref: string
}

export interface GrantResult {
  /** True when the key had been used: this is the first call's answer, replayed. */
  replayed: boolean
  playerId: string
  op: string
  key: string
  class: string
  balances: Balance[]
  entries: GrantEntry[]
  items: ItemMove[]
  duplicates: ItemMove[]
}

/** A list that Go may have marshalled as `null`. Anything else that is not an array is wrong. */
function listOf(value: unknown, key: string, path: string): Record<string, unknown>[] {
  if (value === null || value === undefined) return []
  if (!Array.isArray(value)) throw wrongShape(path, `\`${key}\` as an array or null`)
  return value.filter(isRecord)
}

function readBalances(value: unknown, path: string): Balance[] {
  return listOf(value, 'balances', path).map((row) => ({
    currency: str(row.currency),
    balance: num(row.balance),
  }))
}

function readMoves(value: unknown, key: string, path: string): ItemMove[] {
  return listOf(value, key, path).map((row) => ({
    item: str(row.item),
    qty: num(row.qty),
    total: num(row.total),
  }))
}

function readItem(row: Record<string, unknown>): OwnedItem {
  return {
    item: str(row.item),
    // Absent from a server that predates copies, which is every row being a plain one.
    uniqueRef: str(row.unique_ref),
    qty: num(row.qty),
    stackable: bool(row.stackable),
    attrs: isRecord(row.attrs) ? { ...row.attrs } : {},
    acquiredAt: str(row.acquired_at),
    updatedAt: str(row.updated_at),
  }
}

function readTrack(row: Record<string, unknown>, path: string): TrackState {
  return {
    id: str(row.track_id),
    counter: str(row.counter),
    on: str(row.on),
    period: str(row.period),
    value: num(row.value),
    best: num(row.best),
    mode: str(row.mode),
    repeat: bool(row.repeat),
    repetition: num(row.repetition),
    steps: listOf(row.steps, 'steps', path).map((step) => ({
      step: num(step.step),
      target: num(step.target),
      class: str(step.class),
      reached: bool(step.reached),
      claimed: bool(step.claimed),
      claimable: bool(step.claimable),
    })),
  }
}

function readAttrSpec(row: Record<string, unknown>): AttrSpec {
  return {
    name: str(row.name),
    type: str(row.type),
    min: nullableNum(row.min),
    max: nullableNum(row.max),
    description: str(row.description),
  }
}

/** The wallet, the inventory, the tracks and the declared item attributes of one player. */
export async function getEconomyPlayer(id: string, signal?: AbortSignal): Promise<EconomyPlayer> {
  const path = `${BASE}/players/${encodeURIComponent(id)}`
  const body = objectIn(await request<unknown>(path, { signal }), path)
  return {
    playerId: str(body.player_id),
    balances: readBalances(body.balances, path),
    items: listOf(body.items, 'items', path).map(readItem),
    tracks: listOf(body.tracks, 'tracks', path).map((row) => readTrack(row, path)),
    itemAttrs: listOf(body.item_attrs, 'item_attrs', path).map(readAttrSpec),
  }
}

function readEntitlement(row: Record<string, unknown>): PlayerEntitlement {
  const price = isRecord(row.early_claim_price) ? row.early_claim_price : null
  return {
    id: str(row.id),
    kind: str(row.kind),
    class: str(row.class),
    source: str(row.source),
    availableAt: str(row.available_at),
    claimedAt: nullableStr(row.claimed_at),
    meta: isRecord(row.meta) ? { ...row.meta } : {},
    createdAt: str(row.created_at),
    earlyClaimPrice:
      price === null
        ? null
        : {
            cost: (Array.isArray(price.cost) ? price.cost : []).filter(isRecord).map((cost) => ({
              currency: str(cost.currency),
              amount: num(cost.amount),
            })),
          },
  }
}

/**
 * The rewards owed to one player, newest first. Open rows only unless `includeClaimed`:
 * the route's default is the rows a reward is still owed for. Open rows are listed ahead
 * of claimed ones (each group keeps the route's newest-first order).
 */
export async function getEntitlements(
  id: string,
  options: { includeClaimed?: boolean } = {},
  signal?: AbortSignal,
): Promise<PlayerEntitlement[]> {
  const query = options.includeClaimed === true ? '?include_claimed=true' : ''
  const path = `${BASE}/players/${encodeURIComponent(id)}/entitlements${query}`
  const body = objectIn(await request<unknown>(path, { signal }), path)
  const rows = listOf(body.entitlements, 'entitlements', path).map(readEntitlement)
  return [
    ...rows.filter((row) => row.claimedAt === null),
    ...rows.filter((row) => row.claimedAt !== null),
  ]
}

/** The most the ledger route returns in one call (`limit must be 1-1000`). */
export const LEDGER_MAX = 1000
export const LEDGER_STEP = 100

/**
 * The money journal, newest first. The route takes a `limit` and nothing else: there is
 * no cursor, so "more" is a larger limit, and the answer is the newest `limit` rows.
 */
export async function getLedger(
  id: string,
  limit: number = LEDGER_STEP,
  signal?: AbortSignal,
): Promise<LedgerEntry[]> {
  const path = `${BASE}/players/${encodeURIComponent(id)}/ledger?limit=${limit}`
  const body = objectIn(await request<unknown>(path, { signal }), path)
  return listOf(body.entries, 'entries', path).map((row) => ({
    id: str(row.id),
    txnId: str(row.txn_id),
    currency: str(row.currency),
    ownerKind: str(row.owner_kind),
    delta: num(row.delta),
    reason: str(row.reason),
    ref: str(row.ref),
    createdAt: str(row.created_at),
  }))
}

/** Accounts whose cached balance disagrees with their journal. Empty is the healthy answer. */
export async function getReconciliation(signal?: AbortSignal): Promise<Reconciliation> {
  const path = `${BASE}/reconciliation`
  const body = objectIn(await request<unknown>(path, { signal }), path)
  const imbalances = listOf(body.imbalances, 'imbalances', path).map((row) => ({
    accountId: str(row.account_id),
    playerId: nullableStr(row.player_id),
    ownerKind: str(row.owner_kind),
    currency: str(row.currency),
    cached: num(row.cached),
    entries: num(row.entries),
    reason: str(row.reason),
  }))
  return { imbalances, count: num(body.count, imbalances.length) }
}

/** What a grant form is missing, by field. Empty means it can be sent. */
export interface GrantProblems {
  class?: string
  reason?: string
}

export function grantProblems(input: { class: string; reason: string }): GrantProblems {
  const problems: GrantProblems = {}
  if (input.class.trim() === '') problems.class = 'Choose or type a reward class.'
  if (input.reason.trim() === '') {
    problems.reason = 'A reason is required: it is the only record of why the value exists.'
  }
  return problems
}

/**
 * The body of a grant. It refuses to build one without a class or a reason (Economy
 * answers `missing_reason` otherwise), trims the free text, and omits an empty `ref`.
 * Nothing here can carry an amount: what a class pays is configuration, never the caller.
 */
export function grantBody(input: GrantInput): GrantBody {
  const problems = grantProblems(input)
  if (problems.class !== undefined || problems.reason !== undefined) {
    throw new Error(problems.class ?? problems.reason)
  }
  const body: GrantBody = {
    player_id: input.playerId,
    class: input.class.trim(),
    reason: input.reason.trim(),
    idempotency_key: input.idempotencyKey,
  }
  const ref = input.ref?.trim() ?? ''
  if (ref !== '') body.ref = ref
  return body
}

/**
 * A key for one grant attempt. The dialog makes it once when it opens and reuses it for
 * every retry of that attempt, so a double click or a retry after a lost reply is one
 * grant (Economy replays the stored answer and says `replayed`).
 */
export function newIdempotencyKey(): string {
  const random =
    typeof globalThis.crypto?.randomUUID === 'function'
      ? globalThis.crypto.randomUUID()
      : `${Date.now().toString(16)}-${Math.random().toString(16).slice(2)}`
  return `admin-grant-${random}`
}

/** Pays a configured reward class to a player by hand (`live_ops`). */
export async function grantReward(input: GrantInput): Promise<GrantResult> {
  const path = `${BASE}/grants`
  const raw = await request<unknown>(path, { method: 'POST', body: grantBody(input) })
  const body = objectIn(raw, path)
  return {
    replayed: bool(body.replayed),
    playerId: str(body.player_id),
    op: str(body.op),
    key: str(body.key),
    class: str(body.class),
    balances: readBalances(body.balances, path),
    entries: listOf(body.entries, 'entries', path).map((row) => ({
      id: str(row.id),
      txnId: str(row.txn_id),
      accountId: str(row.account_id),
      ownerKind: str(row.owner_kind),
      currency: str(row.currency),
      delta: num(row.delta),
      reason: str(row.reason),
      ref: str(row.ref),
    })),
    items: readMoves(body.items, 'items', path),
    duplicates: readMoves(body.duplicates, 'duplicates', path),
  }
}

/** The namespace the reward classes are configured in (`rules.NamespaceRules`). */
export const RULES_NAMESPACE = 'economy.rules'

/**
 * The reward class names, for the grant dialog's suggestions. There is no economy route
 * that lists them; they live in the `economy.rules` Config document under `classes`
 * (`Document.Classes` in Economy's rules.go), which a viewer can read through Config.
 * This reads the DRAFT, so it can name a class that is not live yet: the dialog treats
 * the answer as a suggestion, and Economy's `unknown_reward_class` is the real check.
 * Any failure is an empty list, because the field is free text either way.
 */
export async function listRewardClasses(): Promise<string[]> {
  try {
    const draft = await getDraft(RULES_NAMESPACE)
    if (!isRecord(draft.document) || !isRecord(draft.document.classes)) return []
    return Object.keys(draft.document.classes).sort()
  } catch (error) {
    if (error instanceof ApiError) return []
    throw error
  }
}

// ---------------------------------------------------------------------------
// Store purchases: what a player bought at a store, and the staff acts on it.
// ---------------------------------------------------------------------------

/*
 * Store purchases, coded against the staff purchase routes: the read at `viewer`, refund
 * and regrant at `live_ops`. A purchase is a store transaction Economy verified and
 * recorded; nothing here moves money at the store. A staff refund reverses the grant the
 * purchase paid (by the purchase's refund policy) and leaves the store's own refund to the
 * store's console; a regrant pays a held, refunded or revoked purchase again.
 *
 * What the wire does that a reader would not guess:
 *
 *  - `price_micros` is millionths of `price_currency`, and both are empty (0 and `''`) when
 *    the store did not report a price. That is "not reported", not "free".
 *  - `reversal` is `null` until the purchase was refunded or revoked. Its lists name what
 *    was taken back, what could not be (the player had spent it), and the debt recorded
 *    for the rest when the policy is `debt`.
 *  - Every list may be `null` (a nil Go slice). `events` is the audit trail; a staff act
 *    writes one with actor `staff:<account>` and the reason given.
 */

export type PurchaseState = 'granted' | 'held' | 'refunded' | 'revoked'

export interface CurrencyAmount {
  currency: string
  amount: number
}

export interface ItemQty {
  item: string
  qty: number
}

/** What a purchase paid into the player's wallet and inventory. */
export interface PurchaseGrant {
  currencies: CurrencyAmount[]
  items: ItemQty[]
}

export interface PurchaseReversal {
  /** `clawback`, `flag` or `debt`: how the purchase's refund is configured to be taken back. */
  policy: string
  taken: CurrencyAmount[]
  /** What could not be taken because the player no longer held it. */
  shortfall: CurrencyAmount[]
  itemsTaken: ItemQty[]
  itemsShort: ItemQty[]
  /** What the player now owes, under the `debt` policy. */
  debt: CurrencyAmount[]
  at: string
}

export interface PurchaseEvent {
  id: string
  kind: string
  /** `store`, `processor`, `system` or `staff:<account>`. */
  actor: string
  reason: string
  detail: Record<string, unknown>
  createdAt: string
}

export interface StaffPurchase {
  id: string
  playerId: string
  store: string
  transactionId: string
  originalId: string
  productId: string
  storeProductId: string
  quantity: number
  /** One of PurchaseState; a state this client does not know is kept as the service wrote it. */
  state: string
  /** Why a held purchase was not granted; `''` otherwise. */
  heldReason: string
  environment: string
  /** Millionths of `priceCurrency`; 0 with an empty currency when the store reported none. */
  priceMicros: number
  priceCurrency: string
  /** The purchase's value in the unit the minor spend limit counts. */
  value: number
  /** True when staff should look: a flagged shortfall, a held purchase, a partial refund. */
  review: boolean
  purchasedAt: string
  createdAt: string
  updatedAt: string
  granted: PurchaseGrant
  reversal: PurchaseReversal | null
  events: PurchaseEvent[]
}

export interface PlayerPurchases {
  playerId: string
  purchases: StaffPurchase[]
  /** What the player owes across every reversed purchase, by currency. */
  debts: CurrencyAmount[]
}

export interface PurchaseActionResult {
  /** False when there was nothing to do: refunding a purchase not granted, regranting a granted one. */
  changed: boolean
  purchase: StaffPurchase
}

export type PurchaseAction = 'refund' | 'regrant'

function readAmounts(value: unknown, key: string, path: string): CurrencyAmount[] {
  return listOf(value, key, path).map((row) => ({
    currency: str(row.currency),
    amount: num(row.amount),
  }))
}

function readItemQtys(value: unknown, key: string, path: string): ItemQty[] {
  return listOf(value, key, path).map((row) => ({ item: str(row.item), qty: num(row.qty) }))
}

function readReversal(value: unknown, path: string): PurchaseReversal | null {
  if (value === null || value === undefined) return null
  if (!isRecord(value)) throw wrongShape(path, '`reversal` as an object or null')
  return {
    policy: str(value.policy),
    taken: readAmounts(value.taken, 'taken', path),
    shortfall: readAmounts(value.shortfall, 'shortfall', path),
    itemsTaken: readItemQtys(value.items_taken, 'items_taken', path),
    itemsShort: readItemQtys(value.items_short, 'items_short', path),
    debt: readAmounts(value.debt, 'debt', path),
    at: str(value.at),
  }
}

/**
 * One purchase. The id and the state are what every control on the row acts on, so a row
 * without them is a wrong answer rather than a row to render blank.
 */
function readPurchase(row: Record<string, unknown>, path: string): StaffPurchase {
  if (typeof row.id !== 'string' || row.id === '') {
    throw wrongShape(path, 'a purchase with an `id`')
  }
  if (typeof row.state !== 'string') throw wrongShape(path, 'a purchase with a `state`')
  const granted = isRecord(row.granted) ? row.granted : {}
  return {
    id: row.id,
    playerId: str(row.player_id),
    store: str(row.store),
    transactionId: str(row.transaction_id),
    originalId: str(row.original_id),
    productId: str(row.product_id),
    storeProductId: str(row.store_product_id),
    quantity: num(row.quantity, 1),
    state: row.state,
    heldReason: str(row.held_reason),
    environment: str(row.environment),
    priceMicros: num(row.price_micros),
    priceCurrency: str(row.price_currency),
    value: num(row.value),
    review: bool(row.review),
    purchasedAt: str(row.purchased_at),
    createdAt: str(row.created_at),
    updatedAt: str(row.updated_at),
    granted: {
      currencies: readAmounts(granted.currencies, 'currencies', path),
      items: readItemQtys(granted.items, 'items', path),
    },
    reversal: readReversal(row.reversal, path),
    events: listOf(row.events, 'events', path).map((event) => ({
      id: str(event.id),
      kind: str(event.kind),
      actor: str(event.actor),
      reason: str(event.reason),
      detail: isRecord(event.detail) ? { ...event.detail } : {},
      createdAt: str(event.created_at),
    })),
  }
}

/** A player's store purchases, newest first as the route lists them, and what they owe. */
export async function getPlayerPurchases(
  playerId: string,
  signal?: AbortSignal,
): Promise<PlayerPurchases> {
  const path = `${BASE}/players/${encodeURIComponent(playerId)}/purchases`
  const body = objectIn(await request<unknown>(path, { signal }), path)
  // Absent is not the same as null: an answer with no `purchases` key at all is not this route's.
  if (!('purchases' in body)) throw wrongShape(path, 'a `purchases` list')
  return {
    playerId: str(body.player_id),
    purchases: listOf(body.purchases, 'purchases', path).map((row) => readPurchase(row, path)),
    debts: readAmounts(body.debts, 'debts', path),
  }
}

/** What a refund or regrant form is missing. Null means it can be sent. */
export function purchaseReasonProblem(reason: string): string | null {
  return reason.trim() === ''
    ? 'A reason is required: it is the audit record of why the purchase was changed.'
    : null
}

async function purchaseAction(
  action: PurchaseAction,
  purchaseId: string,
  reason: string,
): Promise<PurchaseActionResult> {
  // Economy answers `missing_reason` without one; refusing here keeps the request off the wire.
  const problem = purchaseReasonProblem(reason)
  if (problem !== null) throw new Error(problem)
  const path = `${BASE}/purchases/${encodeURIComponent(purchaseId)}/${action}`
  const raw = await request<unknown>(path, { method: 'POST', body: { reason: reason.trim() } })
  const body = objectIn(raw, path)
  if (typeof body.changed !== 'boolean') throw wrongShape(path, 'a `changed` flag')
  if (!isRecord(body.purchase)) throw wrongShape(path, 'a `purchase` object')
  return { changed: body.changed, purchase: readPurchase(body.purchase, path) }
}

/**
 * Reverses what a purchase granted, by its refund policy (`live_ops`). The purchase becomes
 * `revoked`. No money moves at the store: the store's refund is made in its own console.
 */
export function refundPurchase(purchaseId: string, reason: string): Promise<PurchaseActionResult> {
  return purchaseAction('refund', purchaseId, reason)
}

/** Grants a held, refunded or revoked purchase again (`live_ops`). It becomes `granted`. */
export function regrantPurchase(purchaseId: string, reason: string): Promise<PurchaseActionResult> {
  return purchaseAction('regrant', purchaseId, reason)
}
