import {
  EDIT_LOCALE,
  EXEMPT_MAX,
  MESSAGE_MAX,
  REASON_MAX,
  TITLE_MAX,
  type MaintenanceMode,
  type MaintenanceState,
  type MaintenanceUpdate,
} from '@/api/ops'

/**
 * The maintenance form's values, its validation and the body it saves.
 *
 * Kept out of the component because it is the part worth testing on its own: the
 * rules below are the service's rules, restated so a person sees a problem under the
 * field instead of a 400 from the API, and a mismatch between the two is a bug either
 * in this file or in `services/ops/internal/api/maintenance.go` — not in a template.
 *
 * Every rule here is one the service also enforces. A rule only this file had would
 * let the form save something the service refuses for a reason the screen cannot
 * explain; a rule only the service had would spend a round trip on a typo.
 */

export interface MaintenanceForm {
  mode: MaintenanceMode
  /** The title in the console's locale. Other locales are carried separately. */
  title: string
  /** The message in the console's locale. */
  message: string
  /**
   * The IANA zone the two times below are written in. It is the person's way of typing a
   * time, not part of the record: the service stores the UTC instant, and the page shows
   * that instant under the fields so nobody has to take the conversion on trust.
   */
  timeZone: string
  /** `datetime-local` text (`YYYY-MM-DDTHH:MM`) in `timeZone`, or '' for no schedule. */
  startsAt: string
  endsAt: string
  blockLogin: boolean
  warnLeadSeconds: number
  /** Route classes that keep working while the gate is on. */
  exemptions: string[]
  /** The note the audit trail keeps. Optional. */
  reason: string
}

/** A field's problem, or null. Keys are the form's own field names. */
export type MaintenanceErrors = Partial<Record<keyof MaintenanceForm | 'schedule', string | null>>

/** The parts of a record this form does not edit, carried through a save untouched. */
export interface MaintenanceCarried {
  title: Record<string, string>
  message: Record<string, string>
  /** The notice the window already carries, so editing the same window keeps its id. */
  noticeId: string | null
}

// ---------------------------------------------------------------------------
// Time zones
// ---------------------------------------------------------------------------

/** The zone this browser is in, which is where a person's evening is by default. */
export function browserZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'
  } catch {
    return 'UTC'
  }
}

/** Whether `zone` is one the runtime knows. An unknown zone would throw on first use. */
export function isKnownZone(zone: string): boolean {
  try {
    new Intl.DateTimeFormat('en-US', { timeZone: zone })
    return true
  } catch {
    return false
  }
}

/** The zones offered first: where the team works, plus UTC, which is what is saved. */
const COMMON_ZONES = [
  'UTC',
  'Asia/Singapore',
  'Asia/Tokyo',
  'Asia/Seoul',
  'Australia/Sydney',
  'Europe/London',
  'Europe/Paris',
  'America/New_York',
  'America/Chicago',
  'America/Los_Angeles',
]

/** The picker's zones: this browser's own first, then the common ones, each once. */
export function zoneChoices(current: string): string[] {
  const seen = new Set<string>()
  const out: string[] = []
  for (const zone of [current, browserZone(), ...COMMON_ZONES]) {
    if (zone !== '' && !seen.has(zone) && isKnownZone(zone)) {
      seen.add(zone)
      out.push(zone)
    }
  }
  return out
}

interface Wall {
  year: number
  month: number
  day: number
  hour: number
  minute: number
}

/** The wall clock `zone` shows at `instant`. */
function wallIn(instant: Date, zone: string): Wall {
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone: zone,
    hourCycle: 'h23',
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  }).formatToParts(instant)
  const pick = (type: string): number => Number(parts.find((part) => part.type === type)?.value)
  return {
    year: pick('year'),
    month: pick('month'),
    day: pick('day'),
    hour: pick('hour'),
    minute: pick('minute'),
  }
}

/** How far `zone` is ahead of UTC at `instant`, in minutes. */
function offsetMinutes(instant: Date, zone: string): number {
  const wall = wallIn(instant, zone)
  const asIfUtc = Date.UTC(wall.year, wall.month - 1, wall.day, wall.hour, wall.minute)
  const truncated = Math.floor(instant.getTime() / 60000) * 60000
  return (asIfUtc - truncated) / 60000
}

const LOCAL_PATTERN = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})/

/**
 * A wall-clock time in `zone` as the UTC instant it is, or null for text that is not a
 * time. Daylight saving is resolved by asking the zone for its offset at the guess and
 * again at the corrected guess, which is right on either side of a change.
 */
export function toIsoIn(local: string, zone: string): string | null {
  const match = LOCAL_PATTERN.exec(local.trim())
  if (match === null || !isKnownZone(zone)) return null
  const [year, month, day, hour, minute] = match.slice(1).map(Number)
  const asIfUtc = Date.UTC(year, month - 1, day, hour, minute)
  const first = offsetMinutes(new Date(asIfUtc), zone)
  let instant = asIfUtc - first * 60000
  const second = offsetMinutes(new Date(instant), zone)
  if (second !== first) instant = asIfUtc - second * 60000
  const when = new Date(instant)
  return Number.isNaN(when.getTime()) ? null : when.toISOString()
}

