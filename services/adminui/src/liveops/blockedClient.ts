import { readBlock, type ClientUpdateBlock } from '@/liveops/clientUpdate'

/**
 * The blocked-client card: what a player whose build is below the minimum is told, and
 * what the button they are offered opens (design/23-update-gate.md §3, 02-ops-gates §11.1).
 *
 * The server renders the exact 426 body a client would receive and the preview hands it
 * back; this turns that body into the card the page draws. The one rule that lives here
 * is the SDK's: how a gate's action becomes the thing the button opens
 * (`UpdateRequired.Target` in the Godot SDK). It is restated in TypeScript so the preview
 * says what the player's client will do, and `blocked-client.spec.ts` reads the SDK's own
 * test table to prove the two agree. If the SDK's rule changes and this does not, that
 * test fails.
 */

/** The `details` of a 426 `client_outdated` body. */
export interface GateDetails {
  reason: string
  platform: string
  have: string
  minimum: string
  latest: string
  releaseId: number
  /** The block as the client receives it. A store action with no link for the platform arrives as `none`. */
  clientUpdate: ClientUpdateBlock | null
}

/** Reads the 426 body's details leniently. */
export function readDetails(value: unknown): GateDetails {
  const row = typeof value === 'object' && value !== null ? (value as Record<string, unknown>) : {}
  const text = (input: unknown): string => (typeof input === 'string' ? input : '')
  return {
    reason: text(row.reason),
    platform: text(row.platform) || 'default',
    have: text(row.have),
    minimum: text(row.minimum),
    latest: text(row.latest),
    releaseId: typeof row.release_id === 'number' ? row.release_id : 0,
    clientUpdate: readBlock(row.client_update),
  }
}

/**
 * What the update button opens, or null for no button: the action's URL, the store link
 * for this platform, or `steam://run/<appid>`. This is the SDK's `Target`, case for case.
 */
export function targetOf(update: ClientUpdateBlock | null, platform: string): string | null {
  if (update === null) return null
  switch (update.action.type) {
    case 'url':
      return update.action.url ?? null
    case 'store':
      return update.store_links[platform] ?? null
    case 'steam':
      return update.steam_appid === null ? null : `steam://run/${update.steam_appid}`
    default:
      return null
  }
}

/** The card, in the words an operator needs and the facts a player's client acts on. */
export interface BlockedCard {
  /** `below_minimum` or `missing_version`. */
  reason: string
  platform: string
  have: string
  minimum: string
  latest: string
  /** The server's message, already in the preview's language. */
  message: string
  /** What the author chose: `url`, `store`, `steam` or `none`. */
  authoredAction: string
  /** What the button opens, or null when there is none. */
  target: string | null
  /** The author asked for a button and the client has nothing to open: no button is shown. */
  missingTarget: boolean
  supportUrl: string | null
  launcher: string
}

/**
 * Builds the card from the rendered 426 and the block the operator is editing.
 *
 * Both are needed because they can disagree on purpose: the server downgrades a store
 * action with no link for the platform to `none` ("a gate with a dead button is worse than
 * one with no button"), so the rendered body alone cannot say a button was asked for and
 * lost. The authored block can, and that difference is what `missingTarget` reports.
 */
export function cardFrom(
  details: GateDetails,
  message: string,
  authored: ClientUpdateBlock | null,
): BlockedCard {
  const target = targetOf(details.clientUpdate, details.platform)
  const authoredAction = authored?.action.type ?? 'none'
  return {
    reason: details.reason,
    platform: details.platform,
    have: details.have,
    minimum: details.minimum,
    latest: details.latest,
    message,
    authoredAction,
    target,
    missingTarget: authoredAction !== 'none' && target === null,
    supportUrl: details.clientUpdate?.support_url ?? authored?.support_url ?? null,
    launcher: details.clientUpdate?.launcher ?? authored?.launcher ?? 'none',
  }
}
