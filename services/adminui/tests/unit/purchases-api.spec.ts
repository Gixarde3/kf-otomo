import { http, HttpResponse } from 'msw'
import { beforeEach, describe, expect, it } from 'vitest'

import { resetClient } from '@/api/client'
import {
  getEconomyPlayer,
  getPlayerPurchases,
  purchaseReasonProblem,
  refundPurchase,
  regrantPurchase,
  type StaffPurchase,
} from '@/api/economy'
import { describeFailure } from '@/api/messages'
import { resetPlayersEconomyMock } from '@/mocks/playersEconomy'
import { server } from '@/mocks/server'
import {
  amountsText,
  canRefund,
  canRegrant,
  eventLabel,
  heldReasonLabel,
  purchaseBadge,
  purchasePriceText,
  staffEventFor,
} from '@/players/purchases'

/**
 * The staff purchase client and its presentation helpers. The fixture bodies are the
 * StaffPurchaseView shape; the cases that matter most are the ones a reader would not guess:
 * a nil list is `null`, `reversal` is `null` until a reversal, and a price the store did not
 * report is 0 with an empty currency, which is not free.
 */

const MIKA = '0a7e0000-0000-4000-8000-000000000001'
const REN = '0a7e0000-0000-4000-8000-000000000002'
const GRANTED = '00000000-0000-4000-8000-0000000b0003'
const REFUNDED = '00000000-0000-4000-8000-0000000b0002'
const HELD = '00000000-0000-4000-8000-0000000b0001'

beforeEach(() => {
  resetClient()
  resetPlayersEconomyMock()
})

function purchaseBody(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: GRANTED,
    player_id: MIKA,
    store: 'apple',
    transaction_id: 't1',
    original_id: 't1',
    product_id: 'gems.100',
    store_product_id: 'sku',
    quantity: 1,
    state: 'granted',
    held_reason: '',
    environment: 'production',
    price_micros: 1990000,
    price_currency: 'EUR',
    value: 199,
    review: false,
    purchased_at: '2026-11-20T18:04:00Z',
    created_at: '2026-11-20T18:04:02Z',
    updated_at: '2026-11-20T18:04:02Z',
    granted: { currencies: [{ currency: 'gems', amount: 100 }], items: null },
    reversal: null,
    events: null,
    ...overrides,
  }
}

describe('getPlayerPurchases', () => {
  it('reads every field of a purchase, newest first, with its events', async () => {
    const answer = await getPlayerPurchases(MIKA)
    expect(answer.playerId).toBe(MIKA)
    expect(answer.purchases.map((p) => p.id)).toEqual([GRANTED, REFUNDED, HELD])
    const first = answer.purchases[0]
    expect(first).toMatchObject({
      store: 'apple',
      transactionId: '2000000812345678',
      productId: 'gems.100',
      storeProductId: 'com.example.gems100',
      quantity: 1,
      state: 'granted',
      heldReason: '',
      environment: 'production',
      priceMicros: 1_990_000,
      priceCurrency: 'EUR',
      value: 199,
      review: false,
      reversal: null,
    })
    // A nil Go slice is null on the wire, and an empty list here.
    expect(first.granted).toEqual({ currencies: [{ currency: 'gems', amount: 100 }], items: [] })
    expect(first.events.map((e) => [e.kind, e.actor])).toEqual([
      ['verified', 'store'],
      ['granted', 'system'],
    ])
  })

  it('reads a reversal with what was taken, what was short, and null lists as empty', async () => {
    const answer = await getPlayerPurchases(MIKA)
    const refunded = answer.purchases.find((p) => p.id === REFUNDED)
    expect(refunded?.review).toBe(true)
    expect(refunded?.reversal).toEqual({
      policy: 'flag',
      taken: [{ currency: 'gems', amount: 460 }],
      shortfall: [{ currency: 'gems', amount: 40 }],
      itemsTaken: [{ item: 'frame_gold', qty: 1 }],
      itemsShort: [],
      debt: [],
      at: '2026-11-09T07:30:00Z',
    })
    const held = answer.purchases.find((p) => p.id === HELD)
    expect(held).toMatchObject({
      state: 'held',
      heldReason: 'minor_spend_limit',
      priceCurrency: '',
    })
  })

  it('reads null purchases and debts as none', async () => {
    server.use(
      http.get('/api/admin/economy/players/:id/purchases', () =>
        HttpResponse.json({ player_id: REN, purchases: null, debts: null }),
      ),
    )
    expect(await getPlayerPurchases(REN)).toEqual({ playerId: REN, purchases: [], debts: [] })
  })

  it('refuses an answer that is not the route: no purchases key, a list that is not one, a row with no id or state', async () => {
    server.use(
      http.get('/api/admin/economy/players/:id/purchases', () => HttpResponse.json({ items: [] })),
    )
    await expect(getPlayerPurchases(MIKA)).rejects.toMatchObject({ code: 'internal' })

    server.use(
      http.get('/api/admin/economy/players/:id/purchases', () =>
        HttpResponse.json({ purchases: 'many', debts: [] }),
      ),
    )
    await expect(getPlayerPurchases(MIKA)).rejects.toMatchObject({ code: 'internal' })

    server.use(
      http.get('/api/admin/economy/players/:id/purchases', () =>
        HttpResponse.json({ purchases: [purchaseBody({ id: '' })], debts: [] }),
      ),
    )
    await expect(getPlayerPurchases(MIKA)).rejects.toMatchObject({ code: 'internal' })

    server.use(
      http.get('/api/admin/economy/players/:id/purchases', () =>
        HttpResponse.json({ purchases: [purchaseBody({ state: null })], debts: [] }),
      ),
    )
    await expect(getPlayerPurchases(MIKA)).rejects.toMatchObject({ code: 'internal' })

    server.use(
      http.get('/api/admin/economy/players/:id/purchases', () =>
        HttpResponse.json({ purchases: [purchaseBody({ reversal: 'yes' })], debts: [] }),
      ),
    )
    await expect(getPlayerPurchases(MIKA)).rejects.toMatchObject({ code: 'internal' })
  })

  it('maps a malformed id', async () => {
    await expect(getPlayerPurchases('nope')).rejects.toMatchObject({
      status: 400,
      code: 'invalid_path',
    })
  })
})

