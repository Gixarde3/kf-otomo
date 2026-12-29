import type { StatusKind } from '@/components/ui'

/**
 * Presentation helpers for the players pages: words and shapes for what Session and
 * Economy report. Plain functions, so they can be tested without mounting anything.
 */

const PRESENCE_LABELS: Record<string, string> = {
  online: 'Online',
  in_menus: 'In menus',
  in_game: 'In game',
  away: 'Away',
  offline: 'Offline',
}

export function presenceLabel(status: string): string {
  return PRESENCE_LABELS[status] ?? status
}

/** Presence is not a health state, so only "here" and "not here" use the colours. */
export function presenceKind(status: string): StatusKind {
  if (status === 'online' || status === 'in_menus' || status === 'in_game') return 'ok'
  if (status === 'away') return 'info'
  return 'neutral'
}

const TIMELINE_LABELS: Record<string, string> = {
  presence_changed: 'Presence changed',
  party_left: 'Left a party',
  party_disbanded: 'Party disbanded',
  match_started: 'Match started',
  match_ended: 'Match ended',
  loadout_changed: 'Loadout changed',
  matched: 'Match found',
}

export function timelineLabel(kind: string): string {
  return TIMELINE_LABELS[kind] ?? kind
}

/** The one line a timeline row says about its detail, from the fields Session fills. */
export function timelineSummary(detail: {
  partyId: string
  matchId: string
  status: string
  reason: string
}): string {
  const parts: string[] = []
  if (detail.status !== '') parts.push(presenceLabel(detail.status))
  if (detail.reason !== '') parts.push(`reason: ${detail.reason}`)
  if (detail.partyId !== '') parts.push(`party ${detail.partyId}`)
  if (detail.matchId !== '') parts.push(`match ${detail.matchId}`)
  return parts.join(' · ')
}

export function formatTime(value: string | null): string {
  if (value === null || value === '') return ''
  const at = Date.parse(value)
  return Number.isNaN(at) ? value : new Date(at).toLocaleString()
}

const integer = new Intl.NumberFormat('en-US')

/** A whole number with thousands separators. Balances are minor units, so never fractional. */
export function formatAmount(value: number): string {
  return integer.format(value)
}

/** A signed amount for a journal row: `+500`, `-120`, `0`. */
export function formatDelta(value: number): string {
  return value > 0 ? `+${integer.format(value)}` : integer.format(value)
}

/** A UUID in the shape the services accept; the palette and the lookup box share it. */
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

export function isPlayerId(value: string): boolean {
  return UUID.test(value.trim())
}

const RELATIVE_UNITS: [Intl.RelativeTimeFormatUnit, number][] = [
  ['year', 365 * 24 * 3600],
  ['month', 30 * 24 * 3600],
  ['day', 24 * 3600],
  ['hour', 3600],
  ['minute', 60],
]
const relative = new Intl.RelativeTimeFormat('en', { numeric: 'auto' })

/** "in 2 hours" / "3 days ago" for a timestamp, measured from `now` (ms). Empty if unparseable. */
export function formatRelative(value: string | null, now: number = Date.now()): string {
  if (value === null || value === '') return ''
  const at = Date.parse(value)
  if (Number.isNaN(at)) return ''
  const seconds = Math.round((at - now) / 1000)
  const abs = Math.abs(seconds)
  for (const [unit, size] of RELATIVE_UNITS) {
    if (abs >= size) return relative.format(Math.trunc(seconds / size), unit)
  }
  return relative.format(seconds, 'second')
}