/** The inverse: a stored instant as the wall-clock text a person in `zone` would type. */
export function toLocalIn(iso: string | null, zone: string): string {
  if (iso === null || iso === '') return ''
  const when = new Date(iso)
  if (Number.isNaN(when.getTime()) || !isKnownZone(zone)) return ''
  const wall = wallIn(when, zone)
  const pad = (value: number, width = 2): string => String(value).padStart(width, '0')
  return `${pad(wall.year, 4)}-${pad(wall.month)}-${pad(wall.day)}T${pad(wall.hour)}:${pad(wall.minute)}`
}

/** The UTC value that will be saved for a time written in `zone`, as `YYYY-MM-DD HH:MM UTC`. */
export function utcLabel(local: string, zone: string): string {
  const iso = toIsoIn(local, zone)
  return iso === null ? '' : `${iso.slice(0, 10)} ${iso.slice(11, 16)} UTC`
}

/**
 * The form with its times rewritten for another zone. The instants do not move: what
 * changes is how they are written, so switching zone to double-check a window never edits it.
 */
export function withZone(form: MaintenanceForm, zone: string): MaintenanceForm {
  if (zone === form.timeZone || !isKnownZone(zone)) return form
  const move = (local: string): string => {
    const iso = toIsoIn(local, form.timeZone)
    return iso === null ? local : toLocalIn(iso, zone)
  }
  return { ...form, timeZone: zone, startsAt: move(form.startsAt), endsAt: move(form.endsAt) }
}

/**
 * `datetime-local` wants `YYYY-MM-DDTHH:MM`, in the browser's zone. An RFC 3339
 * timestamp from the service is converted rather than truncated: the window is a
 * human's local evening, and showing it three hours off would make a schedule look
 * like a mistake.
 */
export function toLocalInput(iso: string | null): string {
  return toLocalIn(iso, browserZone())
}

/** The inverse, for the save body: '' stays absent, and a local time becomes UTC. */
export function toIso(local: string): string | null {
  if (local.trim() === '') return null
  return toIsoIn(local, browserZone())
}

// ---------------------------------------------------------------------------
// The record and the form
// ---------------------------------------------------------------------------

/** Renders a record as the form's values, keeping the parts it cannot show. */
export function formFrom(state: MaintenanceState, zone: string = browserZone()): MaintenanceForm {
  return {
    mode: state.mode,
    title: state.title[EDIT_LOCALE] ?? '',
    message: state.message[EDIT_LOCALE] ?? '',
    timeZone: zone,
    startsAt: toLocalIn(state.startsAt, zone),
    endsAt: toLocalIn(state.endsAt, zone),
    blockLogin: state.blockLogin,
    warnLeadSeconds: state.warnLeadSeconds,
    exemptions: [...state.exemptClasses].sort(),
    reason: '',
  }
}

/** The parts of a record the form does not edit, so a save does not reset them. */
export function carriedFrom(state: MaintenanceState): MaintenanceCarried {
  return { title: state.title, message: state.message, noticeId: state.noticeId }
}

const MINUTE = 60_000
/** R20: a window is at most a day long. */
const MAX_WINDOW_MS = 24 * 60 * MINUTE
/** R20: a window that ended less than a minute ago still counts as current. */
const PAST_SLACK_MS = MINUTE

/**
 * Every problem with these values, so a person fixes the form in one pass. The
 * schedule is checked as a pair because half a window is not a window.
 *
 * `now` is a parameter so a test can say what time it is; the page passes the real one.
 */
export function errorsFor(form: MaintenanceForm, now: Date = new Date()): MaintenanceErrors {
  const errors: MaintenanceErrors = {}
  const message = form.message.trim()
  const title = form.title.trim()

  if (form.mode !== 'off' && message === '') {
    errors.message = 'Say something: players see this while the game is closed.'
  } else if (message.length > MESSAGE_MAX) {
    errors.message = `Keep the message to ${MESSAGE_MAX} characters.`
  }

  if (title.length > TITLE_MAX) {
    errors.title = `Keep the title to ${TITLE_MAX} characters.`
  }

  errors.schedule = scheduleError(form, now)

  if (
    !Number.isInteger(form.warnLeadSeconds) ||
    form.warnLeadSeconds < 0 ||
    form.warnLeadSeconds > 3600
  ) {
    errors.warnLeadSeconds = 'Choose a lead time between 0 and 3600 seconds.'
  }

  if (form.exemptions.length > EXEMPT_MAX) {
    errors.exemptions = `At most ${EXEMPT_MAX} route classes.`
  }

  if (form.reason.length > REASON_MAX) {
    errors.reason = `Keep the note to ${REASON_MAX} characters.`
  }

  return errors
}

