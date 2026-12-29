/**
 * Which environment a page is for, as the address bar says it.
 *
 * `?env=<name>` names a remote environment (one of the names in gateway_dev's registry file,
 * for example `staging`). No `env` is the environment that served the page, which is where
 * every link and bookmark that predates the switcher points.
 *
 * It is a query parameter and not a path segment, and the choice is deliberate:
 *
 *  - the route table, its guards and every `meta` lookup keep working on the same paths;
 *  - a bookmark of a remote page is the same bookmark plus one parameter;
 *  - the environment is fixed for the life of a page. Switching is a full navigation to the
 *    other address, so nothing the previous environment loaded (stores, caches, tokens held in
 *    memory, requests in flight) can still be around to leak into the next one. The refresh
 *    cookie is per environment (`__Host-otomo_refresh_<name>`), so each environment's session
 *    survives that navigation.
 *
 * The router keeps the parameter on every in-app navigation (`@/auth/guard`), so a reload
 * never lands in the wrong environment.
 */

export const ENV_PARAM = 'env'

/** The same rule as gateway_dev's registry file: a lowercase letter, then letters, digits, '-'. */
const NAME = /^[a-z][a-z0-9-]{0,31}$/

export function isEnvironmentName(value: unknown): value is string {
  return typeof value === 'string' && NAME.test(value)
}

/** The environment a query string names, or null when it names none (or an invalid one). */
export function environmentFromSearch(search: string): string | null {
  const value = new URLSearchParams(search).get(ENV_PARAM)
  return isEnvironmentName(value) ? value : null
}

/**
 * Where switching to `name` goes: the landing page of that environment, under the app's
 * base. `name` null is the local environment, which carries no parameter.
 */
export function environmentHref(base: string, name: string | null): string {
  const root = base.endsWith('/') ? base : `${base}/`
  const query = name === null ? '' : `?${ENV_PARAM}=${encodeURIComponent(name)}`
  return `${root}dashboard${query}`
}
