/**
 * The fixture API's copy of the ops maintenance rules (02-ops-gates §8, §9, §14).
 *
 * Written independently of the console's own form model on purpose. If both were one
 * module, a mistake in it would make the mock agree with the mistake and every test pass;
 * two copies, each checked against `services/gatepolicy` and `services/ops/internal/
 * maintenance`, disagree loudly when one drifts.
 */

export type Mode = 'off' | 'warning' | 'hard'
export type Kind = 'allow' | 'warn' | 'block'

export interface MockClass {
  name: string
  /** False for the classes no window blocks. */
  gated: boolean
  bound: string[]
}

/** The registry, in the order gatepolicy holds it. */
export const CLASSES: MockClass[] = [
  {
    name: 'patch.read',
    gated: false,
    bound: [
      'GET /patch/v1/{channel}/manifest',
      'GET /patch/v1/{channel}/client',
      'GET /patch/v1/blob/{sha256}',
    ],
  },
  { name: 'auth.login', gated: true, bound: ['POST /auth/anonymous'] },
  {
    name: 'auth.refresh',
    gated: false,
    bound: ['POST /auth/refresh', 'POST /auth/logout', 'GET /.well-known/jwks.json'],
  },
  {
    name: 'session.boot',
    gated: true,
    bound: [
      'POST /api/player/session/me/init',
      'GET /api/player/session/me',
      'PATCH /api/player/session/me',
      'POST /api/player/session/presence/heartbeat',
    ],
  },
  {
    name: 'session.read',
    gated: true,
    bound: [
      'GET /api/player/session/friends',
      'GET /api/player/session/blocks',
      'GET /api/player/session/party',
      'GET /api/player/session/events',
      'GET /api/player/session/rank',
    ],
  },
  {
    name: 'session.write',
    gated: true,
    bound: [
      'friend, block and party mutations',
      'PATCH /api/player/session/party/settings',
      'POST /api/player/session/party/ready',
    ],
  },
  {
    name: 'match.start',
    gated: true,
    bound: [
      'POST /api/player/session/party/launch',
      'POST /api/player/session/party/launch/ticket',
    ],
  },
  { name: 'match.result', gated: true, bound: [] },
  { name: 'economy.read', gated: true, bound: ['GET /api/player/economy/'] },
  { name: 'economy.write', gated: true, bound: ['every other method on /api/player/economy/'] },
  { name: 'diagnostics.upload', gated: true, bound: [] },
  {
    name: 'admin.read',
    gated: false,
    bound: ['staff routes on gateway_dev, Session /api/admin/session/*, Config'],
  },
  {
    name: 'admin.write',
    gated: false,
    bound: ['staff writes on gateway_dev, Session /api/admin/session/*, Config'],
  },
  {
    name: 'internal',
    gated: false,
    bound: ['service-key routes: Patch /internal/*, Session internal listener'],
  },
]

export const isWriteClass = (name: string): boolean => name.endsWith('.write')

/** The record as the decisions read it. */
export interface Window {
  mode: string
  block_login: boolean
  starts_at: string | null
  ends_at: string | null
  warn_lead_seconds: number
  exempt_classes: string[]
}

const MINUTE = 60_000

/** R18: a pure function of the record and the clock, at minute granularity. */
export function effectiveMode(window: Window, at: Date): Mode {
  if (window.mode !== 'warning' && window.mode !== 'hard') return 'off'
  if (window.starts_at === null || window.ends_at === null) return window.mode
  const now = Math.floor(at.getTime() / MINUTE) * MINUTE
  const start = Date.parse(window.starts_at)
  const end = Date.parse(window.ends_at)
  // R19: a warning window has no lead; warning is already the mode.
  const lead = window.mode === 'warning' ? 0 : window.warn_lead_seconds * 1000
  if (now < start - lead) return 'off'
  if (now < start) return 'warning'
  if (now < end) return window.mode
  return 'off'
}

/** When the effective mode next changes, or null if it lasts until the record is edited. */
export function effectiveUntil(window: Window, at: Date): string | null {
  if (window.mode !== 'warning' && window.mode !== 'hard') return null
  if (window.starts_at === null || window.ends_at === null) return null
  const lead = window.mode === 'warning' ? 0 : window.warn_lead_seconds * 1000
  const now = Math.floor(at.getTime() / MINUTE) * MINUTE
  const start = Date.parse(window.starts_at)
  for (const edge of [start - lead, start, Date.parse(window.ends_at)]) {
    if (now < edge) return new Date(edge).toISOString().replace('.000Z', 'Z')
  }
  return null
}

