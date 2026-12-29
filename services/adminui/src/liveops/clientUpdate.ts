import { ApiError } from '@/api/errors'

/**
 * The client update block a release carries, as a form: its values, the rules the
 * server holds them to, and the comparisons that decide who may change what
 * (design/23-update-gate.md, 02-ops-gates §7, R9, R14, R15).
 *
 * The rules are restated here from `services/gatepolicy/clientgate` so the form refuses
 * what the API would refuse, with the reason under the field and not as a 400 at the top
 * of the page. They are restated, not imported, because the browser cannot import Go; a
 * rule that drifts is caught the other way round, by the server refusing a block the form
 * let through and this page showing that refusal against the field it names.
 *
 * Nothing here knows a game. A platform is one of the closed operating-system names, a
 * launcher is a hint, and the action is a kind of button: how a store or a launcher
 * delivers a build is not this module's business.
 */

/** The closed platform vocabulary. `default` is the fallback for a client that sends none. */
export const PLATFORMS = [
  'default',
  'windows',
  'linux',
  'macos',
  'ios',
  'android',
  'web',
  'other',
] as const

/** The launcher hint. The client's build may override it; the server never assumes. */
export const LAUNCHERS = ['standalone', 'steam', 'epic', 'custom', 'none'] as const

/** The button a blocked client is offered. */
export const ACTION_TYPES = ['url', 'store', 'steam', 'none'] as const

export type ActionType = (typeof ACTION_TYPES)[number]

/** The server's limits (02-ops-gates §7). */
export const LIMITS = {
  url: 2048,
  /** Message locales besides `default`. */
  locales: 10,
  message: 500,
  storeLinks: 10,
  steamAppId: 2147483647,
} as const

/** MAJOR.MINOR.PATCH, the grammar a release's `min_client_version` is held to. */
export const VERSION_PATTERN = /^\d+\.\d+\.\d+$/

/** A BCP 47 language tag, loosely: what the server accepts as a message key. */
export const LOCALE_PATTERN = /^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$/

/** The block as it travels on the wire, in the API's own words. */
export interface ClientUpdateBlock {
  latest_version: string
  min_version: Record<string, string>
  launcher: string
  action: { type: string; url?: string }
  message: Record<string, string>
  support_url: string | null
  store_links: Record<string, string>
  steam_appid: number | null
}

/** One keyed row of an editable list: a platform and its version or link, a locale and its text. */
export interface KeyedRow {
  key: string
  value: string
}

/** The block's editable form. Everything is text, because that is what an input holds. */
export interface ClientUpdateForm {
  latestVersion: string
  /** `min_version.default`, which must equal the release's `min_client_version`. */
  defaultMin: string
  /** `min_version` for every platform other than `default`. */
  platformMins: KeyedRow[]
  launcher: string
  actionType: string
  actionUrl: string
  steamAppId: string
  supportUrl: string
  /** `message.default`. */
  messageDefault: string
  /** `message` for every locale other than `default`. */
  messages: KeyedRow[]
  storeLinks: KeyedRow[]
}

/** The form a channel with no block starts from: gate at the release's own minimum, no button. */
export function blankForm(minClientVersion: string): ClientUpdateForm {
  const minimum = VERSION_PATTERN.test(minClientVersion) ? minClientVersion : '1.0.0'
  return {
    latestVersion: minimum,
    defaultMin: minimum,
    platformMins: [],
    launcher: 'none',
    actionType: 'none',
    actionUrl: '',
    steamAppId: '',
    supportUrl: '',
    messageDefault: '',
    messages: [],
    storeLinks: [],
  }
}

function rowsOf(map: Record<string, string>, skip: string | null = null): KeyedRow[] {
  return Object.keys(map)
    .filter((key) => key !== skip)
    .sort()
    .map((key) => ({ key, value: map[key] }))
}

