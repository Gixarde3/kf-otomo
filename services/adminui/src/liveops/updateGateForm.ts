import {
  GATE_MESSAGE_MAX,
  GATES_MAX,
  MIN_VERSION_PATTERN,
  PLATFORM_MAX,
  PLATFORM_PATTERN,
  REASON_MAX,
  STORE_URL_MAX,
  UPDATE_CHANNELS,
  type UpdateGate,
  type UpdateGateDocument,
} from '@/api/ops'

/**
 * The update gate form's values, its validation and the list it saves.
 *
 * The list is the document, so an edit here is an edit to one field of one gate and the
 * save sends all of them back. Kept out of the component because it is the part worth
 * testing on its own: every rule below is a rule `services/ops/internal/api/update_gate.go`
 * also enforces, restated so a person sees the problem under the field instead of a 400.
 * A mismatch between the two is a bug in one of those files, not in a template.
 *
 * Two things are deliberately not fields:
 *
 *  - the other locales of a message. The console edits `en` and carries the rest through
 *    a save untouched (`carriedMessage`), so saving a gate does not delete a translation
 *    the page never showed;
 *  - the channel list. It is the three channels Config publishes to, because a gate for a
 *    channel nobody serves would be a policy nothing reads.
 */

/** One gate as the form holds it: strings all the way down, because inputs are text. */
export interface GateRow {
  channel: UpdateGate['channel']
  platform: string
  minVersion: string
  /** '' for a gate with nowhere to send the player. */
  storeUrl: string
  /** The message in the console's locale. Other locales ride in `carriedMessage`. */
  message: string
  enforce: boolean
  /**
   * Locales the page does not edit, keyed by tag, from the document this row was loaded
   * from. A row the operator adds starts empty.
   */
  carriedMessage: Record<string, string>
}

/** A field's problem, or null. Keys are the row's own field names, plus the pair. */
export type GateErrors = Partial<
  Record<'channel' | 'platform' | 'minVersion' | 'storeUrl' | 'message' | 'pair', string | null>
>

/** The whole form: the list, and the note the audit trail keeps. */
export interface UpdateGateForm {
  gates: GateRow[]
  reason: string
}

/** The console's locale. The form edits this one and carries the others. */
export const EDIT_LOCALE = 'en'

/** How a row is named in a problem: `live/android`, or its position before it has both. */
export function gateLabel(row: GateRow, index: number): string {
  const channel = row.channel.trim()
  const platform = row.platform.trim()
  return channel !== '' && platform !== '' ? `${channel}/${platform}` : `gate ${index + 1}`
}

/** The key two gates collide on. */
export function gateKey(row: GateRow): string {
  return `${row.channel}\u0000${row.platform.trim().toLowerCase()}`
}

/** A row as the form holds it, from the document the service answered with. */
export function rowsFrom(document: UpdateGateDocument): GateRow[] {
  return document.gates.map((gate) => {
    const carried: Record<string, string> = {}
    for (const [tag, text] of Object.entries(gate.message)) {
      if (tag !== EDIT_LOCALE) carried[tag] = text
    }
    return {
      channel: gate.channel,
      platform: gate.platform,
      minVersion: gate.minVersion,
      storeUrl: gate.storeUrl ?? '',
      message: gate.message[EDIT_LOCALE] ?? '',
      enforce: gate.enforce,
      carriedMessage: carried,
    }
  })
}

/** A blank row, for the "add a gate" dialog. */
export function blankRow(): GateRow {
  return {
    channel: 'live',
    platform: '',
    minVersion: '',
    storeUrl: '',
    message: '',
    enforce: false,
    carriedMessage: {},
  }
}

/**
 * Every problem with one row, so a person fixes it in one pass.
 *
 * The duplicate check is part of a row's errors rather than a list of its own: a person
 * reads it under the field that made the pair collide, and the second of the two rows is
 * the one told, so the first is never blamed for the second.
 */
export function errorsFor(row: GateRow, gates: readonly GateRow[], index: number): GateErrors {
  const errors: GateErrors = {}

  if (!UPDATE_CHANNELS.includes(row.channel)) {
    errors.channel = 'Choose one of dev, staging or live.'
  }

  const platform = row.platform.trim()
  if (platform === '') {
    errors.platform = 'Name the platform the client reports, such as android.'
  } else if (!PLATFORM_PATTERN.test(platform)) {
    errors.platform = `Lower case letters, digits, - and _, at most ${PLATFORM_MAX} characters.`
  } else if (gates.findIndex((other) => gateKey(other) === gateKey(row)) !== index) {
    // Only the later of the two is told, so the first is not blamed for a collision
    // the operator is about to fix on this one.
    errors.pair = `There is already a gate for ${gateLabel(row, index)}.`
  }

  const version = row.minVersion.trim()
  if (version === '') {
    errors.minVersion = 'The oldest build this channel accepts, such as 1.4.0.'
  } else if (!MIN_VERSION_PATTERN.test(version)) {
    errors.minVersion = 'Three numbers separated by dots, such as 1.4.0.'
  }

  const storeUrl = row.storeUrl.trim()
  if (storeUrl !== '') {
    if (storeUrl.length > STORE_URL_MAX) {
      errors.storeUrl = `Keep the URL to ${STORE_URL_MAX} characters.`
    } else if (!isHttpsUrl(storeUrl)) {
      errors.storeUrl = 'An https URL, so a player is not sent to fetch a build over http.'
    }
  }

  const message = row.message.trim()
  if (message.length > GATE_MESSAGE_MAX) {
    errors.message = `Keep the message to ${GATE_MESSAGE_MAX} characters.`
  } else if (row.enforce && message === '') {
    // The service refuses this too: a refused player is shown the message, and a gate
    // that refuses with nothing to say is a client with no way to find out why.
    errors.message = 'Say what the player should do: an enforced gate shows them this.'
  }

  return errors
}

