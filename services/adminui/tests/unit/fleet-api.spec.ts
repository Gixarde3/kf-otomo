import { HttpResponse, http } from 'msw'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'

import { setAccessToken } from '@/api/client'
import { getFleet, mintToken, readFleet } from '@/api/fleet'
import { capacityText, isValidRegionId, nodeStatusKind, skewText, versionText } from '@/fleet/model'
import { resetFleetMock } from '@/mocks/fleet'
import { server } from '@/mocks/server'

/**
 * The fleet API client against the fixture: the view's shape, a control plane without the fleet
 * service read as "single region" rather than as a failure, and the one-time token.
 */

beforeEach(() => {
  setAccessToken('test-token')
  resetFleetMock()
})

afterEach(() => {
  setAccessToken(null)
})

describe('getFleet', () => {
  it('reads jurisdiction, regions, nodes and warnings', async () => {
    const fleet = await getFleet()
    expect(fleet).not.toBeNull()
    expect(fleet!.jurisdiction).toEqual({ id: 'core', label: 'Core' })
    expect(fleet!.controlPlane.version).toBe('v1.4.0')
    expect(fleet!.regions.map((r) => [r.id, r.state])).toEqual([
      ['west-1', 'active'],
      ['east-1', 'active'],
      ['south-1', 'pending'],
    ])
    const west = fleet!.regions[0]
    expect(west.nodes[1].warnings[0]).toMatchObject({ code: 'version_drift', severity: 'warn' })
    expect(west.nodes[0].capacity).toEqual({ servers_ready: 3, servers_busy: 1 })
    expect(fleet!.regions[1].nodes[0].status).toBe('offline')
  })

  it('reads a 404 not_available as a single-region install, not a failure', async () => {
    server.use(
      http.get('/api/admin/fleet', () =>
        HttpResponse.json(
          {
            error: {
              code: 'not_available',
              message: 'this service is not available on this deployment',
              request_id: 'x',
            },
          },
          { status: 404 },
        ),
      ),
    )
    expect(await getFleet()).toBeNull()
  })

  it('still fails on any other error', async () => {
    server.use(
      http.get('/api/admin/fleet', () =>
        HttpResponse.json(
          { error: { code: 'internal_error', message: 'x', request_id: 'x' } },
          { status: 500 },
        ),
      ),
    )
    await expect(getFleet()).rejects.toMatchObject({ status: 500 })
  })

  it('reads an unknown severity as an error and an unknown status as offline', () => {
    const fleet = readFleet(
      {
        regions: [
          {
            id: 'a',
            state: 'active',
            nodes: [
              {
                id: 'n',
                status: 'exploded',
                health: 'ok',
                services: [],
                warnings: [{ code: 'x', severity: 'odd', message: 'm' }],
              },
            ],
            warnings: [],
          },
        ],
      },
      '/api/admin/fleet',
    )
    const node = fleet.regions[0].nodes[0]
    expect(node.status).toBe('offline')
    expect(node.warnings[0].severity).toBe('error')
  })
})

describe('mintToken', () => {
  it('returns the token once, with its region and expiry', async () => {
    const minted = await mintToken('west-1')
    expect(minted.token.startsWith('otomo-enrol-1.')).toBe(true)
    expect(minted.region).toBe('west-1')
    expect(Date.parse(minted.expiresAt)).toBeGreaterThan(Date.now())
  })

  it('refuses a region that does not exist', async () => {
    await expect(mintToken('nowhere')).rejects.toMatchObject({
      status: 404,
      code: 'region_not_found',
    })
  })
})

describe('fleet model', () => {
  it('words the pool, the versions and the skew', async () => {
    const fleet = await getFleet()
    const node = fleet!.regions[0].nodes[0]
    expect(capacityText(node)).toBe('1 busy, 3 ready')
    expect(capacityText({ ...node, capacity: {} })).toBe('Not reported')
    expect(versionText(node)).toBe('v1.4.0 (allocator v1.4.0, gameplay-proxy v1.4.0)')
    expect(versionText({ ...node, version: '', services: [] })).toBe('Not reported')
    expect(skewText(120)).toBe('')
    expect(skewText(-3000)).toBe('-3 s')
    expect(skewText(180_000)).toBe('+3 min')
    expect(nodeStatusKind('revoked')).toBe('neutral')
  })

  it('accepts the region ids the server accepts', () => {
    for (const ok of ['a', 'west-1', 'x'.repeat(32)]) expect(isValidRegionId(ok)).toBe(true)
    for (const bad of ['', '-a', 'a-', 'West', 'a_b', 'x'.repeat(33)])
      expect(isValidRegionId(bad)).toBe(false)
  })
})
