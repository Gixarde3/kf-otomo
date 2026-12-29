/**
 * Types shared by the design-system primitives.
 *
 * They live in a plain module rather than in one of the SFCs so that a component
 * (and a consumer importing from `@/components/ui`) can name them without
 * pulling a second component's compiled script in.
 */

/** The status roles the design system paints with. */
export type StatusKind = 'ok' | 'warn' | 'danger' | 'info' | 'neutral'

/**
 * The four health states, in the words an operator reads. `ok`, `warn`, `danger`
 * and `neutral` map to Healthy, Degraded, Down and Not monitored; `info` is a
 * note rather than a health state. Amber is only ever Degraded or a real
 * warning: a service nobody probes is Not monitored (grey, hollow), never amber.
 */
export const STATUS_LABELS: Record<StatusKind, string> = {
  ok: 'Healthy',
  warn: 'Degraded',
  danger: 'Down',
  neutral: 'Not monitored',
  info: 'Note',
}

/** One column of a `DataTable`. */
export interface DataTableColumn {
  /** The row property to render by default, and the stem of the cell slot name. */
  key: string
  label: string
  align?: 'start' | 'center' | 'end'
  /** Any CSS width, e.g. `12rem` or `80px`. */
  width?: string
  /** Render the default cell in monospace: ids, codes, pointers. */
  mono?: boolean
}
