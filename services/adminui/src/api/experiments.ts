import { request } from '@/api/client'
import { bool, isRecord, num, objectIn, recordsIn, str } from '@/api/shape'

/**
 * The experiments client, coded against Session's `internal/api/experiments.go` (the list) and
 * `internal/experiments/results.go` (the results). Both are viewer reads under
 * `/api/admin/session/`, the prefix gateway_dev forwards unstripped.
 *
 * Every number on the results page comes from Session's stats package (design/37 §6). This
 * module reads them; it computes nothing, so the page cannot disagree with the agent tools that
 * return the same body.
 */

const BASE = '/api/admin/session/experiments'

export interface ExperimentVariant {
  id: string
  weight: number
  description: string
}

export interface ExperimentSummary {
  id: string
  description: string
  /** `scheduled`, `running` or `ended`. */
  status: string
  startsAt: string
  endsAt: string
  primaryMetric: string
  metrics: string[]
  variants: ExperimentVariant[]
  targets: string[]
}

export interface Interval {
  low: number
  high: number
}

export interface SequentialLook {
  difference: number
  pValue: number
  interval: Interval
  reject: boolean
}

export interface Comparison {
  variant: string
  control: string
  difference: number
  relative: number
  interval: Interval
  pValue: number
  significant: boolean
  sequential: SequentialLook | null
  error: string
}

export interface VariantValue {
  variant: string
  n: number
  value: number
  stdDev: number
}

export interface SampleSize {
  neededPerVariant: number
  smallestVariantN: number
  reached: boolean
}

export interface MetricResult {
  metric: string
  kind: 'proportion' | 'mean' | string
  primary: boolean
  variants: VariantValue[]
  comparisons: Comparison[]
  sampleSize: SampleSize | null
}

export interface SRM {
  chiSquare: number
  df: number
  pValue: number
  mismatch: boolean
}

export interface ExperimentResults {
  experiment: string
  status: string
  computedThrough: string
  decision: string
  decisionReason: string
  enrollment: { variant: string; weight: number; enrolled: number }[]
  srm: SRM | null
  metrics: MetricResult[]
}

/** The objects of a nested list, or none when the member is missing. */
function rows(value: unknown): Record<string, unknown>[] {
  return Array.isArray(value) ? value.filter(isRecord) : []
}

function interval(value: unknown): Interval {
  const v = isRecord(value) ? value : {}
  return { low: num(v.low), high: num(v.high) }
}

/** The definitions in force, in the document's order. */
export async function listExperiments(signal?: AbortSignal): Promise<ExperimentSummary[]> {
  const body = objectIn(await request<unknown>(BASE, { signal }), BASE)
  return recordsIn(body, 'experiments', BASE).map((e) => ({
    id: str(e.id),
    description: str(e.description),
    status: str(e.status),
    startsAt: str(e.starts_at),
    endsAt: str(e.ends_at),
    primaryMetric: str(e.primary_metric),
    metrics: Array.isArray(e.metrics) ? e.metrics.map((m) => str(m)) : [],
    variants: rows(e.variants).map((v) => ({
      id: str(v.id),
      weight: num(v.weight),
      description: str(v.description),
    })),
    targets: Array.isArray(e.targets) ? e.targets.map((t) => str(t)) : [],
  }))
}

/** One experiment's computed results. */
export async function getExperimentResults(
  id: string,
  signal?: AbortSignal,
): Promise<ExperimentResults> {
  const path = `${BASE}/${encodeURIComponent(id)}/results`
  const b = objectIn(await request<unknown>(path, { signal }), path)
  const srm = isRecord(b.srm)
    ? {
        chiSquare: num(b.srm.chi_square),
        df: num(b.srm.df),
        pValue: num(b.srm.p_value),
        mismatch: bool(b.srm.mismatch),
      }
    : null
  return {
    experiment: str(b.experiment),
    status: str(b.status),
    computedThrough: str(b.computed_through),
    decision: str(b.decision),
    decisionReason: str(b.decision_reason),
    enrollment: rows(b.enrollment).map((e) => ({
      variant: str(e.variant),
      weight: num(e.weight),
      enrolled: num(e.enrolled),
    })),
    srm,
    metrics: rows(b.metrics).map((m) => ({
      metric: str(m.metric),
      kind: str(m.kind),
      primary: bool(m.primary),
      variants: rows(m.variants).map((v) => ({
        variant: str(v.variant),
        n: num(v.n),
        value: num(v.value),
        stdDev: num(v.std_dev),
      })),
      comparisons: rows(m.comparisons).map((c) => ({
        variant: str(c.variant),
        control: str(c.control),
        difference: num(c.difference),
        relative: num(c.relative),
        interval: interval(c.interval),
        pValue: num(c.p_value),
        significant: bool(c.significant),
        sequential: isRecord(c.sequential)
          ? {
              difference: num(c.sequential.difference),
              pValue: num(c.sequential.p_value),
              interval: interval(c.sequential.interval),
              reject: bool(c.sequential.reject),
            }
          : null,
        error: str(c.error),
      })),
      sampleSize: isRecord(m.sample_size)
        ? {
            neededPerVariant: num(m.sample_size.needed_per_variant),
            smallestVariantN: num(m.sample_size.smallest_variant_n),
            reached: bool(m.sample_size.reached),
          }
        : null,
    })),
  }
}

/** What each decision tells a person to do, in a heading. */
export const DECISION_LABELS: Record<string, string> = {
  no_data: 'No data yet',
  do_not_read: 'Do not read: the split is broken',
  stop_early: 'Conclusive early',
  read_results: 'Ready to read',
  keep_running: 'Keep running',
  underpowered: 'Ended underpowered',
}

/** The badge status of a decision. */
export function decisionStatus(decision: string): 'ok' | 'warn' | 'danger' | 'neutral' {
  switch (decision) {
    case 'do_not_read':
      return 'danger'
    case 'underpowered':
      return 'warn'
    case 'stop_early':
    case 'read_results':
      return 'ok'
    default:
      return 'neutral'
  }
}

/** A metric value as people read it: a rate as a percentage, a mean to two places. */
export function formatValue(kind: string, value: number): string {
  if (kind === 'proportion') return `${(value * 100).toFixed(1)}%`
  return value.toFixed(2)
}

/** A difference in the metric's unit: percentage points for a rate. */
export function formatDifference(kind: string, value: number): string {
  const sign = value > 0 ? '+' : ''
  if (kind === 'proportion') return `${sign}${(value * 100).toFixed(1)} pts`
  return `${sign}${value.toFixed(2)}`
}

/** A p-value, never shown as exactly 0. */
export function formatP(p: number): string {
  if (p < 0.0001) return '< 0.0001'
  return p.toFixed(4)
}
