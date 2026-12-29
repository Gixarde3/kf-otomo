import type { FleetNode, FleetRegion, FleetWarning, NodeStatus, RegionState } from '@/api/fleet'
import type { StatusKind } from '@/components/ui'

/**
 * The Fleet page's words and colours, kept out of the component so they can be tested on their own.
 *
 * A node's chip says what the control plane last heard from it, in words: Online, Stale (a heartbeat
 * is late), Offline (none for minutes), Revoked (refused on purpose). Colour follows the design
 * system's rule: amber only for something that is actually degraded.
 */

export const FLEET_POLL_MS = 15_000

export const NODE_STATUS_LABELS: Record<NodeStatus, string> = {
  online: 'Online',
  stale: 'Stale',
  offline: 'Offline',
  revoked: 'Revoked',
}

export function nodeStatusKind(status: NodeStatus): StatusKind {
  switch (status) {
    case 'online':
      return 'ok'
    case 'stale':
      return 'warn'
    case 'offline':
      return 'danger'
    default:
      return 'neutral'
  }
}

export const REGION_STATE_LABELS: Record<RegionState, string> = {
  pending: 'Not enrolled yet',
  active: 'Active',
  removed: 'Removed',
}

export function regionStateKind(region: FleetRegion): StatusKind {
  if (region.state === 'removed') return 'neutral'
  if (region.state === 'pending') return 'info'
  if (region.warnings.some((w) => w.severity === 'error')) return 'danger'
  return region.nodes.some((n) => n.warnings.length > 0 || n.status !== 'online') ? 'warn' : 'ok'
}

export function severityKind(warning: FleetWarning): StatusKind {
  return warning.severity === 'error' ? 'danger' : 'warn'
}

/** The pool by state, as the allocator reports it: "3 ready, 1 busy". "Not reported" when empty. */
export function capacityText(node: FleetNode): string {
  const parts = Object.entries(node.capacity)
    .filter(([key]) => key.startsWith('servers_'))
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([key, value]) => `${value} ${key.slice('servers_'.length)}`)
  return parts.length === 0 ? 'Not reported' : parts.join(', ')
}

/** The versions a node reports, the agent's first: "v1.4.0 (allocator v1.4.0, ...)". */
export function versionText(node: FleetNode): string {
  const services = node.services
    .filter((s) => s.version !== '')
    .map((s) => `${s.name} ${s.version}`)
  const head = node.version === '' ? 'Not reported' : node.version
  return services.length === 0 ? head : `${head} (${services.join(', ')})`
}

/** A clock skew worth showing: none under a second, else "+2 s" / "-3 min". */
export function skewText(ms: number): string {
  const abs = Math.abs(ms)
  if (abs < 1000) return ''
  const sign = ms > 0 ? '+' : '-'
  return abs < 60_000
    ? `${sign}${Math.round(abs / 1000)} s`
    : `${sign}${Math.round(abs / 60_000)} min`
}

/** A region id as the server accepts it, so the form can say so before sending. */
export function isValidRegionId(id: string): boolean {
  return /^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$/.test(id)
}
