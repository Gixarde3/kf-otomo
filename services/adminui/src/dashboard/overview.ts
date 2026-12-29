import type { ServiceOverview } from '@/api/dashboard'
import type { StatusKind } from '@/components/ui/types'

/**
 * What the overview decides about the services the Dashboard reports: how healthy
 * each one is, which group it belongs to, where it sits in the request flow, and
 * how its figures read. Plain functions so every rule can be tested without
 * mounting a page.
 */

/**
 * The four health states, as the status kinds the design system paints:
 *
 *   danger   Down           the process is not answering
 *   warn     Degraded       answering, but not ready (its own `reason` says why)
 *   ok       Healthy        answering and ready
 *   neutral  Not monitored  the Dashboard has no readiness probe for it
 *
 * The last one is the point. The Dashboard reports a service it has not probed
 * as `ready: false, reason: "not probed"` (or "not probed yet" before the first
 * probe finishes). That is "we do not know", not "something is wrong", so it must
 * never be amber: six of thirteen healthy-looking services read as problems when
 * it was.
 */
export function serviceHealth(service: ServiceOverview): StatusKind {
  if (isNotProbed(service)) return 'neutral'
  if (!service.up) return 'danger'
  if (!service.ready) return 'warn'
  return 'ok'
}

/** The Dashboard's own words for "nobody probes this". */
export function isNotProbed(service: ServiceOverview): boolean {
  return !service.ready && /^not probed\b/i.test(service.reason.trim())
}

export interface HealthCounts {
  healthy: number
  degraded: number
  down: number
  notMonitored: number
}

export function countHealth(services: readonly ServiceOverview[]): HealthCounts {
  const counts: HealthCounts = { healthy: 0, degraded: 0, down: 0, notMonitored: 0 }
  for (const service of services) {
    const health = serviceHealth(service)
    if (health === 'ok') counts.healthy += 1
    else if (health === 'warn') counts.degraded += 1
    else if (health === 'danger') counts.down += 1
    else counts.notMonitored += 1
  }
  return counts
}

/**
 * The observability stack: the things that watch the game rather than run it.
 * Alert on the game services, investigate with these, so they are collapsed.
 */
const OBSERVABILITY =
  /^(alloy|cadvisor|loki|promtail|tempo|grafana|prometheus|alertmanager|otel.*|.*[_-]exporter)$/i

export function isObservability(name: string): boolean {
  return OBSERVABILITY.test(name)
}

/**
 * Game services in request-flow order: a request meets the gateway first, then
 * auth and session, then the services that do the work, then the tooling. A name
 * this list does not know goes after the known ones, alphabetically, so a new
 * service still appears without anyone editing this file.
 */
export const REQUEST_FLOW: readonly string[] = [
  'gateway',
  'gateway_dev',
  'auth',
  'admin-auth',
  'session',
  'matchmaker',
  'lobby',
  'presence',
  'economy',
  'chat',
  'voice',
  'config',
  'patch',
  'dashboard',
  'allocator',
  'ops',
  'telemetry',
]

export function flowRank(name: string): number {
  const index = REQUEST_FLOW.indexOf(name)
  return index === -1 ? REQUEST_FLOW.length : index
}

export function byRequestFlow(a: ServiceOverview, b: ServiceOverview): number {
  return flowRank(a.name) - flowRank(b.name) || a.name.localeCompare(b.name)
}

export interface Groups {
  game: ServiceOverview[]
  observability: ServiceOverview[]
}

export function groupServices(services: readonly ServiceOverview[]): Groups {
  const ordered = [...services].sort(byRequestFlow)
  return {
    game: ordered.filter((service) => !isObservability(service.name)),
    observability: ordered.filter((service) => isObservability(service.name)),
  }
}

/** "6 services · all running", or what is wrong with them. */
export function observabilitySummary(services: readonly ServiceOverview[]): string {
  const noun = services.length === 1 ? 'service' : 'services'
  const counts = countHealth(services)
  const trouble: string[] = []
  if (counts.down > 0) trouble.push(`${counts.down} down`)
  if (counts.degraded > 0) trouble.push(`${counts.degraded} degraded`)
  if (counts.notMonitored > 0) trouble.push(`${counts.notMonitored} not monitored`)
  return trouble.length === 0
    ? `${services.length} ${noun} · all running`
    : `${services.length} ${noun} · ${trouble.join(', ')}`
}

/* ---------------------------------------------------------------------------
 * Reading a row's figures. Units are always there; "no data" is words, not dashes.
 * ------------------------------------------------------------------------- */

export type RowTraffic =
  | { kind: 'not-collected' }
  | { kind: 'idle' }
  | {
      kind: 'traffic'
      rate: string
      errors: string
      errorLevel: 'none' | 'warn' | 'danger'
      latency: string
    }

/** Below this a rate is "no traffic": the Dashboard's window is five minutes. */
const IDLE_RPS = 0.005

export function rowTraffic(service: ServiceOverview): RowTraffic {
  if (service.rps === null && service.errorRatio === null && service.p95Ms === null) {
    return { kind: 'not-collected' }
  }
  if (service.rps !== null && service.rps < IDLE_RPS) return { kind: 'idle' }
  return {
    kind: 'traffic',
    rate: service.rps === null ? 'rate not measured' : formatRate(service.rps),
    errors: formatErrors(service.errorRatio),
    errorLevel: errorLevel(service.errorRatio),
    latency: service.p95Ms === null ? 'p95 not measured' : `p95 ${formatLatency(service.p95Ms)}`,
  }
}

export function formatRate(rps: number): string {
  if (rps >= 100) return `${Math.round(rps)} req/s`
  return `${rps.toFixed(1)} req/s`
}

export function formatLatency(ms: number): string {
  if (ms >= 1000) return `${(ms / 1000).toFixed(1)} s`
  return `${Math.round(ms)} ms`
}

export function formatErrors(ratio: number | null): string {
  if (ratio === null) return 'errors not measured'
  if (ratio === 0) return '0 errors'
  const percent = ratio * 100
  return `${percent < 0.1 ? '<0.1' : percent.toFixed(1)}% errors`
}

/** Errors are coloured only above a threshold, so a trickle does not shout. */
export function errorLevel(ratio: number | null): 'none' | 'warn' | 'danger' {
  if (ratio === null) return 'none'
  if (ratio >= 0.05) return 'danger'
  if (ratio >= 0.01) return 'warn'
  return 'none'
}

/** Sum of a request-rate series' columns per point, a gap where every column has one. */
export function sumSeries(
  series: readonly { values: readonly (number | null)[] }[],
): (number | null)[] {
  const length = Math.max(0, ...series.map((column) => column.values.length))
  const out: (number | null)[] = []
  for (let index = 0; index < length; index += 1) {
    let total = 0
    let seen = false
    for (const column of series) {
      const value = column.values[index]
      if (value !== null && value !== undefined) {
        total += value
        seen = true
      }
    }
    out.push(seen ? total : null)
  }
  return out
}
