/**
 * The mock's copy of the update gate's server rules (`services/gatepolicy/clientgate`):
 * validate a `client_update` block with the path that failed, decide whether a client is
 * below the minimum, and render the 426 a blocked client would receive.
 *
 * It is written separately from `@/liveops/clientUpdate`, the page's own copy of the
 * rules, and that is the point. The page's form refuses what it knows the server would
 * refuse; this is what lets a test show the page handling a refusal the form did NOT
 * catch, as it must when the two drift or when only the server can know (a role). If this
 * imported the page's rules, the two could never disagree and that path would be untested.
 *
 * Fixtures follow the Go handlers' shapes, so what the page reads here is what it reads
 * from the real service.
 */

const PLATFORMS = ['default', 'windows', 'linux', 'macos', 'ios', 'android', 'web', 'other']
const LAUNCHERS = ['standalone', 'steam', 'epic', 'custom', 'none']
const MEMBERS = new Set([
  'latest_version',
  'min_version',
  'launcher',
  'action',
  'message',
  'support_url',
  'store_links',
  'steam_appid',
])
const MAX_URL = 2048
const MAX_LOCALES = 10
const MAX_MESSAGE = 500
const MAX_STORE_LINKS = 10
const MAX_STEAM_ID = 2147483647

const VERSION = /^\d+\.\d+\.\d+$/
const LOCALE = /^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$/

export interface MockBlock {
  latest_version: string
  min_version: Record<string, string>
  launcher: string
  action: { type: string; url?: string }
  message: Record<string, string>
  support_url: string | null
  store_links: Record<string, string>
  steam_appid: number | null
}

export interface FieldFault {
  field: string
  message: string
}

const fault = (field: string, message: string): FieldFault => ({ field, message })

export function compare(a: string, b: string): number {
  const left = a.split('.')
  const right = b.split('.')
  for (let index = 0; index < 3; index += 1) {
    const x = Number(left[index] ?? 0) || 0
    const y = Number(right[index] ?? 0) || 0
    if (x !== y) return x < y ? -1 : 1
  }
  return 0
}

function https(field: string, raw: unknown): FieldFault | null {
  const text = typeof raw === 'string' ? raw : ''
  const message = `${field} must be an https URL of at most ${MAX_URL} characters`
  if (text.length === 0 || text.length > MAX_URL) return fault(field, message)
  try {
    const url = new URL(text)
    return url.protocol === 'https:' && url.host !== '' ? null : fault(field, message)
  } catch {
    return fault(field, message)
  }
}

const isStringMap = (value: unknown): value is Record<string, string> =>
  typeof value === 'object' &&
  value !== null &&
  !Array.isArray(value) &&
  Object.values(value).every((entry) => typeof entry === 'string')

