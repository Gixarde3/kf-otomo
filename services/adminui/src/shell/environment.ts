/**
 * The environment banner, and the words used for environments everywhere in the console.
 *
 * One image serves dev, staging and live (see `src/api/env.ts`), and one console can work in
 * more than one environment (see `src/stores/environment.ts`), so the shell has to say which
 * one is on screen: an operator who cannot tell live from staging is one save away from a
 * mistake that reaches players.
 *
 * This is a plain module rather than a computed inside the shell so the text and role per
 * environment can be asserted without mounting Ionic. The colours are never named here; the
 * kind maps to a `--ds-*` role in the shell's stylesheet. The banner never relies on colour
 * alone: every kind has its own word.
 *
 * PRODUCTION is red and STAGING is violet. Staging is deliberately not amber: amber means
 * "Degraded" everywhere else, and a banner that looked like a warning would train people to
 * ignore both.
 *
 * Plain language: staff are not expected to know the engineering words, so each environment
 * has a plain name ("the live game", "the test copy of the game") and the engineering word
 * ("production", "staging") is kept beside it, because that is what the word they must type
 * to confirm a change is.
 */

export type EnvironmentKind = 'danger' | 'staging' | 'info'

export interface EnvironmentBanner {
  kind: EnvironmentKind
  text: string
}

/** What a server says an environment is. Mirrors `internal/envrelay` in gateway_dev. */
export type EnvironmentProfile = 'production' | 'staging' | 'dev' | 'unknown'

/** The word typed to confirm a change in a production environment. */
export const PRODUCTION_WORD = 'production'

/**
 * `env.json` says `live` for production (deploy/scripts/profile.sh renders it); the gateway
 * says `production`. Both map here. Anything else is `unknown`, which is treated as
 * production wherever it matters.
 */
export function profileOf(environment: string): EnvironmentProfile {
  if (environment === 'live' || environment === 'production') return 'production'
  if (environment === 'staging') return 'staging'
  if (environment === 'dev') return 'dev'
  return 'unknown'
}

/** Plain name, lower case, for use inside a sentence. */
export function plainName(profile: EnvironmentProfile): string {
  switch (profile) {
    case 'production':
      return 'the live game'
    case 'staging':
      return 'the test copy of the game'
    case 'dev':
      return 'the development sandbox'
    default:
      return 'an unrecognised environment'
  }
}

/** The sentence behind the dropdown's and the banner's tooltip. */
export function describeProfile(profile: EnvironmentProfile): string {
  switch (profile) {
    case 'production':
      return 'Production is the live game: what players are playing right now. Changes made here reach players.'
    case 'staging':
      return 'Staging is a test copy of the game, kept apart from the live one. Changes made here do not reach players, so it is a safe place to try things first.'
    case 'dev':
      return 'The development sandbox is for developers. It is not the live game.'
    default:
      return 'This environment did not say what it is, so it is treated like the live game: be careful.'
  }
}

/**
 * Whether a change here asks for the word `production` first. Production does, and so does
 * an environment that would not say what it is.
 */
export function needsProductionConfirm(profile: EnvironmentProfile): boolean {
  return profile === 'production' || profile === 'unknown'
}

export function environmentBanner(environment: string): EnvironmentBanner {
  const profile = profileOf(environment)
  if (profile === 'production') {
    return { kind: 'danger', text: 'PRODUCTION — the live game. Changes reach players' }
  }
  if (profile === 'staging') {
    return {
      kind: 'staging',
      text: 'STAGING — test copy of the game. Changes do not reach players',
    }
  }
  if (profile === 'dev') {
    return { kind: 'info', text: 'dev — not live' }
  }
  // Unreachable through loadEnvConfig, which refuses anything else; kept so a bad value
  // can never render as a calm informational banner.
  return { kind: 'danger', text: 'UNKNOWN ENVIRONMENT — configuration error' }
}
