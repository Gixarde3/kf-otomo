import type { CurrencyAmount, ItemQty, PurchaseAction, StaffPurchase } from '@/api/economy'
import type { StatusKind } from '@/components/ui'
import { formatAmount } from '@/players/format'

/**
 * Words and shapes for a player's store purchases. Product ids, currencies and items are
 * the instance's and are shown as the service reports them; what is named here is the
 * contract's own vocabulary: the four states, the held reasons and the event kinds.
 */

/**
 * The status pill. Granted is the normal end (ok); held is waiting on staff (warn);
 * refunded and revoked are reversed (danger, because value was taken back). A state this
 * page does not know is shown as sent, neutral.
 */
export function purchaseBadge(state: string): { kind: StatusKind; label: string } {
  switch (state) {
    case 'granted':
      return { kind: 'ok', label: 'Granted' }
    case 'held':
      return { kind: 'warn', label: 'Held' }
    case 'refunded':
      return { kind: 'danger', label: 'Refunded' }
    case 'revoked':
      return { kind: 'danger', label: 'Revoked' }
    default:
      return { kind: 'neutral', label: state }
  }
}

const HELD_REASONS: Record<string, string> = {
  minor_spend_limit: 'Over the minor spend limit',
  budget_exceeded: 'Over the faucet ceiling',
  instance_limit: 'Over the item copy limit',
  unknown_item: 'Grants an item that is not configured',
  grant_refused: 'The grant was refused',
}

export function heldReasonLabel(reason: string): string {
  return HELD_REASONS[reason] ?? reason
}

const EVENT_LABELS: Record<string, string> = {
  verified: 'Verified',
  granted: 'Granted',
  held: 'Held',
  refund: 'Refunded by the store',
  revoke: 'Revoked by the store',
  refund_reversed: 'Store refund reversed',
  staff_refund: 'Refunded by staff',
  staff_regrant: 'Regranted by staff',
  partial_refund: 'Partial refund reported',
  debt_collected: 'Debt collected',
}

export function eventLabel(kind: string): string {
  return EVENT_LABELS[kind] ?? kind
}

/**
 * The price as the store reported it: "EUR 1.99" for 1,990,000 micros. Micros are
 * millionths whatever the currency, so the digits shown follow the currency's own minor
 * unit where the runtime knows it. Null when the store reported no price, which is not free.
 */
export function purchasePriceText(purchase: {
  priceMicros: number
  priceCurrency: string
}): string | null {
  if (purchase.priceCurrency === '') return null
  const value = purchase.priceMicros / 1_000_000
  try {
    return (
      new Intl.NumberFormat('en-US', {
        style: 'currency',
        currency: purchase.priceCurrency,
        currencyDisplay: 'code',
      })
        .format(value)
        // ICU puts a no-break space after a currency code; a plain one copies and compares cleanly.
        .replace(/\s/g, ' ')
    )
  } catch {
    // Not an ISO 4217 code the runtime knows: show the number and the code as sent.
    return `${value.toFixed(2)} ${purchase.priceCurrency}`
  }
}

/** "100 gems + 1 item:x" for what a purchase paid or what a reversal moved; '' for nothing. */
export function amountsText(
  currencies: readonly CurrencyAmount[],
  items: readonly ItemQty[] = [],
): string {
  return [
    ...currencies.map((c) => `${formatAmount(c.amount)} ${c.currency}`),
    ...items.map((i) => `${formatAmount(i.qty)} ${i.item}`),
  ].join(' + ')
}

/** A staff refund reverses a grant, so only a granted purchase has one to reverse. */
export function canRefund(purchase: StaffPurchase): boolean {
  return purchase.state === 'granted'
}

/** A regrant pays a purchase that is not paid now: held, refunded or revoked. */
export function canRegrant(purchase: StaffPurchase): boolean {
  return purchase.state === 'held' || purchase.state === 'refunded' || purchase.state === 'revoked'
}

/** The verb on the button and in the dialog. */
export function actionVerb(action: PurchaseAction): string {
  return action === 'refund' ? 'Refund' : 'Regrant'
}

/** The staff event a refund or regrant wrote: the newest event of that kind on the purchase. */
export function staffEventFor(purchase: StaffPurchase, action: PurchaseAction) {
  const kind = action === 'refund' ? 'staff_refund' : 'staff_regrant'
  const found = purchase.events.filter((event) => event.kind === kind)
  return found.length === 0 ? null : found[found.length - 1]
}
