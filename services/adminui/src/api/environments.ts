import { LOCAL_SCOPE, request, type EnvironmentScope } from '@/api/client'
import { arrayIn, isRecord, objectIn, str, wrongShape } from '@/api/shape'

/**
 * Which environments this console can work in, and which one a server says it is.
 *
 * Two endpoints of gateway_dev (services/gateway_dev, internal/envrelay):
 *
 *  - `GET /api/admin/env` is answered by every gateway from its own build profile. It is
 *    the authority on what an environment IS: the UI compares it with the environment the
 *    person chose, and refuses to work when they differ.
 *  - `GET /api/admin/environments` is answered only by the local gateway, from its registry,
 *    with a reachability probe of each remote one (cached by the server for about 15 s).
 *
 * Both are `viewer` reads. The list is always asked of the local environment, so it carries
 * the local session's token whichever environment the page is showing.
 */

export type EnvironmentKind = 'production' | 'staging' | 'dev' | 'unknown'

/** What a server says about itself. */
export interface EnvironmentSelf {
  name: string
  kind: EnvironmentKind
  label: string
}

/** One row of the environment list. */
export interface EnvironmentEntry extends EnvironmentSelf {
  /** True for the environment that serves this page; it is reached without a prefix. */
  local: boolean
  reachable: boolean
  /** RFC 3339, when the environment stopped answering; null while it does. */
  unreachableSince: string | null
}

function kindIn(value: unknown): EnvironmentKind {
  // A kind this build does not know is treated as production: the safest reading.
  return value === 'staging' || value === 'dev' || value === 'production' ? value : 'unknown'
}

export function readSelf(body: unknown, path: string): EnvironmentSelf {
  const record = objectIn(body, path)
  const name = str(record.name)
  if (name === '') throw wrongShape(path, 'an environment with a name')
  return { name, kind: kindIn(record.kind), label: str(record.label, name) }
}

export async function fetchEnvironmentSelf(
  environment?: EnvironmentScope,
  signal?: AbortSignal,
): Promise<EnvironmentSelf> {
  const path = '/api/admin/env'
  return readSelf(await request<unknown>(path, { environment, signal }), path)
}

export async function listEnvironments(signal?: AbortSignal): Promise<EnvironmentEntry[]> {
  const path = '/api/admin/environments'
  const body = await request<unknown>(path, { environment: LOCAL_SCOPE, signal })
  return arrayIn(body, 'environments', path)
    .filter(isRecord)
    .map((row) => ({
      ...readSelf(row, path),
      local: row.local === true,
      reachable: row.reachable !== false,
      unreachableSince: typeof row.unreachable_since === 'string' ? row.unreachable_since : null,
    }))
}
