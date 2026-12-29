import { HttpResponse, http } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import {
  activeEnvironment,
  LOCAL_SCOPE,
  request,
  resetClient,
  scopeFor,
  setAccessToken,
  setOutcomeObserver,
} from '@/api/client'
import { server } from '@/mocks/server'
import { setLocationAssigner, useEnvironmentStore } from '@/stores/environment'
import { useSessionStore } from '@/stores/session'

/**
 * Which environment the page is in, whether the server agrees, and what each environment's
 * session looks like next to the other's.
 */

const env = vi.hoisted(() => ({ environment: 'live' }))

vi.mock('@/api/env', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/env')>()
  return {
    ...actual,
    envConfig: () => ({ ...actual.envConfig(), environment: env.environment }),
  }
})

const STAGING = scopeFor('staging')

function selfAnswer(body: Record<string, unknown>, where = '*/api/admin/env') {
  return http.get(where, () => HttpResponse.json(body))
}

beforeEach(() => {
  setActivePinia(createPinia())
  resetClient()
  env.environment = 'live'
  setLocationAssigner(null)
})

describe('choosing the environment from the address', () => {
  it('no ?env is the environment that served the page, and points the client at it', () => {
    const store = useEnvironmentStore()
    store.choose(null)
    expect(store.isLocal).toBe(true)
    expect(store.name).toBe('production')
    expect(store.shownProfile).toBe('production')
    expect(activeEnvironment()).toEqual(LOCAL_SCOPE)
  })

  it('names a relayed environment, which the client then prefixes', () => {
    const store = useEnvironmentStore()
    store.choose('staging')
    expect(store.isLocal).toBe(false)
    expect(store.scope).toEqual(STAGING)
    expect(activeEnvironment()).toEqual(STAGING)
    // Before the server has said anything, the name is the best guess for the banner,
    // and nothing is trusted for the confirmation: unknown is strict.
    expect(store.shownProfile).toBe('staging')
    expect(store.guardedProfile).toBe('unknown')
    expect(store.requiresConfirmation).toBe(true)
  })

  it('treats the local environment’s own name as local', () => {
    const store = useEnvironmentStore()
    store.choose('production')
    expect(store.isLocal).toBe(true)
  })

  it('maps the profile names: live is production', () => {
    env.environment = 'staging'
    const store = useEnvironmentStore()
    store.choose(null)
    expect(store.name).toBe('staging')
    expect(store.requiresConfirmation).toBe(false)
  })
})

describe('trusting the server over the choice', () => {
  it('accepts a relayed environment that is the one chosen', async () => {
    server.use(
      selfAnswer(
        { name: 'staging', kind: 'staging', label: 'Test copy of the game' },
        '*/env/staging/api/admin/env',
      ),
    )
    const store = useEnvironmentStore()
    store.choose('staging')
    setAccessToken('t', STAGING)
    await store.verify()
    expect(store.verification).toBe('ok')
    expect(store.mayChange).toBe(true)
    expect(store.requiresConfirmation).toBe(false)
    expect(store.label).toBe('Test copy of the game')
  })

  it('blocks when the environment chosen as staging says it is production', async () => {
    server.use(
      selfAnswer(
        { name: 'production', kind: 'production', label: 'Live game' },
        '*/env/staging/api/admin/env',
      ),
    )
    const store = useEnvironmentStore()
    store.choose('staging')
    setAccessToken('t', STAGING)
    await store.verify()
    expect(store.verification).toBe('mismatch')
    expect(store.mayChange).toBe(false)
    expect(store.mismatch).toEqual({
      chosen: 'the test copy of the game',
      reported: 'the live game',
      reportedName: 'production',
    })
    // And it is production for every safety decision from now on.
    expect(store.requiresConfirmation).toBe(true)
  })

  it('blocks a relayed environment that answers under a different name', async () => {
    server.use(
      selfAnswer({ name: 'lab', kind: 'staging', label: 'Lab' }, '*/env/staging/api/admin/env'),
    )
    const store = useEnvironmentStore()
    store.choose('staging')
    setAccessToken('t', STAGING)
    await store.verify()
    expect(store.verification).toBe('mismatch')
  })

  it('holds a relayed environment to the kind the registry listed', async () => {
    server.use(
      http.get('*/api/admin/environments', () =>
        HttpResponse.json({
          environments: [
            {
              name: 'production',
              kind: 'production',
              label: 'Live game',
              local: true,
              reachable: true,
            },
            { name: 'staging', kind: 'staging', label: 'Test copy', local: false, reachable: true },
          ],
        }),
      ),
      selfAnswer(
        { name: 'staging', kind: 'production', label: 'Test copy' },
        '*/env/staging/api/admin/env',
      ),
    )
    const store = useEnvironmentStore()
    store.choose('staging')
    setAccessToken('local', LOCAL_SCOPE)
    setAccessToken('t', STAGING)
    await store.loadEntries()
    expect(store.expected).toBe('staging')
    await store.verify()
    expect(store.verification).toBe('mismatch')
  })

  it('checks the local environment against what its own env.json says', async () => {
    server.use(selfAnswer({ name: 'staging', kind: 'staging', label: 'Test copy' }))
    const store = useEnvironmentStore()
    store.choose(null) // env.json says live
    setAccessToken('t', LOCAL_SCOPE)
    await store.verify()
    expect(store.verification).toBe('mismatch')
  })

  it('accepts a gateway too old to answer, for the local environment only', async () => {
    server.use(
      http.get('*/api/admin/env', () =>
        HttpResponse.json(
          { error: { code: 'not_found', message: 'x', request_id: 'r' } },
          { status: 404 },
        ),
      ),
    )
    const store = useEnvironmentStore()
    store.choose(null)
    setAccessToken('t', LOCAL_SCOPE)
    await store.verify()
    expect(store.verification).toBe('ok')

    server.use(
      http.get('*/env/staging/api/admin/env', () =>
        HttpResponse.json(
          { error: { code: 'not_found', message: 'x', request_id: 'r' } },
          { status: 404 },
        ),
      ),
    )
    store.choose('staging')
    setAccessToken('t', STAGING)
    await store.verify()
    expect(store.verification).not.toBe('ok')
    expect(store.mayChange).toBe(false)
  })

  it('stays idle without a session rather than calling it a mismatch', async () => {
    const store = useEnvironmentStore()
    store.choose('staging')
    await store.verify()
    expect(store.verification).toBe('idle')
    expect(store.mayChange).toBe(false)
  })
})

