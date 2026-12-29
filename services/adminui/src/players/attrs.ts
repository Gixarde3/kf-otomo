import type { AttrSpec, ItemAttrs } from '@/api/economy'
import { formatAmount, formatRelative, formatTime } from '@/players/format'

/**
 * Rendering an item's attributes from the declared set, and nothing else. No attribute is
 * named here: the names, types and bounds come from the staff player read's `item_attrs`.
 */

export interface AttrLine {
  name: string
  /** The value formatted by its type: a number with separators, or a local date. */
  text: string
  /** "in 2 hours" for a timestamp; empty for anything else. */
  relative: string
  /** "min 0 · max 50" when the declaration has bounds; empty otherwise. */
  hint: string
  description: string
  /** Held by the item but not in the declared set any more. */
  undeclared: boolean
}

export function boundsHint(spec: AttrSpec): string {
  const parts: string[] = []
  if (spec.min !== null) parts.push(`min ${formatAmount(spec.min)}`)
  if (spec.max !== null) parts.push(`max ${formatAmount(spec.max)}`)
  return parts.join(' · ')
}

function plain(value: unknown): string {
  return typeof value === 'string' ? value : JSON.stringify(value)
}

/**
 * One line per attribute the item holds: declared ones first, in the declared order, then
 * any it holds that are no longer declared (sorted by name). An attribute declared but not
 * held by this item has no line: the item has nothing set there.
 */
export function attrLines(
  attrs: ItemAttrs,
  declared: AttrSpec[],
  now: number = Date.now(),
): AttrLine[] {
  const lines: AttrLine[] = []
  const seen = new Set<string>()
  for (const spec of declared) {
    if (!(spec.name in attrs)) continue
    seen.add(spec.name)
    const value = attrs[spec.name]
    let text = plain(value)
    let relative = ''
    if (spec.type === 'integer' && typeof value === 'number') text = formatAmount(value)
    if (
      spec.type === 'timestamp' &&
      typeof value === 'string' &&
      !Number.isNaN(Date.parse(value))
    ) {
      text = formatTime(value)
      relative = formatRelative(value, now)
    }
    lines.push({
      name: spec.name,
      text,
      relative,
      hint: spec.type === 'integer' ? boundsHint(spec) : '',
      description: spec.description,
      undeclared: false,
    })
  }
  for (const name of Object.keys(attrs).sort()) {
    if (seen.has(name)) continue
    lines.push({
      name,
      text: plain(attrs[name]),
      relative: '',
      hint: '',
      description: '',
      undeclared: true,
    })
  }
  return lines
}
