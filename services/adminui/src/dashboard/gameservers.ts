import type { ReleaseStatus } from '@/api/dashboard'
import type { StatusKind } from '@/components/ui'

/**
 * The presentation rules of the game-server release view, kept out of the
 * component so they are testable without mounting it.
 */

/** How often the page asks again. A server heartbeats every 5 seconds. */
export const GAME_SERVERS_POLL_MS = 10_000

/**
 * A heartbeat older than this is stale. The Allocator marks a silent server dead
 * at 15 seconds, so anything past two missed beats is worth a warning before then.
 */
export const STALE_HEARTBEAT_SECONDS = 12

/** The chip's wording per status; the text is what a reader relies on, not the colour. */
export const RELEASE_STATUS_LABELS: Record<ReleaseStatus, string> = {
  current: 'Current',
  behind: 'Behind',
  unknown: 'Unknown',
}

/** `current` is healthy, `behind` needs attention, `unknown` is not a verdict either way. */
export function releaseStatusKind(status: ReleaseStatus): StatusKind {
  if (status === 'current') return 'ok'
  if (status === 'behind') return 'warn'
  return 'neutral'
}

/** "12 s ago", "3 min ago", "2 h ago". Negative or non-finite ages read as just now. */
export function heartbeatAge(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 1) return 'just now'
  if (seconds < 60) return `${Math.round(seconds)} s ago`
  if (seconds < 3600) return `${Math.round(seconds / 60)} min ago`
  return `${Math.round(seconds / 3600)} h ago`
}

export function isStaleHeartbeat(seconds: number): boolean {
  return Number.isFinite(seconds) && seconds > STALE_HEARTBEAT_SECONDS
}

/** A release field the server did not report is words, never an empty cell or a zero. */
export function reported(value: string | null): string {
  return value === null || value === '' ? 'Not reported' : value
}