describe('an environment that does not answer', () => {
  const down = () =>
    HttpResponse.json(
      { error: { code: 'env_unreachable', message: 'down', hint: 'tunnel', request_id: 'r' } },
      { status: 502 },
    )

  it('is remembered with the time it first failed, and cleared by the next answer', async () => {
    const store = useEnvironmentStore()
    store.choose('staging')
    setOutcomeObserver(store.noteOutcome)
    setAccessToken('t', STAGING)

    server.use(http.get('*/env/staging/api/admin/env', () => down()))
    const before = Date.now()
    await store.verify()
    expect(store.verification).toBe('unreachable')
    expect(store.unreachable?.code).toBe('env_unreachable')
    const since = store.unreachable?.since
    expect(since?.getTime()).toBeGreaterThanOrEqual(before)

    // A second failure does not move the start of the outage.
    await store.verify()
    expect(store.unreachable?.since).toBe(since)

    server.use(
      selfAnswer(
        { name: 'staging', kind: 'staging', label: 'Test copy' },
        '*/env/staging/api/admin/env',
      ),
    )
    await store.verify()
    expect(store.unreachable).toBeNull()
    expect(store.verification).toBe('ok')
  })

  it('only counts calls to the environment on screen', async () => {
    const store = useEnvironmentStore()
    store.choose('staging')
    setOutcomeObserver(store.noteOutcome)
    server.use(http.get('*/api/admin/environments', () => down()))
    setAccessToken('local', LOCAL_SCOPE)
    await expect(
      request('/api/admin/environments', { environment: LOCAL_SCOPE }),
    ).rejects.toBeTruthy()
    expect(store.unreachable).toBeNull()
  })

  it('does not disturb the other environment: the local list still loads', async () => {
    const store = useEnvironmentStore()
    store.choose('staging')
    setOutcomeObserver(store.noteOutcome)
    server.use(
      http.get('*/env/staging/api/admin/env', () => down()),
      http.get('*/api/admin/environments', () =>
        HttpResponse.json({
          environments: [
            {
              name: 'production',
              kind: 'production',
              label: 'Live game',
              local: true,
              reachable: true,
            },
            {
              name: 'staging',
              kind: 'staging',
              label: 'Test copy',
              local: false,
              reachable: false,
            },
          ],
        }),
      ),
    )
    setAccessToken('local', LOCAL_SCOPE)
    setAccessToken('t', STAGING)
    await store.verify()
    await store.loadEntries()
    expect(store.unreachable).not.toBeNull()
    expect(store.entries.map((entry) => entry.name)).toEqual(['production', 'staging'])
    expect(store.entries[0].local).toBe(true)
  })
})

