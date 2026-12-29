import { isRecord } from '@/api/shape'
import {
  ANNOUNCEMENT_BODY_MAX,
  ANNOUNCEMENT_TITLE_MAX,
  ANNOUNCEMENTS_NAMESPACE,
  ANNOUNCEMENTS_POINTER,
} from '@/config/presets/announcements'

/**
 * An announcement as the `announcements` namespace holds it, and what a player is shown.
 *
 * The record is exactly the preset's schema (`src/config/presets/announcements.ts`), and
 * the limits come from there rather than being typed again, so this module cannot drift from
 * what the namespace's schema accepts. What the schema cannot say lives here: a window that
 * ends before it starts, two rows claiming the same language of one announcement, and the
 * rule a game applies to decide which rows a player sees (docs/reference/namespace-presets.md,
 * "What your game does with it").
 *
 * The title is plain text. The body is plain text or the small HTML subset games render
 * (src/announcements/html.ts, docs/reference/namespace-presets.md): the form accepts it, previews
 * it as the game draws it, and notes what the game would drop or ignore rather than refusing the
 * row, so one body with an unsupported tag never blocks saving every other announcement.
 */

export const NAMESPACE = ANNOUNCEMENTS_NAMESPACE
export const POINTER = ANNOUNCEMENTS_POINTER
export const TITLE_MAX = ANNOUNCEMENT_TITLE_MAX
export const BODY_MAX = ANNOUNCEMENT_BODY_MAX
export const ORDER_MAX = 9999
export const DEFAULT_ORDER = 100

/** The schema's `id` and `locale` patterns. */
export const ID_PATTERN = /^[a-z0-9][a-z0-9-]{0,47}$/
export const LOCALE_PATTERN = /^[a-z]{2,3}(-[A-Za-z0-9]{1,8})*$/

/** One row of the document, in the schema's own spelling. */
export interface WireAnnouncement {
  id: string
  locale: string
  title: string
  body: string
  published: boolean
  /** RFC 3339, or null for no start. */
  starts_at: string | null
  /** RFC 3339, or null for no end. */
  ends_at: string | null
  order: number
}

export function blankAnnouncement(): WireAnnouncement {
  return {
    id: '',
    locale: 'en',
    title: '',
    body: '',
    published: false,
    starts_at: null,
    ends_at: null,
    order: DEFAULT_ORDER,
  }
}

function text(value: unknown): string {
  return typeof value === 'string' ? value : ''
}

function when(value: unknown): string | null {
  return typeof value === 'string' && value !== '' ? value : null
}

/**
 * The rows of a document. A row that is not an object is skipped, and a missing field takes
 * the schema's default, so a draft written by hand still opens on this page rather than
 * failing it.
 */
export function announcementsOf(document: unknown): WireAnnouncement[] {
  if (!isRecord(document) || !Array.isArray(document.announcements)) return []
  return document.announcements.filter(isRecord).map((row) => ({
    id: text(row.id),
    locale: text(row.locale),
    title: text(row.title),
    body: text(row.body),
    published: row.published === true,
    starts_at: when(row.starts_at),
    ends_at: when(row.ends_at),
    order: typeof row.order === 'number' ? row.order : DEFAULT_ORDER,
  }))
}

/** The document for these rows. The namespace's schema allows no other member. */
export function withAnnouncements(rows: WireAnnouncement[]): { announcements: WireAnnouncement[] } {
  return { announcements: rows.map((row) => ({ ...row })) }
}

// ---------------------------------------------------------------------------
// Validation
// ---------------------------------------------------------------------------

export type RowErrors = Partial<Record<keyof WireAnnouncement | 'window', string>>

/** Text that opens or closes a tag: `<b>`, `</p>`, `<a href=...`. A lone `<` or `<3` is not one. */
const TAG_LIKE = /<\/?[A-Za-z][^>]*>?/

/** Whether text looks like markup. A title is shown literally, so the form refuses tags in it. */
export function looksLikeHtml(body: string): boolean {
  return TAG_LIKE.test(body)
}

/**
 * Every problem with a row, by field. `others` are the document's other rows, so the same
 * language of one announcement cannot be written twice: the game would have two answers.
 */