function isHttpsUrl(text: string): boolean {
  try {
    const parsed = new URL(text)
    return parsed.protocol === 'https:' && parsed.host !== ''
  } catch {
    return false
  }
}

/** Every problem in the list, keyed by row. Empty means the list can be saved. */
export function allErrors(gates: readonly GateRow[]): Map<number, GateErrors> {
  const found = new Map<number, GateErrors>()
  gates.forEach((row, index) => {
    const errors = errorsFor(row, gates, index)
    const problems = Object.values(errors).filter(
      (problem) => problem !== null && problem !== undefined,
    )
    if (problems.length > 0) found.set(index, errors)
  })
  return found
}

/** Whether the list has any problem worth refusing a save over. */
export function isValid(gates: readonly GateRow[]): boolean {
  return allErrors(gates).size === 0
}

/** Whether anything is worth saving. A no-op save would still write an audit row. */
export function hasChanges(form: UpdateGateForm, document: UpdateGateDocument): boolean {
  if (form.reason.trim() !== '') return true
  const initial = rowsFrom(document)
  if (initial.length !== form.gates.length) return true
  return form.gates.some((row, index) => {
    const before = initial[index]
    return (
      row.channel !== before.channel ||
      row.platform.trim() !== before.platform ||
      row.minVersion.trim() !== before.minVersion ||
      row.storeUrl.trim() !== before.storeUrl ||
      row.message.trim() !== before.message ||
      row.enforce !== before.enforce
    )
  })
}

/**
 * The rows that would start refusing players this save did not refuse before: a gate
 * that is newly enforced, or one whose minimum moved up, or a gate that did not exist.
 * The page asks for confirmation over exactly these, because closing the door on an old
 * build is the one part of this screen a player feels immediately.
 */
export function newlyEnforced(form: UpdateGateForm, document: UpdateGateDocument): GateRow[] {
  const previous = new Map(
    document.gates.map((gate) => [`${gate.channel}\u0000${gate.platform}`, gate]),
  )
  return form.gates.filter((row) => {
    if (!row.enforce) return false
    const before = previous.get(gateKey(row))
    if (before === undefined) return true
    if (!before.enforce) return true
    return compareVersions(row.minVersion.trim(), before.minVersion) > 0
  })
}

/**
 * Three-part version comparison, for the "did this save raise the minimum" question
 * only. It is not a semver implementation: the service's grammar is three numbers, and a
 * pre-release tag is not something this screen can write.
 */
export function compareVersions(left: string, right: string): number {
  const a = left.split('.').map((part) => Number(part))
  const b = right.split('.').map((part) => Number(part))
  for (let index = 0; index < 3; index += 1) {
    const difference = (a[index] ?? 0) - (b[index] ?? 0)
    if (difference !== 0) return difference
  }
  return 0
}

/**
 * The document a save sends.
 *
 * Every gate is sent, because a save replaces the list. A blank store URL is absent
 * rather than `''`: the column's "no URL" is null, and an empty string would be a URL
 * that parses as nothing and reaches a player as one.
 */
export function gatesFrom(form: UpdateGateForm): UpdateGate[] {
  return form.gates.map((row) => {
    const message = { ...row.carriedMessage }
    const text = row.message.trim()
    if (text === '') delete message[EDIT_LOCALE]
    else message[EDIT_LOCALE] = text

    const storeUrl = row.storeUrl.trim()
    return {
      channel: row.channel,
      platform: row.platform.trim(),
      minVersion: row.minVersion.trim(),
      storeUrl: storeUrl === '' ? null : storeUrl,
      message,
      enforce: row.enforce,
    }
  })
}

/** Why the list cannot be saved, for the summary above the save button. */
export function refusalSummary(
  errors: Map<number, GateErrors>,
  form: UpdateGateForm,
): string | null {
  if (form.gates.length > GATES_MAX) return `At most ${GATES_MAX} gates.`
  if (form.reason.length > REASON_MAX) return `Keep the note to ${REASON_MAX} characters.`
  if (errors.size === 0) return null
  const first = Math.min(...errors.keys())
  return `Fix ${errors.size === 1 ? 'the highlighted field' : `${errors.size} highlighted gates`} first, starting with ${gateLabel(form.gates[first], first)}.`
}