/** Validates a block as a publish receives it: the first fault, by JSON path, or the block. */
export function validateBlock(raw: unknown): { block: MockBlock } | FieldFault {
  if (typeof raw !== 'object' || raw === null || Array.isArray(raw)) {
    return fault('client_update', 'client_update is not a valid block')
  }
  const row = raw as Record<string, unknown>
  for (const key of Object.keys(row)) {
    if (!MEMBERS.has(key)) {
      return fault('client_update', `client_update is not a valid block: unknown field "${key}"`)
    }
  }

  const latest = row.latest_version
  if (typeof latest !== 'string' || !VERSION.test(latest)) {
    return fault(
      'client_update.latest_version',
      'client_update.latest_version must be MAJOR.MINOR.PATCH',
    )
  }
  const minVersion = row.min_version
  if (!isStringMap(minVersion) || !('default' in minVersion)) {
    return fault(
      'client_update.min_version.default',
      'client_update.min_version.default is required',
    )
  }
  for (const platform of Object.keys(minVersion).sort()) {
    const field = `client_update.min_version.${platform}`
    if (!PLATFORMS.includes(platform)) {
      return fault(field, `${field} is not a platform (${PLATFORMS.join(', ')})`)
    }
    if (!VERSION.test(minVersion[platform]))
      return fault(field, `${field} must be MAJOR.MINOR.PATCH`)
    if (compare(minVersion[platform], latest) > 0) {
      return fault(field, `${field} is above client_update.latest_version`)
    }
  }

  const launcher = row.launcher
  if (typeof launcher !== 'string' || !LAUNCHERS.includes(launcher)) {
    return fault(
      'client_update.launcher',
      `client_update.launcher must be one of ${LAUNCHERS.join(', ')}`,
    )
  }

  const action = (typeof row.action === 'object' && row.action !== null ? row.action : {}) as {
    type?: unknown
    url?: unknown
  }
  const steam = row.steam_appid
  if (action.type === 'url') {
    const problem = https('client_update.action.url', action.url)
    if (problem !== null) return problem
  } else if (action.type === 'steam' || action.type === 'store' || action.type === 'none') {
    if (
      action.type === 'steam' &&
      (typeof steam !== 'number' || !Number.isInteger(steam) || steam < 1 || steam > MAX_STEAM_ID)
    ) {
      return fault(
        'client_update.steam_appid',
        `client_update.steam_appid must be 1 to ${MAX_STEAM_ID} for a steam action`,
      )
    }
    // Only a url action carries a URL.
    if (typeof action.url === 'string' && action.url !== '') {
      return fault('client_update.action.url', 'client_update.action.url is only for a url action')
    }
  } else {
    return fault(
      'client_update.action.type',
      'client_update.action.type must be one of url, store, steam, none',
    )
  }

  const message = row.message
  if (!isStringMap(message) || !('default' in message)) {
    return fault('client_update.message.default', 'client_update.message.default is required')
  }
  if (Object.keys(message).length > MAX_LOCALES + 1) {
    return fault(
      'client_update.message',
      `client_update.message has more than ${MAX_LOCALES} locales`,
    )
  }
  for (const locale of Object.keys(message).sort()) {
    const field = `client_update.message.${locale}`
    if (locale !== 'default' && !LOCALE.test(locale))
      return fault(field, `${field} is not a BCP 47 language tag`)
    const text = message[locale]
    if (text.trim() === '' || [...text].length > MAX_MESSAGE) {
      return fault(field, `${field} must be 1 to ${MAX_MESSAGE} characters`)
    }
  }

  if (row.support_url !== null && row.support_url !== undefined) {
    const problem = https('client_update.support_url', row.support_url)
    if (problem !== null) return problem
  }

  const links = row.store_links === undefined || row.store_links === null ? {} : row.store_links
  if (!isStringMap(links))
    return fault('client_update.store_links', 'client_update.store_links is not a valid block')
  if (Object.keys(links).length > MAX_STORE_LINKS) {
    return fault(
      'client_update.store_links',
      `client_update.store_links has more than ${MAX_STORE_LINKS} entries`,
    )
  }
  for (const platform of Object.keys(links).sort()) {
    const field = `client_update.store_links.${platform}`
    if (!PLATFORMS.includes(platform))
      return fault(field, `${field} is not a platform (${PLATFORMS.join(', ')})`)
    const problem = https(field, links[platform])
    if (problem !== null) return problem
  }
  if (action.type === 'store' && Object.keys(links).length === 0) {
    return fault(
      'client_update.store_links',
      'client_update.store_links needs an entry for a store action',
    )
  }

  return {
    block: {
      latest_version: latest,
      min_version: minVersion,
      launcher,
      action:
        action.type === 'url'
          ? { type: 'url', url: String(action.url) }
          : { type: String(action.type) },
      message,
      support_url: typeof row.support_url === 'string' ? row.support_url : null,
      store_links: links,
      steam_appid: typeof steam === 'number' ? steam : null,
    },
  }
}

/** A platform's minimum: its entry, else the block's default, else the release's own. */
export function minimumFor(block: MockBlock | null, releaseMin: string, platform: string): string {
  if (block === null) return releaseMin
  return block.min_version[platform] ?? block.min_version.default ?? ''
}

const normalisePlatform = (raw: string): string => {
  const platform = raw.trim().toLowerCase()
  return PLATFORMS.includes(platform) ? platform : 'default'
}

/** Whether a block raises any platform's minimum over the previous one. */
export function raises(
  prev: MockBlock | null,
  prevMin: string,
  next: MockBlock | null,
  nextMin: string,
): boolean {
  return PLATFORMS.some(
    (p) => compare(minimumFor(next, nextMin, p), minimumFor(prev, prevMin, p)) > 0,
  )
}

/** Whether the minimums or the latest version differ: the changes only an admin may make. */
export function changesVersions(prev: MockBlock | null, next: MockBlock | null): boolean {
  if (prev === null && next === null) return false
  if (prev === null || next === null) return true
  if (prev.latest_version !== next.latest_version) return true
  const keys = Object.keys(next.min_version)
  if (keys.length !== Object.keys(prev.min_version).length) return true
  return keys.some((key) => prev.min_version[key] !== next.min_version[key])
}