/** The form for a release's block, or the blank one when the release carries none. */
export function formFrom(
  block: ClientUpdateBlock | null,
  minClientVersion: string,
): ClientUpdateForm {
  if (block === null) return blankForm(minClientVersion)
  return {
    latestVersion: block.latest_version,
    defaultMin: block.min_version.default ?? minClientVersion,
    platformMins: rowsOf(block.min_version, 'default'),
    launcher: block.launcher,
    actionType: block.action.type,
    actionUrl: block.action.url ?? '',
    steamAppId: block.steam_appid === null ? '' : String(block.steam_appid),
    supportUrl: block.support_url ?? '',
    messageDefault: block.message.default ?? '',
    messages: rowsOf(block.message, 'default'),
    storeLinks: rowsOf(block.store_links),
  }
}

function mapOf(rows: KeyedRow[]): Record<string, string> {
  const out: Record<string, string> = {}
  for (const row of rows) {
    const key = row.key.trim()
    if (key === '') continue
    out[key] = row.value.trim()
  }
  return out
}

/**
 * The block the form describes, ready to send. A row with no key is not a row, and a
 * value is trimmed, so what is validated is what is sent. Only an action that uses a
 * member carries it: a store action with a stray URL is a refusal, not a field to keep.
 */
export function blockFrom(form: ClientUpdateForm): ClientUpdateBlock {
  const action: ClientUpdateBlock['action'] = { type: form.actionType }
  if (form.actionType === 'url') action.url = form.actionUrl.trim()

  const steam = Number(form.steamAppId.trim())
  const support = form.supportUrl.trim()
  return {
    latest_version: form.latestVersion.trim(),
    min_version: { default: form.defaultMin.trim(), ...mapOf(form.platformMins) },
    launcher: form.launcher,
    action,
    message: { default: form.messageDefault.trim(), ...mapOf(form.messages) },
    support_url: support === '' ? null : support,
    store_links: mapOf(form.storeLinks),
    steam_appid: form.actionType === 'steam' && Number.isFinite(steam) ? steam : null,
  }
}

/** The errors of a form, keyed by the JSON path the server would name for the same fault. */
export type FormErrors = Record<string, string>

/** Whether text is an https URL with a host, short enough for the server. */
export function isHttpsUrl(text: string): boolean {
  if (text.length > LIMITS.url) return false
  try {
    const url = new URL(text)
    return url.protocol === 'https:' && url.host !== ''
  } catch {
    return false
  }
}

const isPlatform = (value: string): boolean => (PLATFORMS as readonly string[]).includes(value)

/** Numeric order of two MAJOR.MINOR.PATCH versions: -1, 0 or 1. Anything unparsable counts as 0. */
export function compareVersions(a: string, b: string): number {
  const left = a.split('.')
  const right = b.split('.')
  for (let index = 0; index < 3; index += 1) {
    const x = Number(left[index] ?? 0) || 0
    const y = Number(right[index] ?? 0) || 0
    if (x !== y) return x < y ? -1 : 1
  }
  return 0
}

/**
 * A build one patch below `minimum`, to seed the preview's sample client so the card shows
 * on first load. Falls back to 0.0.0 when there is nothing lower (or no usable minimum).
 */
export function justBelow(minimum: string): string {
  if (!VERSION_PATTERN.test(minimum)) return '0.0.0'
  const [major = 0, minor = 0, patch = 0] = minimum.split('.').map((part) => Number(part) || 0)
  if (patch > 0) return `${major}.${minor}.${patch - 1}`
  if (minor > 0) return `${major}.${minor - 1}.0`
  if (major > 0) return `${major - 1}.0.0`
  return '0.0.0'
}

/**
 * The form's faults, by field path. An empty object is a form the server would accept
 * (apart from rules only it can check, such as a role). The paths are the server's so a
 * refusal from either side lands on the same input.
 */
