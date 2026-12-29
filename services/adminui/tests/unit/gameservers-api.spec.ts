import { HttpResponse, http } from 'msw'
import { describe, expect, it } from 'vitest'

import { getGameServers } from '@/api/dashboard'
import { ApiError } from '@/api/errors'
import {
  heartbeatAge,
  isStaleHeartbeat,
  releaseStatusKind,
  reported,
} from '@/dashboard/gameservers'
import { server } from '@/mocks/server'

describe('getGameServers', () => {
  it('reads the head, the servers and the degraded list from the fixture', async () => {
    const result = await getGameServers()

    expect(result.headChannel).toBe('staging')
    expect(result.headReleaseId).toBe('42')
    expect(result.degraded).toEqual([])
    expect(result.servers.map((s) => [s.serverId, s.releaseStatus])).toEqual([
      ['gs-1', 'current'],
      ['gs-2', 'behind'],
      ['gs-3', 'unknown'],
    ])
    expect(result.servers[0]).toMatchObject({
      internalAddr: 'gs-1:27015',
      state: 'busy',
      playersConnected: 5,
      capacity: 8,
      build: '1.8.0-4f2a9c1',
      configRelease: '17',
      docsReleaseId: '42',
      docsStagedReleaseId: null,
    })
  })

  it('keeps a server that reports nothing as nulls, not empty strings or zeros', async () => {
    const result = await getGameServers()
    expect(result.servers[2]).toMatchObject({
      build: null,
      configRelease: null,
      docsReleaseId: null,
      docsStagedReleaseId: null,
      reportedAt: null,
    })
  })

  it('reads an unrecognised status as unknown, never as current', async () => {
    server.use(
      http.get('/api/admin/dashboard/gameservers', () =>
        HttpResponse.json({
          head: { channel: 'live', release_id: '9' },
          servers: [{ server_id: 'gs-9', release_status: 'excellent' }],
        }),
      ),
    )
    const result = await getGameServers()
    expect(result.servers[0].releaseStatus).toBe('unknown')
    expect(result.degraded).toEqual([])
  })

  it('reads a missing head as null', async () => {
    server.use(
      http.get('/api/admin/dashboard/gameservers', () => HttpResponse.json({ servers: [] })),
    )
    const result = await getGameServers()
    expect(result.headReleaseId).toBeNull()
    expect(result.servers).toEqual([])
  })

  it('rejects a body with no servers array', async () => {
    server.use(http.get('/api/admin/dashboard/gameservers', () => HttpResponse.json({ head: {} })))
    await expect(getGameServers()).rejects.toBeInstanceOf(ApiError)
  })

  it('surfaces a refusal as an ApiError with the status', async () => {
    server.use(
      http.get('/api/admin/dashboard/gameservers', () =>
        HttpResponse.json({ error: { code: 'insufficient_role', message: 'no' } }, { status: 403 }),
      ),
    )
    await expect(getGameServers()).rejects.toMatchObject({ status: 403 })
  })
})

describe('game server presentation rules', () => {
  it('maps the status to a chip kind', () => {
    expect(releaseStatusKind('current')).toBe('ok')
    expect(releaseStatusKind('behind')).toBe('warn')
    expect(releaseStatusKind('unknown')).toBe('neutral')
  })

  it('formats a heartbeat age', () => {
    expect(heartbeatAge(0.4)).toBe('just now')
    expect(heartbeatAge(-3)).toBe('just now')
    expect(heartbeatAge(Number.NaN)).toBe('just now')
    expect(heartbeatAge(12)).toBe('12 s ago')
    expect(heartbeatAge(180)).toBe('3 min ago')
    expect(heartbeatAge(7200)).toBe('2 h ago')
  })

  it('calls a heartbeat stale after two missed beats', () => {
    expect(isStaleHeartbeat(5)).toBe(false)
    expect(isStaleHeartbeat(12)).toBe(false)
    expect(isStaleHeartbeat(13)).toBe(true)
  })

  it('writes an unreported field in words', () => {
    expect(reported(null)).toBe('Not reported')
    expect(reported('')).toBe('Not reported')
    expect(reported('17')).toBe('17')
  })
})