describe('refundPurchase and regrantPurchase', () => {
  it('posts only the trimmed reason to the purchase route', async () => {
    let sent: unknown = null
    let url = ''
    server.use(
      http.post('/api/admin/economy/purchases/:id/refund', async ({ request }) => {
        url = new URL(request.url).pathname
        sent = await request.json()
        return HttpResponse.json({ changed: true, purchase: purchaseBody({ state: 'revoked' }) })
      }),
    )
    const result = await refundPurchase(GRANTED, '  chargeback confirmed  ')
    expect(url).toBe(`/api/admin/economy/purchases/${GRANTED}/refund`)
    expect(sent).toEqual({ reason: 'chargeback confirmed' })
    expect(result.changed).toBe(true)
    expect(result.purchase.state).toBe('revoked')
  })

  it('never reaches the network without a reason', async () => {
    let called = false
    server.use(
      http.post('/api/admin/economy/purchases/:id/:action', () => {
        called = true
        return HttpResponse.json({})
      }),
    )
    await expect(refundPurchase(GRANTED, '   ')).rejects.toThrow(/reason/i)
    await expect(regrantPurchase(HELD, '')).rejects.toThrow(/reason/i)
    expect(called).toBe(false)
    expect(purchaseReasonProblem(' ')).not.toBeNull()
    expect(purchaseReasonProblem('ok')).toBeNull()
  })

  it('refunds through the fixture: takes what is held, records the rest as a debt, writes the event', async () => {
    const result = await refundPurchase(GRANTED, 'Chargeback from the bank')
    expect(result.changed).toBe(true)
    expect(result.purchase.state).toBe('revoked')
    // Mika holds 35 gems of the 100 this paid: 35 taken, 65 short, and the policy is debt.
    expect(result.purchase.reversal).toMatchObject({
      policy: 'debt',
      taken: [{ currency: 'gems', amount: 35 }],
      shortfall: [{ currency: 'gems', amount: 65 }],
      debt: [{ currency: 'gems', amount: 65 }],
    })
    expect(staffEventFor(result.purchase, 'refund')).toMatchObject({
      kind: 'staff_refund',
      actor: 'staff:usr_liveops',
      reason: 'Chargeback from the bank',
    })
    expect((await getPlayerPurchases(MIKA)).debts).toEqual([{ currency: 'gems', amount: 65 }])
    const wallet = (await getEconomyPlayer(MIKA)).balances
    expect(wallet.find((b) => b.currency === 'gems')?.balance).toBe(0)

    // A second refund has nothing to reverse, and says so rather than failing.
    const again = await refundPurchase(GRANTED, 'Chargeback from the bank')
    expect(again.changed).toBe(false)
    expect(again.purchase.state).toBe('revoked')
  })

  it('regrants a held purchase, and answers changed: false for a granted one', async () => {
    const result = await regrantPurchase(HELD, 'Guardian approved the purchase')
    expect(result.changed).toBe(true)
    expect(result.purchase.state).toBe('granted')
    expect(result.purchase.heldReason).toBe('')
    expect(staffEventFor(result.purchase, 'regrant')?.reason).toBe('Guardian approved the purchase')
    const again = await regrantPurchase(HELD, 'again')
    expect(again.changed).toBe(false)
  })

  it('maps the refusals onto their codes and words', async () => {
    const missing = await refundPurchase('00000000-0000-4000-8000-0000000fffff', 'r').catch(
      (e: unknown) => e,
    )
    expect(missing).toMatchObject({ status: 404, code: 'purchase_not_found' })
    expect(describeFailure(missing).summary).toBe('There is no purchase with that id.')

    server.use(
      http.post('/api/admin/economy/purchases/:id/regrant', () =>
        HttpResponse.json(
          { error: { code: 'budget_exceeded', message: 'over', request_id: 'req_b' } },
          { status: 409 },
        ),
      ),
    )
    const refused = await regrantPurchase(HELD, 'r').catch((e: unknown) => e)
    expect(refused).toMatchObject({ status: 409, code: 'budget_exceeded' })
    expect(describeFailure(refused).summary).toContain('Nothing was paid')
  })

  it('maps missing_reason as the server words it', async () => {
    const response = await fetch(`/api/admin/economy/purchases/${GRANTED}/refund`, {
      method: 'POST',
      body: JSON.stringify({ reason: '' }),
    })
    expect(response.status).toBe(400)
    expect(((await response.json()) as { error: { code: string } }).error.code).toBe(
      'missing_reason',
    )
  })

  it('refuses an answer with no changed flag or no purchase', async () => {
    server.use(
      http.post('/api/admin/economy/purchases/:id/refund', () =>
        HttpResponse.json({ purchase: purchaseBody() }),
      ),
    )
    await expect(refundPurchase(GRANTED, 'r')).rejects.toMatchObject({ code: 'internal' })
    server.use(
      http.post('/api/admin/economy/purchases/:id/refund', () =>
        HttpResponse.json({ changed: true, purchase: null }),
      ),
    )
    await expect(refundPurchase(GRANTED, 'r')).rejects.toMatchObject({ code: 'internal' })
  })
})