export function validateForm(form: ClientUpdateForm): FormErrors {
  const errors: FormErrors = {}
  const latest = form.latestVersion.trim()
  const hasLatest = VERSION_PATTERN.test(latest)

  if (!hasLatest) errors['client_update.latest_version'] = 'Use three numbers, like 1.4.2.'

  const defaultMin = form.defaultMin.trim()
  if (!VERSION_PATTERN.test(defaultMin)) {
    errors['client_update.min_version.default'] = 'Use three numbers, like 1.4.0.'
  } else if (hasLatest && compareVersions(defaultMin, latest) > 0) {
    errors['client_update.min_version.default'] = 'The minimum cannot be above the latest version.'
  }

  const seenMins = new Set<string>()
  for (const row of form.platformMins) {
    const platform = row.key.trim()
    if (platform === '') continue
    const field = `client_update.min_version.${platform}`
    if (platform === 'default') {
      // The default minimum has its own field, and a row named `default` would override
      // it when the block is built. The fault goes on the list, not on `...default`,
      // so it cannot be mistaken for a fault in that field.
      errors['client_update.min_version'] =
        'The default minimum has its own field. Choose another platform for this row.'
      continue
    }
    if (!isPlatform(platform)) {
      errors[field] = 'Choose a platform.'
    } else if (seenMins.has(platform)) {
      errors[field] = 'That platform is listed twice.'
    } else if (!VERSION_PATTERN.test(row.value.trim())) {
      errors[field] = 'Use three numbers, like 1.3.9.'
    } else if (hasLatest && compareVersions(row.value.trim(), latest) > 0) {
      errors[field] = 'The minimum cannot be above the latest version.'
    }
    seenMins.add(platform)
  }

  switch (form.actionType) {
    case 'url':
      if (!isHttpsUrl(form.actionUrl.trim())) {
        errors['client_update.action.url'] = `Use an https URL of at most ${LIMITS.url} characters.`
      }
      break
    case 'steam': {
      const id = Number(form.steamAppId.trim())
      if (!Number.isInteger(id) || id < 1 || id > LIMITS.steamAppId) {
        errors['client_update.steam_appid'] = `Use a whole number from 1 to ${LIMITS.steamAppId}.`
      }
      break
    }
    case 'store':
      if (Object.keys(mapOf(form.storeLinks)).length === 0) {
        errors['client_update.store_links'] =
          'A store action needs a link for at least one platform.'
      }
      break
    case 'none':
      break
    default:
      errors['client_update.action.type'] = 'Choose what the button does.'
  }

  const message = form.messageDefault.trim()
  if (message === '' || [...message].length > LIMITS.message) {
    errors['client_update.message.default'] = `Write 1 to ${LIMITS.message} characters.`
  }
  const seenLocales = new Set<string>()
  let locales = 0
  for (const row of form.messages) {
    const locale = row.key.trim()
    if (locale === '') continue
    locales += 1
    const field = `client_update.message.${locale}`
    if (locale === 'default' || !LOCALE_PATTERN.test(locale)) {
      errors[field] = 'Use a language tag like en or ja-JP.'
    } else if (seenLocales.has(locale)) {
      errors[field] = 'That language is listed twice.'
    } else if (row.value.trim() === '' || [...row.value.trim()].length > LIMITS.message) {
      errors[field] = `Write 1 to ${LIMITS.message} characters.`
    }
    seenLocales.add(locale)
  }
  if (locales > LIMITS.locales) {
    errors['client_update.message'] = `At most ${LIMITS.locales} languages besides the default.`
  }

  const support = form.supportUrl.trim()
  if (support !== '' && !isHttpsUrl(support)) {
    errors['client_update.support_url'] = `Use an https URL of at most ${LIMITS.url} characters.`
  }

  const seenLinks = new Set<string>()
  let links = 0
  for (const row of form.storeLinks) {
    const platform = row.key.trim()
    if (platform === '') continue
    links += 1
    const field = `client_update.store_links.${platform}`
    if (!isPlatform(platform)) {
      errors[field] = 'Choose a platform.'
    } else if (seenLinks.has(platform)) {
      errors[field] = 'That platform is listed twice.'
    } else if (!isHttpsUrl(row.value.trim())) {
      errors[field] = `Use an https URL of at most ${LIMITS.url} characters.`
    }
    seenLinks.add(platform)
  }
  if (links > LIMITS.storeLinks) {
    errors['client_update.store_links'] = `At most ${LIMITS.storeLinks} store links.`
  }

  return errors
}