function scheduleError(form: MaintenanceForm, now: Date): string | null {
  const startText = form.startsAt.trim()
  const endText = form.endsAt.trim()
  if (startText === '' && endText === '') return null
  if (startText === '') return 'Choose when maintenance starts, or clear the end.'
  if (endText === '') return 'Choose when maintenance ends, or clear the start.'
  const from = toIsoIn(startText, form.timeZone)
  const to = toIsoIn(endText, form.timeZone)
  if (from === null || to === null) return 'Enter the times as a date and a time.'
  const start = new Date(from).getTime()
  const end = new Date(to).getTime()
  if (end <= start) return 'It must end after it starts.'
  if (end - start > MAX_WINDOW_MS) return 'A window can last at most 24 hours.'
  if (end <= now.getTime() - PAST_SLACK_MS)
    return 'That window is already over. Choose a later one.'
  return null
}

/** Whether anything is worth saving. A no-op save would still write an audit row. */
export function hasChanges(form: MaintenanceForm, state: MaintenanceState): boolean {
  if (form.reason.trim() !== '') return true
  const initial = formFrom(state, form.timeZone)
  // Compared in the form's own zone, so switching zones to read a window is not an edit.
  const same: (keyof MaintenanceForm)[] = [
    'mode',
    'title',
    'message',
    'startsAt',
    'endsAt',
    'blockLogin',
    'warnLeadSeconds',
  ]
  if (same.some((key) => String(form[key]) !== String(initial[key]))) return true
  return [...form.exemptions].sort().join(',') !== initial.exemptions.join(',')
}

const RANK: Record<MaintenanceMode, number> = { off: 0, warning: 1, hard: 2 }

/**
 * Whether saving this closes more of the game than the record does now: off to warning
 * or hard, warning to hard, or new logins newly refused. Only such a save needs a
 * preview behind it; loosening never does, so an incident is never slowed.
 */
export function closesMore(state: MaintenanceState, form: MaintenanceForm): boolean {
  return RANK[form.mode] > RANK[state.mode] || (form.blockLogin && !state.blockLogin)
}

/** The write classes the form would newly exempt, which only an admin may do. */
export function newWriteExemptions(
  state: MaintenanceState,
  form: MaintenanceForm,
  writeClasses: readonly string[],
): string[] {
  return form.exemptions.filter(
    (name) => writeClasses.includes(name) && !state.exemptClasses.includes(name),
  )
}

/**
 * The save body. Everything the record has, because a save replaces it: the locales
 * the console does not show and the parts it does not edit are carried from the
 * record it loaded, with the console's locale replaced.
 */
export function payloadFrom(form: MaintenanceForm, carried: MaintenanceCarried): MaintenanceUpdate {
  const message = form.message.trim()
  const title = form.title.trim()

  const messages = { ...carried.message }
  // An empty string is the absence of text, not text: sending `""` would store a
  // locale whose value is blank and make the record's bytes depend on which form saved.
  if (message === '') delete messages[EDIT_LOCALE]
  else messages[EDIT_LOCALE] = message

  const titles = { ...carried.title }
  if (title === '') delete titles[EDIT_LOCALE]
  else titles[EDIT_LOCALE] = title

  const update: MaintenanceUpdate = {
    mode: form.mode,
    blockLogin: form.blockLogin,
    startsAt: form.startsAt.trim() === '' ? null : toIsoIn(form.startsAt, form.timeZone),
    endsAt: form.endsAt.trim() === '' ? null : toIsoIn(form.endsAt, form.timeZone),
    warnLeadSeconds: form.warnLeadSeconds,
    exemptClasses: [...form.exemptions].sort(),
    title: titles,
    message: messages,
  }
  const reason = form.reason.trim()
  if (reason !== '') update.reason = reason
  return update
}

/**
 * What a saved window does and when, in words, from the record the service stored.
 * "Effective" means what the enforcers act on: a warning begins `warnLeadSeconds` before
 * the start, and a window with no schedule is in force the moment it is saved.
 */
export function describeWindow(state: MaintenanceState, zone: string): string[] {
  if (state.mode === 'off') return ['The game is open. No window is in force.']
  const lines: string[] = []
  const at = (iso: string): string => `${toLocalIn(iso, zone).replace('T', ' ')} ${zone}`
  const closes = state.mode === 'hard' ? 'Players are blocked' : 'Players are warned'
  if (state.startsAt === null || state.endsAt === null) {
    lines.push(`${closes} from the moment it was saved, until someone turns it off.`)
    return lines
  }
  if (state.mode === 'hard' && state.warnLeadSeconds > 0) {
    const warnFrom = new Date(new Date(state.startsAt).getTime() - state.warnLeadSeconds * 1000)
    lines.push(`Players are warned from ${at(warnFrom.toISOString())}.`)
  }
  lines.push(`${closes} from ${at(state.startsAt)} until ${at(state.endsAt)}.`)
  return lines
}
