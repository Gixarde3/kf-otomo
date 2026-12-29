import { defineStore } from 'pinia'
import { computed, ref } from 'vue'

import { refreshSession } from '@/api/auth'
import {
  hasAccessToken,
  LOCAL_SCOPE,
  scopeFor,
  setAccessToken,
  setActiveEnvironment,
  type EnvironmentScope,
} from '@/api/client'
import { envConfig } from '@/api/env'
import {
  fetchEnvironmentSelf,
  listEnvironments,
  type EnvironmentEntry,
  type EnvironmentSelf,
} from '@/api/environments'
import { ApiError } from '@/api/errors'
import {
  needsProductionConfirm,
  plainName,
  profileOf,
  type EnvironmentProfile,
} from '@/shell/environment'
import { environmentHref } from '@/shell/selection'

/**
 * Which environment this page works in, whether the server agrees, and whether it answers.
 *
 * The environment is fixed for the life of a page (see `@/shell/selection`): `choose` runs
 * once at start-up and points the API client at it. Everything a person can do afterwards
 * is read off this store: the banner, the switcher's choices, the "unreachable" state, the
 * mismatch block and the production confirmation.
 *
 * What an environment IS comes from the server it names, never from the registry the choice
 * was made from. After sign-in the page asks `GET /api/admin/env` and compares:
 *
 *  - for the environment that served the page, the answer's kind must be the one the page's
 *    own `env.json` was rendered for (two independent sources: the image and the gateway);
 *  - for a relayed one, the answer's name must be the one chosen, and its kind the one the
 *    registry listed, when the list is known.
 *
 * A disagreement is `mismatch`: the shell blocks the page and every change is refused.
 */

export type Verification = 'idle' | 'checking' | 'ok' | 'mismatch' | 'unreachable'

export interface Unreachable {
  /** When the environment first failed to answer, as far as this page knows. */
  since: Date
  code: string
}

/** How an address is opened. A seam so tests can watch navigations without leaving the page. */
let assigner: (href: string) => void = (href) => window.location.assign(href)

export function setLocationAssigner(next: ((href: string) => void) | null): void {
  assigner = next ?? ((href) => window.location.assign(href))
}

