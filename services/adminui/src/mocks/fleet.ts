import { http, HttpResponse } from 'msw'

/**
 * The fleet service (design/40), in the fixture API.
 *
 * One jurisdiction with three regions, so every state of the Fleet page can be seen:
 *
 *  - `west-1`, two nodes online, one of them a minor release behind (a drift warning);
 *  - `east-1`, one node whose heartbeat stopped (offline, and the region with it);
 *  - `south-1`, created but not enrolled yet (pending).
 *
 * A minted token is a fixed fake: it has the real prefix and is shown once, but enrols nothing.
 */

interface MockRegion {
  id: string
  label: string
  state: 'pending' | 'active' | 'removed'
  created_at: string
  removed_at: string | null
  nodes: Record<string, unknown>[]
  warnings: { code: string; severity: string; message: string }[]
}

const CREATED = '2026-11-01T09:00:00Z'

function iso(secondsAgo: number): string {
  return new Date(Date.now() - secondsAgo * 1000).toISOString()
}

function node(
  id: string,
  version: string,
  ageSeconds: number,
  extra: Record<string, unknown> = {},
) {
  return {
    id,
    version,
    health: 'ok',
    status: ageSeconds <= 45 ? 'online' : ageSeconds <= 300 ? 'stale' : 'offline',
    last_heartbeat: iso(ageSeconds),
    heartbeat_age_seconds: ageSeconds,
    clock_skew_ms: 120,
    cert_expires_at: new Date(Date.now() + 5 * 86400 * 1000).toISOString(),
    capacity: { servers_ready: 3, servers_busy: 1 },
    services: [
      { name: 'allocator', version, healthy: true },
      { name: 'gameplay-proxy', version, healthy: true },
    ],
    warnings: [] as { code: string; severity: string; message: string }[],
    ...extra,
  }
}

function seed(): MockRegion[] {
  return [
    {
      id: 'west-1',
      label: 'West 1',
      state: 'active',
      created_at: CREATED,
      removed_at: null,
      nodes: [
        node('node-1', 'v1.4.0', 6),
        node('node-2', 'v1.3.2', 9, {
          warnings: [
            {
              code: 'version_drift',
              severity: 'warn',
              message: 'the agent runs v1.3.2, the control plane runs v1.4.0',
            },
          ],
        }),
      ],
      warnings: [],
    },
    {
      id: 'east-1',
      label: 'East 1',
      state: 'active',
      created_at: CREATED,
      removed_at: null,
      nodes: [
        node('node-1', 'v1.4.0', 3600, {
          health: 'down',
          warnings: [{ code: 'offline', severity: 'error', message: 'no heartbeat for 1h0m0s' }],
        }),
      ],
      warnings: [
        {
          code: 'region_offline',
          severity: 'error',
          message:
            'no node of this region has sent a heartbeat recently: matches cannot be placed here',
        },
      ],
    },
    {
      id: 'south-1',
      label: 'South 1',
      state: 'pending',
      created_at: CREATED,
      removed_at: null,
      nodes: [],
      warnings: [
        {
          code: 'not_enrolled',
          severity: 'warn',
          message:
            "no node of this region has enrolled yet: mint a token and run the region's agent with it",
        },
      ],
    },
  ]
}

let regions = seed()

/** Puts the fixture back as it started; tests call it between cases. */
export function resetFleetMock(): void {
  regions = seed()
}

function body() {
  const active = regions.filter((r) => r.state !== 'removed')
  const nodes = active.flatMap((r) => r.nodes)
  return {
    jurisdiction: { id: 'core', label: 'Core' },
    control_plane: {
      version: 'v1.4.0',
      local_region: 'default',
      link_url: 'https://play.example.com:7443',
      ca_pin: 'sha256:E4t8TTGg5uySsy1KY5M8T1GBxPGxl6-gy2Elp1XpK5A',
    },
    generated_at: new Date().toISOString(),
    regions,
    summary: {
      regions: active.length,
      nodes: nodes.length,
      online: nodes.filter((n) => n.status === 'online').length,
      warnings:
        regions.reduce((sum, r) => sum + r.warnings.length, 0) +
        nodes.reduce((sum, n) => sum + (n.warnings as unknown[]).length, 0),
    },
  }
}

function error(status: number, code: string, message: string) {
  return HttpResponse.json({ error: { code, message, request_id: 'mock' } }, { status })
}

export const fleetHandlers = [
  http.get('/api/admin/fleet', () => HttpResponse.json(body())),

  http.post('/api/admin/fleet/regions', async ({ request }) => {
    const input = (await request.json()) as { id?: string; label?: string }
    const id = input.id ?? ''
    if (!/^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$/.test(id)) {
      return error(
        400,
        'invalid_region',
        'a region id is 1-32 lowercase letters, digits and dashes',
      )
    }
    if (id === 'default' || regions.some((r) => r.id === id)) {
      return error(
        409,
        'region_exists',
        'a region with this id exists or existed; ids are not reused',
      )
    }
    regions.push({
      id,
      label: input.label || id,
      state: 'pending',
      created_at: new Date().toISOString(),
      removed_at: null,
      nodes: [],
      warnings: [],
    })
    return HttpResponse.json({ id, label: input.label ?? '', created_at: CREATED }, { status: 201 })
  }),

  http.post('/api/admin/fleet/regions/:region/tokens', ({ params }) => {
    const region = regions.find((r) => r.id === params.region)
    if (region === undefined) return error(404, 'region_not_found', 'no such region')
    if (region.state === 'removed')
      return error(409, 'region_removed', 'the region has been removed')
    return HttpResponse.json(
      {
        token: 'otomo-enrol-1.eyJqIjoiY29yZSIsInIiOiJtb2NrIn0',
        token_id: '00000000000000a1',
        jurisdiction: 'core',
        region: region.id,
        expires_at: new Date(Date.now() + 24 * 3600 * 1000).toISOString(),
        link_url: 'https://play.example.com:7443',
      },
      { status: 201 },
    )
  }),

  http.delete('/api/admin/fleet/regions/:region', ({ params }) => {
    const region = regions.find((r) => r.id === params.region)
    if (region === undefined) return error(404, 'region_not_found', 'no such region')
    if (region.state === 'removed')
      return error(409, 'region_removed', 'the region has already been removed')
    region.state = 'removed'
    region.removed_at = new Date().toISOString()
    for (const n of region.nodes) n.status = 'revoked'
    return HttpResponse.json({
      id: region.id,
      label: region.label,
      created_at: region.created_at,
      removed_at: region.removed_at,
    })
  }),

  http.post('/api/admin/fleet/regions/:region/nodes/:node/revoke', ({ params }) => {
    const region = regions.find((r) => r.id === params.region)
    const n = region?.nodes.find((x) => x.id === params.node)
    if (n === undefined) return error(404, 'node_not_found', 'no such node in that region')
    n.status = 'revoked'
    n.warnings = []
    return HttpResponse.json({ region: params.region, node: params.node, revoked_certificates: 1 })
  }),
]
