import { HttpResponse, http } from 'msw'
import { beforeEach, describe, expect, it } from 'vitest'

import { loadEnvConfig } from '@/api/env'
import { server } from '@/mocks/server'

/**
 * Mock mode simulates a second environment and an unreachable one (src/mocks/environments.ts),
 * so the switcher, the banner and the unreachable state can all be seen without a second host.
 */

const auth = { headers: { Authorization: 'Bearer t' } }

beforeEach(async () => {
  // The local environment is whatever env.json says this page is.
  server.use(http.get('*/env.json', () => HttpResponse.json({ environment: 'live' })))
  await loadEnvConfig()
  await fetch('/admin-auth/logout', { method: 'POST' })
})

describe('the fixture API’s environments', () => {
  it('says what the local environment is, to a caller with a token', async () => {
    expect((await fetch('/api/admin/env')).status).toBe(401)
    const body = await (await fetch('/api/admin/env', auth)).json()
    expect(body).toEqual({ name: 'production', kind: 'production', label: 'Live game' })
  })

  it('lists three environments: this one, a working test copy and an unreachable one', async () => {
    const { environments } = await (await fetch('/api/admin/environments', auth)).json()
    expect(
      environments.map((e: { name: string; local: boolean; reachable: boolean }) => [
        e.name,
        e.local,
        e.reachable,
      ]),
    ).toEqual([
      ['production', true, true],
      ['staging', false, true],
      ['lab', false, false],
    ])
    expect(environments[2].unreachable_since).toBeTypeOf('string')
  })

  it('answers for staging through the relay path, as itself', async () => {
    const body = await (await fetch('/env/staging/api/admin/env', auth)).json()
    expect(body).toMatchObject({ name: 'staging', kind: 'staging' })
  })

  it('relays the rest of staging to the same fixture API with the prefix removed', async () => {
    const res = await fetch('/env/staging/admin-auth/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ email: 'admin@example.com', password: 'x' }),
    })
    expect(res.status).toBe(200)
    expect((await res.json()).access_token).toBeTypeOf('string')
  })

  it('never answers for the unreachable one, exactly as the relay does when the tunnel is down', async () => {
    for (const path of ['/env/lab/api/admin/env', '/env/lab/admin-auth/login']) {
      const res = await fetch(path, { method: path.includes('login') ? 'POST' : 'GET' })
      expect(res.status).toBe(502)
      const body = await res.json()
      expect(body.error).toMatchObject({ code: 'env_unreachable' })
      expect(body.error.hint).toBeTypeOf('string')
    }
  })

  it('refuses a name the registry does not hold', async () => {
    const res = await fetch('/env/nope/api/admin/env', auth)
    expect(res.status).toBe(404)
    expect((await res.json()).error.code).toBe('unknown_environment')
  })
})