export function rowErrors(row: WireAnnouncement, others: WireAnnouncement[]): RowErrors {
  const errors: RowErrors = {}

  if (!ID_PATTERN.test(row.id)) {
    errors.id =
      'Use lower case letters, digits and dashes, starting with a letter or digit (48 at most).'
  }
  if (!LOCALE_PATTERN.test(row.locale)) {
    errors.locale = 'Use a lower case language tag such as en, ja or pt-BR.'
  } else if (others.some((other) => other.id === row.id && other.locale === row.locale)) {
    errors.locale = `${row.id} already has a ${row.locale} row.`
  }

  const title = row.title.trim()
  if (title === '') errors.title = 'Give it a title.'
  else if (title.length > TITLE_MAX) errors.title = `Keep the title to ${TITLE_MAX} characters.`
  else if (looksLikeHtml(title)) errors.title = 'The title is plain text: remove the tags.'

  const body = row.body.trim()
  if (body === '') errors.body = 'Write the announcement.'
  else if (body.length > BODY_MAX) errors.body = `Keep the body to ${BODY_MAX} characters.`

  if (!Number.isInteger(row.order) || row.order < 0 || row.order > ORDER_MAX) {
    errors.order = `Use a whole number from 0 to ${ORDER_MAX}.`
  }

  if (row.starts_at !== null && Number.isNaN(Date.parse(row.starts_at))) {
    errors.starts_at = 'That is not a date and time.'
  }
  if (row.ends_at !== null && Number.isNaN(Date.parse(row.ends_at))) {
    errors.ends_at = 'That is not a date and time.'
  }
  if (
    errors.starts_at === undefined &&
    errors.ends_at === undefined &&
    row.starts_at !== null &&
    row.ends_at !== null &&
    Date.parse(row.ends_at) <= Date.parse(row.starts_at)
  ) {
    errors.window = 'It must end after it starts.'
  }

  return errors
}

/** Whether a row has no problem. */
export function rowValid(row: WireAnnouncement, others: WireAnnouncement[]): boolean {
  return Object.keys(rowErrors(row, others)).length === 0
}

// ---------------------------------------------------------------------------
// What a player sees
// ---------------------------------------------------------------------------

/** Where a row is in its life at a moment. */
export type Standing = 'draft' | 'scheduled' | 'live' | 'expired'

/**
 * `draft` is a row not marked published; `scheduled` one that has not started; `expired`
 * one whose window is over. An end is exclusive, as the game treats it: at the end, it is gone.
 */
export function standing(row: WireAnnouncement, at: Date): Standing {
  if (!row.published) return 'draft'
  const now = at.getTime()
  if (row.starts_at !== null && Date.parse(row.starts_at) > now) return 'scheduled'
  if (row.ends_at !== null && Date.parse(row.ends_at) <= now) return 'expired'
  return 'live'
}

/** The primary language subtag: `pt` for `pt-BR`. */
function primary(locale: string): string {
  return locale.toLowerCase().split('-')[0]
}

/**
 * The announcements a player in `locale` is shown at `at`: for each id, its live row in the
 * player's language (exact, then the same primary language), else in `fallback`; sorted by
 * `order`, then by start. The rule a game applies, restated so the preview and the docs say
 * the same thing.
 */
export function feedAt(
  rows: WireAnnouncement[],
  at: Date,
  locale: string,
  fallback = 'en',
): WireAnnouncement[] {
  const live = rows.filter((row) => standing(row, at) === 'live')
  const byId = new Map<string, WireAnnouncement[]>()
  for (const row of live) byId.set(row.id, [...(byId.get(row.id) ?? []), row])

  const want = locale.trim().toLowerCase()
  const shown: WireAnnouncement[] = []
  for (const group of byId.values()) {
    const pick =
      group.find((row) => row.locale.toLowerCase() === want) ??
      group.find((row) => primary(row.locale) === primary(want)) ??
      group.find((row) => row.locale.toLowerCase() === fallback.toLowerCase())
    if (pick !== undefined) shown.push(pick)
  }

  return shown.sort((a, b) => {
    if (a.order !== b.order) return a.order - b.order
    return (a.starts_at ?? '').localeCompare(b.starts_at ?? '')
  })
}

/** The reason a row is not shown at `at`, in words, or null when it is shown. */
export function hiddenReason(row: WireAnnouncement, at: Date): string | null {
  switch (standing(row, at)) {
    case 'draft':
      return 'It is a draft: not marked published.'
    case 'scheduled':
      return 'It has not started yet.'
    case 'expired':
      return 'Its window is over.'
    default:
      return null
  }
}

export interface Boundary {
  /** RFC 3339. */
  at: string
  /** `starts` or `ends`. */
  kind: 'starts' | 'ends'
  title: string
  id: string
}

/**
 * Every moment something changes for a player: a published row starting or ending. They
 * are the useful times to preview, because between them the feed does not move. Sorted by
 * time; a start is listed before an end at the same instant.
 */
export function boundaries(rows: WireAnnouncement[]): Boundary[] {
  const out: Boundary[] = []
  for (const row of rows) {
    if (!row.published) continue
    if (row.starts_at !== null && !Number.isNaN(Date.parse(row.starts_at))) {
      out.push({ at: row.starts_at, kind: 'starts', title: row.title, id: row.id })
    }
    if (row.ends_at !== null && !Number.isNaN(Date.parse(row.ends_at))) {
      out.push({ at: row.ends_at, kind: 'ends', title: row.title, id: row.id })
    }
  }
  return out.sort((a, b) => {
    const delta = Date.parse(a.at) - Date.parse(b.at)
    return delta !== 0 ? delta : a.kind === b.kind ? 0 : a.kind === 'starts' ? -1 : 1
  })
}