describe('the list of environments', () => {
  it('starts as the local environment and the one on screen', () => {
    const store = useEnvironmentStore()
    store.choose('staging')
    expect(store.entries.map((entry) => [entry.name, entry.local])).toEqual([
      ['production', true],
      ['staging', false],
    ])
  })

  it('is read from the local environment even while another is on screen, refreshing a missing local session quietly', async () => {
    const store = useEnvironmentStore()
    store.choose('staging')
    let refreshed = 0
    server.use(
      http.post('*/admin-auth/refresh', ({ request: req }) => {
        refreshed += 1
        expect(new URL(req.url).pathname).toBe('/admin-auth/refresh')
        return HttpResponse.json({
          access_token: 'local-fresh',
          expires_in: 900,
          user: { id: 'u', name: 'N', roles: ['viewer'] },
        })
      }),
      http.get('*/api/admin/environments', ({ request: req }) => {
        expect(req.headers.get('authorization')).toBe('Bearer local-fresh')
        return HttpResponse.json({
          environments: [
            {
              name: 'production',
              kind: 'production',
              label: 'Live game',
              local: true,
              reachable: true,
            },
            { name: 'staging', kind: 'staging', label: 'Test copy', local: false, reachable: true },
          ],
        })
      }),
    )
    await store.loadEntries()
    expect(refreshed).toBe(1)
    expect(store.entries).toHaveLength(2)
  })

  it('keeps what it had when there is no local session to ask with', async () => {
    const store = useEnvironmentStore()
    store.choose('staging')
    server.use(
      http.post('*/admin-auth/refresh', () =>
        HttpResponse.json(
          { error: { code: 'invalid_credentials', message: 'x', request_id: 'r' } },
          { status: 401 },
        ),
      ),
    )
    await store.loadEntries()
    expect(store.entries.map((entry) => entry.name)).toEqual(['production', 'staging'])
  })

  it('switching opens the other environment by address, and the local one with no parameter', () => {
    const store = useEnvironmentStore()
    const opened: string[] = []
    setLocationAssigner((href) => opened.push(href))
    store.choose(null)
    store.entries = [
      {
        name: 'production',
        kind: 'production',
        label: 'Live game',
        local: true,
        reachable: true,
        unreachableSince: null,
      },
      {
        name: 'staging',
        kind: 'staging',
        label: 'Test copy',
        local: false,
        reachable: true,
        unreachableSince: null,
      },
    ]
    store.switchTo('staging')
    store.switchTo('production')
    expect(opened).toEqual(['/dashboard?env=staging', '/dashboard'])
  })
})

describe('per-environment sessions do not mix', () => {
  const session = (token: string, name: string) =>
    HttpResponse.json({
      access_token: token,
      expires_in: 900,
      user: { id: name, name, roles: ['admin'] },
    })

  it('signing in to the relayed environment uses its path and keeps its token to itself', async () => {
    const paths: string[] = []
    server.use(
      http.post('*/admin-auth/login', ({ request: req }) => {
        paths.push(new URL(req.url).pathname)
        return session('staging-token', 'Stage Admin')
      }),
      http.get('*/api/admin/ping', ({ request: req }) => {
        paths.push(`${new URL(req.url).pathname} ${req.headers.get('authorization')}`)
        return HttpResponse.json({})
      }),
    )
    useEnvironmentStore().choose('staging')
    const store = useSessionStore()
    await store.signIn('a@b.c', 'pw')
    expect(store.user?.name).toBe('Stage Admin')

    await request('/api/admin/ping')
    // The local environment has no token, and the staging one is not sent to it.
    await request('/api/admin/ping', { environment: LOCAL_SCOPE })
    expect(paths).toEqual([
      '/env/staging/admin-auth/login',
      '/env/staging/api/admin/ping Bearer staging-token',
      '/api/admin/ping null',
    ])
  })

  it('refreshes the other environment’s token without touching the one on screen', async () => {
    useEnvironmentStore().choose('staging')
    const store = useSessionStore()
    server.use(
      http.post('*/env/staging/admin-auth/login', () => session('staging-token', 'Stage Admin')),
      http.post('*/admin-auth/refresh', () => session('local-fresh', 'Live Admin')),
      http.get('*/api/admin/environments', ({ request: req }) =>
        req.headers.get('authorization') === 'Bearer local-fresh'
          ? HttpResponse.json({ environments: [] })
          : HttpResponse.json(
              { error: { code: 'expired', message: 'x', request_id: 'r' } },
              { status: 401 },
            ),
      ),
    )
    await store.signIn('a@b.c', 'pw')
    setAccessToken('local-stale', LOCAL_SCOPE)

    await request('/api/admin/environments', { environment: LOCAL_SCOPE })
    // The page's own session is still the staging one.
    expect(store.user?.name).toBe('Stage Admin')
    expect(store.accessToken).toBe('staging-token')
  })
})
