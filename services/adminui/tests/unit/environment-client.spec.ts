import { HttpResponse, http } from 'msw'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import {
  LOCAL_SCOPE,
  request,
  resetClient,
  scopeFor,
  setAccessToken,
  setActiveEnvironment,
  setMutationGate,
  setOutcomeObserver,
  setRefreshHandler,
  stream,
  uploadWithProgress,
} from '@/api/client'
import { ApiError } from '@/api/errors'
import { server } from '@/mocks/server'

/**
 * The client's environment handling: the prefix a relayed environment's calls carry, the
 * token each environment keeps to itself, the gate every change passes, and the report of
 * an environment that cannot be reached.
 */

const STAGING = scopeFor('staging')

interface Seen {
  url: string
  auth: string | null
}

/** Answers one path under any prefix and records what arrived. */
function record(path: string): Seen[] {
  const seen: Seen[] = []
  server.use(
    http.all(`*${path}`, ({ request: req }) => {
      seen.push({ url: new URL(req.url).pathname, auth: req.headers.get('authorization') })
      return HttpResponse.json({ ok: true })
    }),
  )
  return seen
}

beforeEach(() => {
  resetClient()
})

describe('the environment prefix', () => {
  it('sends the local environment’s calls unprefixed', async () => {
    const seen = record('/api/admin/ping')
    await request('/api/admin/ping')
    expect(seen.map((s) => s.url)).toEqual(['/api/admin/ping'])
  })

  it('prefixes every call of a relayed environment with /env/<name>', async () => {
    const seen = record('/api/admin/ping')
    setActiveEnvironment(STAGING)
    await request('/api/admin/ping')
    expect(seen.map((s) => s.url)).toEqual(['/env/staging/api/admin/ping'])
  })

  it('prefixes the sign-in calls too, which is how each environment gets its own session', async () => {
    const seen = record('/admin-auth/login')
    setActiveEnvironment(STAGING)
    const { requestUnauthenticated } = await import('@/api/client')
    await requestUnauthenticated('/admin-auth/login', { method: 'POST', body: {} })
    expect(seen.map((s) => s.url)).toEqual(['/env/staging/admin-auth/login'])
  })

  it('prefixes streams and uploads', async () => {
    const seen = record('/api/admin/dashboard/logs/tail')
    setActiveEnvironment(STAGING)
    await stream('/api/admin/dashboard/logs/tail')
    expect(seen.map((s) => s.url)).toEqual(['/env/staging/api/admin/dashboard/logs/tail'])

    const opened: string[] = []
    class FakeXhr {
      upload = {} as Record<string, unknown>
      status = 201
      responseText = '{}'
      responseType = ''
      onload: (() => void) | null = null
      open(_method: string, url: string): void {
        opened.push(url)
      }
      setRequestHeader(): void {}
      send(): void {
        queueMicrotask(() => this.onload?.())
      }
    }
    vi.stubGlobal('XMLHttpRequest', FakeXhr)
    await uploadWithProgress('/api/admin/config/packs', new Blob(['x']))
    vi.unstubAllGlobals()
    expect(opened).toEqual(['/env/staging/api/admin/config/packs'])
  })

  it('lets a call name its environment, whichever one the page is in', async () => {
    const seen = record('/api/admin/environments')
    setActiveEnvironment(STAGING)
    await request('/api/admin/environments', { environment: LOCAL_SCOPE })
    expect(seen.map((s) => s.url)).toEqual(['/api/admin/environments'])
  })

  it('encodes the name rather than trusting it', () => {
    expect(scopeFor('a/b').prefix).toBe('/env/a%2Fb')
  })
})

describe('tokens are kept per environment', () => {
  it('sends each environment its own token and never the other’s', async () => {
    const seen = record('/api/admin/ping')
    setAccessToken('local-token', LOCAL_SCOPE)
    setAccessToken('staging-token', STAGING)

    setActiveEnvironment(STAGING)
    await request('/api/admin/ping')
    await request('/api/admin/ping', { environment: LOCAL_SCOPE })

    expect(seen).toEqual([
      { url: '/env/staging/api/admin/ping', auth: 'Bearer staging-token' },
      { url: '/api/admin/ping', auth: 'Bearer local-token' },
    ])
  })

  it('sends no token to an environment that has none, even if another has one', async () => {
    const seen = record('/api/admin/ping')
    setAccessToken('local-token', LOCAL_SCOPE)
    setActiveEnvironment(STAGING)
    await request('/api/admin/ping')
    expect(seen[0].auth).toBeNull()
  })

  it('refreshes the environment that was refused, once, and not the other one', async () => {
    const handler = vi.fn(async (key: string) => {
      setAccessToken(`fresh-${key}`, key === 'staging' ? STAGING : LOCAL_SCOPE)
    })
    setRefreshHandler(handler)
    setAccessToken('stale', STAGING)
    setAccessToken('local-token', LOCAL_SCOPE)
    setActiveEnvironment(STAGING)

    const auths: (string | null)[] = []
    server.use(
      http.get('*/env/staging/api/admin/ping', ({ request: req }) => {
        auths.push(req.headers.get('authorization'))
        return req.headers.get('authorization') === 'Bearer fresh-staging'
          ? HttpResponse.json({ ok: true })
          : HttpResponse.json(
              { error: { code: 'expired', message: 'expired', request_id: 'r' } },
              { status: 401 },
            )
      }),
    )

    await request('/api/admin/ping')
    expect(handler).toHaveBeenCalledTimes(1)
    expect(handler).toHaveBeenCalledWith('staging')
    expect(auths).toEqual(['Bearer stale', 'Bearer fresh-staging'])
  })

  it('a refresh for one environment does not satisfy a refusal in another', async () => {
    const handler = vi.fn(async () => undefined)
    setRefreshHandler(handler)
    server.use(
      http.get('*/api/admin/ping', () =>
        HttpResponse.json(
          { error: { code: 'expired', message: 'expired', request_id: 'r' } },
          { status: 401 },
        ),
      ),
    )
    // A new token for staging arrives while a local call is in flight: the local call
    // must still refresh local, not be waved through on staging's account.
    const local = request('/api/admin/ping').catch((e: unknown) => e)
    setAccessToken('staging-token', STAGING)
    await local
    expect(handler).toHaveBeenCalledWith('local')
  })
})