/** The minimum a platform must meet: its own entry, else the block's default, else the release's. */
export function effectiveMinimum(
  block: ClientUpdateBlock | null,
  minClientVersion: string,
  platform: string,
): string {
  if (block === null) return minClientVersion
  return block.min_version[platform] ?? block.min_version.default ?? ''
}

/**
 * Whether `next` asks more of some client than `prev` does: some platform's effective
 * minimum goes up, which locks players out. Raising is an admin act, and the server wants
 * a preview of exactly the block it is raised with (R15).
 */
export function raisesMinimum(
  prev: ClientUpdateBlock | null,
  prevMin: string,
  next: ClientUpdateBlock | null,
  nextMin: string,
): boolean {
  return PLATFORMS.some(
    (platform) =>
      compareVersions(
        effectiveMinimum(next, nextMin, platform),
        effectiveMinimum(prev, prevMin, platform),
      ) > 0,
  )
}

/** Whether `next` changes the latest version or any minimum, which only an admin may (R14). */
export function changesVersions(
  prev: ClientUpdateBlock | null,
  next: ClientUpdateBlock | null,
): boolean {
  if (prev === null && next === null) return false
  if (prev === null || next === null) return true
  if (prev.latest_version !== next.latest_version) return true
  const left = Object.keys(prev.min_version)
  const right = Object.keys(next.min_version)
  if (left.length !== right.length) return true
  return right.some((platform) => prev.min_version[platform] !== next.min_version[platform])
}

/** A block's stable text: keys sorted, so two equal blocks compare equal however they were built. */
export function canonicalBlock(block: ClientUpdateBlock | null): string {
  if (block === null) return 'null'
  const sort = (value: unknown): unknown => {
    if (Array.isArray(value)) return value.map(sort)
    if (typeof value === 'object' && value !== null) {
      return Object.fromEntries(
        Object.entries(value as Record<string, unknown>)
          .sort(([a], [b]) => a.localeCompare(b))
          .map(([key, inner]) => [key, sort(inner)]),
      )
    }
    return value
  }
  return JSON.stringify(sort(block))
}

/** Reads a stored block leniently, as the enforcers do: anything missing takes its empty form. */
export function readBlock(value: unknown): ClientUpdateBlock | null {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return null
  const row = value as Record<string, unknown>
  const strings = (input: unknown): Record<string, string> => {
    if (typeof input !== 'object' || input === null) return {}
    const out: Record<string, string> = {}
    for (const [key, text] of Object.entries(input as Record<string, unknown>)) {
      if (typeof text === 'string') out[key] = text
    }
    return out
  }
  const action =
    typeof row.action === 'object' && row.action !== null
      ? (row.action as Record<string, unknown>)
      : {}
  const url = typeof action.url === 'string' ? action.url : undefined
  return {
    latest_version: typeof row.latest_version === 'string' ? row.latest_version : '',
    min_version: strings(row.min_version),
    launcher: typeof row.launcher === 'string' ? row.launcher : 'none',
    action: {
      type: typeof action.type === 'string' ? action.type : 'none',
      ...(url ? { url } : {}),
    },
    message: strings(row.message),
    support_url: typeof row.support_url === 'string' ? row.support_url : null,
    store_links: strings(row.store_links),
    steam_appid: typeof row.steam_appid === 'number' ? row.steam_appid : null,
  }
}

/**
 * The field path a refusal names, so it can be shown against its input. The server
 * puts it in `details.field`; its message also begins with it, which is the fallback.
 */
export function fieldOf(error: unknown): string | null {
  if (!(error instanceof ApiError)) return null
  const details = error.details
  if (typeof details === 'object' && details !== null) {
    const field = (details as Record<string, unknown>).field
    if (typeof field === 'string' && field !== '') return field
  }
  return /client_update(?:\.[A-Za-z0-9_-]+)*/.exec(error.message)?.[0] ?? null
}