/** A message for an Accept-Language header: highest-q tag present, exact then primary, else default. */
function localise(messages: Record<string, string>, acceptLanguage: string): string {
  const tags = acceptLanguage
    .split(',')
    .map((part) => {
      const [name, params] = part.trim().split(';')
      const q = params?.trim().startsWith('q=') ? Number(params.trim().slice(2)) : 1
      return { name: name.trim(), q: Number.isFinite(q) ? q : 1 }
    })
    .filter((tag) => tag.name !== '' && tag.name !== '*' && tag.q > 0)
    .sort((a, b) => b.q - a.q)
  for (const tag of tags) {
    for (const candidate of [tag.name, tag.name.split('-')[0]]) {
      const key = Object.keys(messages).find(
        (name) => name !== 'default' && name.toLowerCase() === candidate.toLowerCase(),
      )
      if (key !== undefined) return messages[key]
    }
  }
  return messages.default ?? ''
}

export interface Facts {
  platform: string
  version: string
  launcher: string
  locale: string
}

export interface Preview {
  decision: 'allow' | 'block'
  reason: string | null
  result: string
  status: number
  body: {
    error: { code: string; message: string; details: Record<string, unknown> }
  } | null
}

/** What an enforcer would do with a client like `facts` under this gate. */
export function previewDecision(
  block: MockBlock | null,
  releaseMin: string,
  releaseId: number,
  facts: Facts,
): Preview {
  const platform = normalisePlatform(facts.platform)
  const minimum = minimumFor(block, releaseMin, platform)
  let result = 'current'
  let reason: string | null = null
  if (minimum === '') {
    result = 'current'
  } else if (facts.version === '') {
    result = 'missing'
    reason = 'missing_version'
  } else if (!VERSION.test(facts.version)) {
    result = 'invalid'
    reason = 'below_minimum'
  } else if (compare(facts.version, minimum) < 0) {
    result = 'outdated'
    reason = 'below_minimum'
  }
  if (reason === null) return { decision: 'allow', reason: null, result, status: 200, body: null }

  // A store action with no link for this platform is served as none: a gate with a dead
  // button is worse than one with no button.
  let served: MockBlock | null = null
  if (block !== null) {
    served = structuredClone(block)
    if (served.action.type === 'store' && !served.store_links[platform])
      served.action = { type: 'none' }
  }
  const message =
    served === null
      ? `This build is no longer supported. Update to ${minimum} or newer.`
      : localise(served.message, facts.locale)
  return {
    decision: 'block',
    reason: 'client_outdated',
    result,
    status: 426,
    body: {
      error: {
        code: 'client_outdated',
        message,
        details: {
          reason,
          platform,
          have: facts.version,
          minimum,
          latest: served === null ? minimum : served.latest_version,
          release_id: releaseId,
          client_update: served,
        },
      },
    },
  }
}

/** The key-sorted JSON the server stores and hashes. */
export function canonicalJson(value: unknown): string {
  const sort = (input: unknown): unknown => {
    if (Array.isArray(input)) return input.map(sort)
    if (typeof input === 'object' && input !== null) {
      return Object.fromEntries(
        Object.entries(input as Record<string, unknown>)
          .sort(([a], [b]) => a.localeCompare(b))
          .map(([key, inner]) => [key, sort(inner)]),
      )
    }
    return input
  }
  return JSON.stringify(sort(value))
}

/**
 * The token a preview hands back and a raising publish returns: a hash of the block, the
 * release's minimum and the base release, so changing any of them invalidates it. An FNV
 * over the whole text (the fixture's other stand-in hash only reads its first bytes).
 */
export function previewToken(
  block: MockBlock | null,
  releaseMin: string,
  baseReleaseId: number,
): string {
  const text = `${block === null ? '' : canonicalJson(block)}\n${releaseMin}\n${baseReleaseId}`
  let hash = 2166136261
  let out = ''
  for (let round = 0; round < 8; round += 1) {
    for (let index = 0; index < text.length; index += 1) {
      hash ^= text.charCodeAt(index) + round
      hash = Math.imul(hash, 16777619) >>> 0
    }
    out += hash.toString(16).padStart(8, '0')
  }
  return `sha256:${out}`
}

/**
 * A sample block for a release to carry, so the page opens on a real gate. Its default
 * minimum is the release's own, because the server insists the two agree.
 */
export function seededGate(releaseMin: string): MockBlock {
  return {
    latest_version: '1.4.2',
    min_version: { default: releaseMin, ios: '1.3.9', android: '1.3.9' },
    launcher: 'custom',
    action: { type: 'url', url: 'https://downloads.example.com/game' },
    message: {
      default: 'A new version is required to keep playing.',
      ja: '最新バージョンへのアップデートが必要です。',
    },
    support_url: 'https://help.example.com/updates',
    store_links: {
      ios: 'https://apps.example.com/ios/game',
      android: 'https://apps.example.com/android/game',
    },
    steam_appid: null,
  }
}