describe('the mutation gate', () => {
  it('is not asked about reads', async () => {
    record('/api/admin/ping')
    const gate = vi.fn(async () => undefined)
    setMutationGate(gate)
    await request('/api/admin/ping')
    await stream('/api/admin/ping')
    expect(gate).not.toHaveBeenCalled()
  })

  it('is asked before every change, with the environment and the unprefixed path', async () => {
    const seen = record('/api/admin/ping')
    const gate = vi.fn(async () => undefined)
    setMutationGate(gate)
    setActiveEnvironment(STAGING)
    await request('/api/admin/ping', { method: 'PUT', body: {} })
    await request('/api/admin/ping', { method: 'delete' })
    expect(gate).toHaveBeenNthCalledWith(1, {
      environment: STAGING,
      method: 'PUT',
      path: '/api/admin/ping',
    })
    expect(gate).toHaveBeenNthCalledWith(2, {
      environment: STAGING,
      method: 'DELETE',
      path: '/api/admin/ping',
    })
    expect(seen).toHaveLength(2)
  })

  it('stops the call when the gate refuses, and sends nothing', async () => {
    const seen = record('/api/admin/ping')
    setMutationGate(async () => {
      throw new ApiError({ status: 0, code: 'declined', message: 'no', requestId: null })
    })
    await expect(request('/api/admin/ping', { method: 'POST' })).rejects.toMatchObject({
      code: 'declined',
    })
    expect(seen).toHaveLength(0)
  })

  it('does not ask about a POST that only asks a question', async () => {
    record('/api/admin/preview')
    const gate = vi.fn(async () => undefined)
    setMutationGate(gate)
    await request('/api/admin/preview', { method: 'POST', body: {}, mutates: false })
    expect(gate).not.toHaveBeenCalled()
  })

  it('asks once for a call that is retried after a refresh', async () => {
    const gate = vi.fn(async () => undefined)
    setMutationGate(gate)
    setRefreshHandler(async () => setAccessToken('fresh', LOCAL_SCOPE))
    setAccessToken('stale', LOCAL_SCOPE)
    server.use(
      http.put('*/api/admin/ping', ({ request: req }) =>
        req.headers.get('authorization') === 'Bearer fresh'
          ? HttpResponse.json({ ok: true })
          : HttpResponse.json(
              { error: { code: 'expired', message: 'expired', request_id: 'r' } },
              { status: 401 },
            ),
      ),
    )
    await request('/api/admin/ping', { method: 'PUT' })
    expect(gate).toHaveBeenCalledTimes(1)
  })

  it('lets a read leave in the same turn when no gate applies', async () => {
    record('/api/admin/ping')
    let called = false
    server.events.on('request:start', () => {
      called = true
    })
    const pending = request('/api/admin/ping')
    // One microtask turn is enough for the fetch to have been issued.
    await Promise.resolve()
    await Promise.resolve()
    expect(called).toBe(true)
    await pending
    server.events.removeAllListeners()
  })
})

describe('an environment that cannot be reached', () => {
  const down = {
    error: {
      code: 'env_unreachable',
      message: 'That environment cannot be reached right now.',
      hint: 'Check the tunnel.',
      request_id: 'r',
    },
  }

  it('is reported to the observer with the environment it was about', async () => {
    const observer = vi.fn()
    setOutcomeObserver(observer)
    server.use(
      http.get('*/env/staging/api/admin/ping', () => HttpResponse.json(down, { status: 502 })),
    )
    setActiveEnvironment(STAGING)
    await expect(request('/api/admin/ping')).rejects.toMatchObject({ code: 'env_unreachable' })
    expect(observer).toHaveBeenCalledWith(
      STAGING,
      expect.objectContaining({ code: 'env_unreachable' }),
    )
  })

  it('is reported as answered again once a call gets through', async () => {
    const observer = vi.fn()
    setOutcomeObserver(observer)
    record('/api/admin/ping')
    setActiveEnvironment(STAGING)
    await request('/api/admin/ping')
    expect(observer).toHaveBeenCalledWith(STAGING, null)
  })

  it('does not take an ordinary refusal for an outage', async () => {
    const observer = vi.fn()
    setOutcomeObserver(observer)
    server.use(
      http.get('*/api/admin/ping', () =>
        HttpResponse.json(
          { error: { code: 'insufficient_role', message: 'no', request_id: 'r' } },
          { status: 403 },
        ),
      ),
    )
    await expect(request('/api/admin/ping')).rejects.toBeInstanceOf(ApiError)
    expect(observer).toHaveBeenLastCalledWith(LOCAL_SCOPE, null)
  })
})