describe('purchase presentation', () => {
  const row = (state: string) => ({ state }) as StaffPurchase

  it('names the four states and keeps an unknown one as sent', () => {
    expect(purchaseBadge('granted')).toEqual({ kind: 'ok', label: 'Granted' })
    expect(purchaseBadge('held')).toEqual({ kind: 'warn', label: 'Held' })
    expect(purchaseBadge('refunded').kind).toBe('danger')
    expect(purchaseBadge('revoked').kind).toBe('danger')
    expect(purchaseBadge('pending')).toEqual({ kind: 'neutral', label: 'pending' })
  })

  it('offers refund only on a granted purchase and regrant on every other known state', () => {
    expect(canRefund(row('granted'))).toBe(true)
    expect(['held', 'refunded', 'revoked'].map((s) => canRefund(row(s)))).toEqual([
      false,
      false,
      false,
    ])
    expect(canRegrant(row('granted'))).toBe(false)
    expect(['held', 'refunded', 'revoked'].map((s) => canRegrant(row(s)))).toEqual([
      true,
      true,
      true,
    ])
    expect(canRegrant(row('pending'))).toBe(false)
  })

  it('formats a price from micros, and reports none as not reported rather than free', () => {
    expect(purchasePriceText({ priceMicros: 1_990_000, priceCurrency: 'EUR' })).toBe('EUR 1.99')
    expect(purchasePriceText({ priceMicros: 0, priceCurrency: '' })).toBeNull()
    expect(purchasePriceText({ priceMicros: 2_500_000, priceCurrency: 'not-a-code' })).toBe(
      '2.50 not-a-code',
    )
  })

  it('writes amounts and items as one line', () => {
    expect(
      amountsText([{ currency: 'gems', amount: 1200 }], [{ item: 'frame_gold', qty: 1 }]),
    ).toBe('1,200 gems + 1 frame_gold')
    expect(amountsText([])).toBe('')
  })

  it('labels held reasons and event kinds, and keeps unknown ones as sent', () => {
    expect(heldReasonLabel('minor_spend_limit')).toBe('Over the minor spend limit')
    expect(heldReasonLabel('something_new')).toBe('something_new')
    expect(eventLabel('staff_refund')).toBe('Refunded by staff')
    expect(eventLabel('something_new')).toBe('something_new')
  })
})