export const useEnvironmentStore = defineStore('environment', () => {
  const scope = ref<EnvironmentScope>(LOCAL_SCOPE)
  /** Set once `choose` has run; before that the page is a bare local one (tests, mostly). */
  const chosen = ref(false)
  const name = ref('')
  const expected = ref<EnvironmentProfile | null>(null)
  const reported = ref<EnvironmentSelf | null>(null)
  const entries = ref<EnvironmentEntry[]>([])
  const verification = ref<Verification>('idle')
  const unreachable = ref<Unreachable | null>(null)
  const listed = ref(false)
  let listing: Promise<void> | null = null

  const isLocal = computed(() => scope.value.key === LOCAL_SCOPE.key)

  /**
   * What to show: the server's own answer once there is one, else what was chosen, else what
   * the name suggests (so a sign-in screen for `?env=staging` already says STAGING).
   */
  const shownProfile = computed<EnvironmentProfile>(
    () => reported.value?.kind ?? expected.value ?? guess(name.value),
  )

  /** What to guard against: unknown is the strictest, so a page that cannot tell is careful. */
  const guardedProfile = computed<EnvironmentProfile>(
    () => reported.value?.kind ?? expected.value ?? 'unknown',
  )

  const label = computed(() => {
    if (reported.value !== null) return reported.value.label
    const row = entries.value.find((entry) => entry.name === name.value)
    return row?.label ?? defaultLabel(shownProfile.value, name.value)
  })

  /** More than one environment in play: only then do toasts and dialogs name the environment. */
  const multi = computed(() => !isLocal.value || entries.value.length > 1)

  const requiresConfirmation = computed(() => needsProductionConfirm(guardedProfile.value))

  /** Whether a change may be sent at all: the server has said it is the environment chosen. */
  const mayChange = computed(() => verification.value === 'ok')

  const mismatch = computed(() => {
    if (verification.value !== 'mismatch' || reported.value === null) return null
    const wanted = expected.value ?? guess(name.value)
    return {
      chosen: wanted === 'unknown' ? name.value : plainName(wanted),
      reported: plainName(reported.value.kind),
      reportedName: reported.value.name,
    }
  })

  /**
   * Fixes the environment for this page and points the API client at it. `requested` is the
   * `?env=` value; null, or the name of the local environment, is the local one.
   */
  function choose(requested: string | null): void {
    const localProfile = profileOf(envConfig().environment)
    const localName = localProfile === 'unknown' ? 'local' : localProfile
    chosen.value = true
    reported.value = null
    verification.value = 'idle'
    unreachable.value = null
    if (requested === null || requested === localName) {
      scope.value = LOCAL_SCOPE
      name.value = localName
      expected.value = localProfile
    } else {
      scope.value = scopeFor(requested)
      name.value = requested
      expected.value = null
    }
    setActiveEnvironment(scope.value)
    entries.value = [localEntry(localName, localProfile)]
    if (!isLocal.value) entries.value.push(placeholder(requested ?? ''))
  }

  function compare(self: EnvironmentSelf): boolean {
    if (isLocal.value) return self.kind === profileOf(envConfig().environment)
    if (self.name !== name.value) return false
    return expected.value === null || self.kind === expected.value
  }

  /** Asks the environment what it is. Needs a session; without one it stays `idle`. */
  async function verify(): Promise<void> {
    verification.value = 'checking'
    try {
      const self = await fetchEnvironmentSelf(scope.value)
      reported.value = self
      verification.value = compare(self) ? 'ok' : 'mismatch'
      if (verification.value === 'ok') unreachable.value = null
    } catch (error) {
      if (error instanceof ApiError && (error.status === 401 || error.status === 403)) {
        verification.value = 'idle'
      } else if (error instanceof ApiError && error.status === 404 && isLocal.value) {
        // A gateway older than this console cannot say. The page's own env.json is then the
        // only source, which is how every console behaved before there was a second one.
        verification.value = 'ok'
      } else {
        verification.value = 'unreachable'
        if (unreachable.value === null) {
          unreachable.value = {
            since: new Date(),
            code: error instanceof ApiError ? error.code : 'network_error',
          }
        }
      }
    }
  }

  /**
   * Reads the registry's list from the LOCAL environment, whichever one the page shows. When
   * another environment is showing and the local session has not been used on this page, the
   * local refresh cookie is tried once, quietly; with no local session the list stays at what
   * is known (the local environment and the one on screen).
   */
  function loadEntries(): Promise<void> {
    if (listing !== null) return listing
    listing = (async () => {
      try {
        if (!hasAccessToken(LOCAL_SCOPE)) {
          if (listed.value) return
          const issued = await refreshSession(LOCAL_SCOPE)
          setAccessToken(issued.access_token, LOCAL_SCOPE)
        }
        const rows = await listEnvironments()
        entries.value = isLocal.value ? rows : mergeRows(rows, name.value, expected.value)
        if (!isLocal.value) {
          const row = rows.find((entry) => entry.name === name.value)
          if (row !== undefined && expected.value === null) expected.value = row.kind
        }
      } catch {
        // The list is a convenience: a failure leaves the choices as they were.
      } finally {
        listed.value = true
        listing = null
      }
    })()
    return listing
  }

  /** The relay reports each call's outcome here (see `setOutcomeObserver`). */
  function noteOutcome(callScope: EnvironmentScope, down: ApiError | null): void {
    if (callScope.key !== scope.value.key) return
    if (down === null) {
      unreachable.value = null
      if (verification.value === 'unreachable') verification.value = 'idle'
      return
    }
    if (unreachable.value === null) unreachable.value = { since: new Date(), code: down.code }
  }

  /** Opens another environment. A full navigation, so nothing of this one carries over. */
  function switchTo(target: string): void {
    const row = entries.value.find((entry) => entry.name === target)
    assigner(environmentHref(import.meta.env.BASE_URL, row?.local === true ? null : target))
  }

  return {
    scope,
    chosen,
    name,
    expected,
    reported,
    entries,
    verification,
    unreachable,
    isLocal,
    shownProfile,
    guardedProfile,
    label,
    multi,
    requiresConfirmation,
    mayChange,
    mismatch,
    choose,
    verify,
    loadEntries,
    noteOutcome,
    switchTo,
  }
})

function guess(name: string): EnvironmentProfile {
  return name === 'production' || name === 'staging' || name === 'dev' ? name : 'unknown'
}

export function defaultLabel(profile: EnvironmentProfile, name: string): string {
  switch (profile) {
    case 'production':
      return 'Live game'
    case 'staging':
      return 'Test copy of the game'
    case 'dev':
      return 'Development sandbox'
    default:
      return name
  }
}

function localEntry(name: string, profile: EnvironmentProfile): EnvironmentEntry {
  return {
    name,
    kind: profile,
    label: defaultLabel(profile, name),
    local: true,
    reachable: true,
    unreachableSince: null,
  }
}

function placeholder(name: string): EnvironmentEntry {
  const profile = guess(name)
  return {
    name,
    kind: profile,
    label: defaultLabel(profile, name),
    local: false,
    reachable: true,
    unreachableSince: null,
  }
}

/** The registry's rows, with the environment on screen kept even if the list omits it. */
function mergeRows(
  rows: EnvironmentEntry[],
  current: string,
  expected: EnvironmentProfile | null,
): EnvironmentEntry[] {
  if (rows.some((row) => row.name === current)) return rows
  return [...rows, { ...placeholder(current), kind: expected ?? guess(current) }]
}