export interface Decision {
  decision: Kind
  rule: string
}

/** What a request of `cls` gets from maintenance alone (R22, R24, R31). */
export function decide(window: Window, cls: string, staff: boolean, at: Date): Decision {
  const mode = effectiveMode(window, at)
  const known = CLASSES.find((entry) => entry.name === cls)
  if (known !== undefined && !known.gated) return { decision: 'allow', rule: 'always_exempt' }
  if (staff) return { decision: 'allow', rule: 'staff_bypass' }
  if (mode === 'off') return { decision: 'allow', rule: 'allow' }
  if (cls === 'auth.login') {
    // A player logs in to read the notice: login is blocked exactly when block_login is set.
    return mode === 'hard' && window.block_login
      ? { decision: 'block', rule: 'hard_maintenance' }
      : { decision: 'allow', rule: 'allow' }
  }
  if (mode === 'hard' && (known === undefined || !window.exempt_classes.includes(cls))) {
    return { decision: 'block', rule: 'hard_maintenance' }
  }
  return { decision: 'warn', rule: 'warning' }
}

/** R20: whole minutes, at most a day, not wholly in the past. */
export function windowProblems(start: string, end: string, now: Date): string[] {
  const problems: string[] = []
  const from = Date.parse(start)
  const to = Date.parse(end)
  if (from % MINUTE !== 0) {
    problems.push(
      'starts_at must be a whole minute: windows are compared at one-minute granularity',
    )
  }
  if (to % MINUTE !== 0) {
    problems.push('ends_at must be a whole minute: windows are compared at one-minute granularity')
  }
  if (to - from > 24 * 60 * MINUTE) problems.push('a window is at most 24 hours')
  if (!(to > now.getTime() - MINUTE)) problems.push('the window is wholly in the past')
  return problems
}

/** R23: every exemption names a class that exists and can be gated. */
export function exemptionProblems(names: string[]): string[] {
  const problems: string[] = []
  for (const name of names) {
    const known = CLASSES.find((entry) => entry.name === name)
    if (known === undefined) {
      problems.push(`exempt class ${JSON.stringify(name)} is not a route class`)
    } else if (!known.gated && name !== 'patch.read' && name !== 'auth.refresh') {
      problems.push(`exempt class ${JSON.stringify(name)} is never gated and cannot be listed`)
    }
  }
  return problems
}

const RANK: Record<string, number> = { off: 0, warning: 1, hard: 2 }

/** Whether `next` closes more than `current` (06-admin-webui §7.6). */
export function restrictsMore(current: Window, next: Window): boolean {
  return (
    (RANK[next.mode] ?? 0) > (RANK[current.mode] ?? 0) || (next.block_login && !current.block_login)
  )
}

/** Whether `next` exempts a write class that `current` does not. */
export function addsWriteExemption(current: Window, next: Window): boolean {
  return next.exempt_classes.some(
    (name) => isWriteClass(name) && !current.exempt_classes.includes(name),
  )
}

/**
 * The proof a candidate was previewed at a revision: a hash of the canonical candidate
 * and the revision, so editing either invalidates it. An FNV over the whole text.
 */
export function previewId(
  candidate: Window & { title: unknown; message: unknown },
  revision: number,
): string {
  const canonical = JSON.stringify({
    mode: candidate.mode,
    block_login: candidate.block_login,
    starts_at: candidate.starts_at,
    ends_at: candidate.ends_at,
    warn_lead_seconds: candidate.warn_lead_seconds,
    exempt_classes: [...candidate.exempt_classes].sort(),
    title: sorted(candidate.title),
    message: sorted(candidate.message),
  })
  const text = `${canonical}\n${revision}`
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

function sorted(value: unknown): unknown {
  if (typeof value !== 'object' || value === null) return value
  return Object.fromEntries(
    Object.entries(value as Record<string, unknown>).sort(([a], [b]) => a.localeCompare(b)),
  )
}
