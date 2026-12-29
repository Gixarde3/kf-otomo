import type { EarlyClaimPrice, PlayerEntitlement } from '@/api/economy'
import type { StatusKind } from '@/components/ui'
import { formatAmount } from '@/players/format'

/**
 * Words and shapes for a player's entitlements. Nothing here names a kind, a class or a
 * meta key: those are the instance's, and are shown as the service reports them.
 */

export type EntitlementState = 'open' | 'available' | 'claimed'

/** Where a row is: paid, claimable now, or still waiting for its available_at. */
export function entitlementState(
  row: PlayerEntitlement,
  now: number = Date.now(),
): EntitlementState {
  if (row.claimedAt !== null) return 'claimed'
  const at = Date.parse(row.availableAt)
  return !Number.isNaN(at) && at <= now ? 'available' : 'open'
}

/**
 * The status pill's colour and label. Claimed is done (ok), claimable now is the
 * actionable state (info, as a track's "Claimable"), and Open, which is still waiting, is
 * neutral.
 */
export function entitlementBadge(state: EntitlementState): { kind: StatusKind; label: string } {
  switch (state) {
    case 'claimed':
      return { kind: 'ok', label: 'Claimed' }
    case 'available':
      return { kind: 'info', label: 'Available now' }
    default:
      return { kind: 'neutral', label: 'Open' }
  }
}

const META_VALUE_MAX = 80

function metaText(value: unknown): string {
  const text = typeof value === 'string' ? value : (JSON.stringify(value) ?? String(value))
  return text.length > META_VALUE_MAX ? `${text.slice(0, META_VALUE_MAX - 1)}…` : text
}

/** The row's meta as `key`/`value` pairs, in the order the document stores them. */
export function metaPairs(meta: Record<string, unknown>): { key: string; value: string }[] {
  return Object.entries(meta).map(([key, value]) => ({ key, value: metaText(value) }))
}

/** "40 coin + 5 gem", or null for a price the row does not have. */
export function priceText(price: EarlyClaimPrice | null): string | null {
  if (price === null) return null
  if (price.cost.length === 0) return 'Free now (already available)'
  return price.cost.map((cost) => `${formatAmount(cost.amount)} ${cost.currency}`).join(' + ')
}
