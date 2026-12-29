import { request, type EnvironmentScope } from '@/api/client'
import { ApiError } from '@/api/errors'
import { isRecord, nullableStr, num, objectIn, recordsIn, str } from '@/api/shape'

/**
 * Regions (design/40-regions-and-topology.md): the fleet service's staff API, through gateway_dev.
 *
 *  - `GET /api/admin/fleet` (viewer): this control plane's jurisdiction, its regions and their nodes,
 *    with version, health, capacity, the last heartbeat and the warnings worth acting on.
 *  - `POST /api/admin/fleet/regions`, `POST .../regions/{id}/tokens`, `DELETE .../regions/{id}` and
 *    `POST .../regions/{id}/nodes/{node}/revoke` (admin).
 *
 * The fleet service is optional. Without it gateway_dev answers `404 not_available`, which
 * `getFleet` turns into `null`: a single-region install, where the control plane runs gameplay
 * itself and there is nothing to list.
 *
 * Each control plane answers only for its own jurisdiction. The console federates them by asking each
 * environment's gateway in turn (the `environment` argument); no control plane sees another's data.
 */

const BASE = '/api/admin/fleet'

export type Severity = 'warn' | 'error'

export interface FleetWarning {
  code: string
  severity: Severity
  message: string
}

export interface FleetService {
  name: string
  version: string
  healthy: boolean
  detail: string
}

export type NodeStatus = 'online' | 'stale' | 'offline' | 'revoked'
export type NodeHealth = 'ok' | 'degraded' | 'down'
export type RegionState = 'pending' | 'active' | 'removed'

export interface FleetNode {
  id: string
  version: string
  health: NodeHealth
  status: NodeStatus
  lastHeartbeat: string
  heartbeatAgeSeconds: number
  clockSkewMs: number
  certExpiresAt: string | null
  capacity: Record<string, number>
  services: FleetService[]
  warnings: FleetWarning[]
}

export interface FleetRegion {
  id: string
  label: string
  state: RegionState
  createdAt: string
  removedAt: string | null
  nodes: FleetNode[]
  warnings: FleetWarning[]
}

export interface Fleet {
  jurisdiction: { id: string; label: string }
  controlPlane: { version: string; localRegion: string; linkUrl: string; caPin: string }
  generatedAt: string
  regions: FleetRegion[]
  summary: { regions: number; nodes: number; online: number; warnings: number }
}

export interface MintedToken {
  token: string
  tokenId: string
  jurisdiction: string
  region: string
  expiresAt: string
  linkUrl: string
}

function oneOf<T extends string>(value: unknown, allowed: readonly T[], fallback: T): T {
  return allowed.find((a) => a === value) ?? fallback
}

function readWarnings(record: Record<string, unknown>, path: string): FleetWarning[] {
  return recordsIn(record, 'warnings', path).map((w) => ({
    code: str(w.code),
    // An unknown severity is read as the stronger one: a warning the UI cannot classify is not quiet.
    severity: w.severity === 'warn' ? 'warn' : 'error',
    message: str(w.message),
  }))
}

function readNode(row: Record<string, unknown>, path: string): FleetNode {
  const capacity: Record<string, number> = {}
  if (isRecord(row.capacity)) {
    for (const [key, value] of Object.entries(row.capacity)) {
      if (typeof value === 'number' && Number.isFinite(value)) capacity[key] = value
    }
  }
  return {
    id: str(row.id),
    version: str(row.version),
    health: oneOf(row.health, ['ok', 'degraded', 'down'] as const, 'down'),
    status: oneOf(row.status, ['online', 'stale', 'offline', 'revoked'] as const, 'offline'),
    lastHeartbeat: str(row.last_heartbeat),
    heartbeatAgeSeconds: num(row.heartbeat_age_seconds, Number.POSITIVE_INFINITY),
    clockSkewMs: num(row.clock_skew_ms),
    certExpiresAt: nullableStr(row.cert_expires_at),
    capacity,
    services: recordsIn(row, 'services', path).map((s) => ({
      name: str(s.name),
      version: str(s.version),
      healthy: s.healthy === true,
      detail: str(s.detail),
    })),
    warnings: readWarnings(row, path),
  }
}

export function readFleet(body: unknown, path: string): Fleet {
  const record = objectIn(body, path)
  const j = isRecord(record.jurisdiction) ? record.jurisdiction : {}
  const cp = isRecord(record.control_plane) ? record.control_plane : {}
  const sm = isRecord(record.summary) ? record.summary : {}
  return {
    jurisdiction: { id: str(j.id), label: str(j.label, str(j.id)) },
    controlPlane: {
      version: str(cp.version),
      localRegion: str(cp.local_region),
      linkUrl: str(cp.link_url),
      caPin: str(cp.ca_pin),
    },
    generatedAt: str(record.generated_at),
    regions: recordsIn(record, 'regions', path).map((r) => ({
      id: str(r.id),
      label: str(r.label, str(r.id)),
      state: oneOf(r.state, ['pending', 'active', 'removed'] as const, 'active'),
      createdAt: str(r.created_at),
      removedAt: nullableStr(r.removed_at),
      nodes: recordsIn(r, 'nodes', path).map((n) => readNode(n, path)),
      warnings: readWarnings(r, path),
    })),
    summary: {
      regions: num(sm.regions),
      nodes: num(sm.nodes),
      online: num(sm.online),
      warnings: num(sm.warnings),
    },
  }
}

/** Whether an error says the fleet service is not deployed on that control plane. */
export function isNotDeployed(error: unknown): boolean {
  return error instanceof ApiError && error.status === 404 && error.code === 'not_available'
}

/** The fleet view, or null on a control plane that runs no fleet service (a single-region install). */
export async function getFleet(
  environment?: EnvironmentScope,
  signal?: AbortSignal,
): Promise<Fleet | null> {
  try {
    return readFleet(await request<unknown>(BASE, { environment, signal }), BASE)
  } catch (error) {
    if (isNotDeployed(error)) return null
    throw error
  }
}

export async function createRegion(id: string, label: string): Promise<void> {
  await request<unknown>(`${BASE}/regions`, { method: 'POST', body: { id, label } })
}

/** Mints a one-time enrolment token. The token is in this answer and nowhere else, ever. */
export async function mintToken(region: string, ttl?: string): Promise<MintedToken> {
  const path = `${BASE}/regions/${encodeURIComponent(region)}/tokens`
  const body = objectIn(
    await request<unknown>(path, { method: 'POST', body: ttl === undefined ? {} : { ttl } }),
    path,
  )
  return {
    token: str(body.token),
    tokenId: str(body.token_id),
    jurisdiction: str(body.jurisdiction),
    region: str(body.region),
    expiresAt: str(body.expires_at),
    linkUrl: str(body.link_url),
  }
}

export async function removeRegion(region: string): Promise<void> {
  await request<unknown>(`${BASE}/regions/${encodeURIComponent(region)}`, { method: 'DELETE' })
}

export async function revokeNode(region: string, node: string): Promise<void> {
  await request<unknown>(
    `${BASE}/regions/${encodeURIComponent(region)}/nodes/${encodeURIComponent(node)}/revoke`,
    { method: 'POST' },
  )
}
