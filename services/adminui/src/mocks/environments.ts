import { http, HttpResponse } from 'msw'

import { envConfig } from '@/api/env'
import { profileOf } from '@/shell/environment'

/**
 * The environment relay, in the fixture API.
 *
 * Three environments, so every state of the switcher can be seen without a second host:
 *
 *  - the LOCAL one, which is whatever `env.json` says this page is (the Vite dev server
 *    reports `dev`; edit `public/env.json` to `live` to see the production confirmations);
 *  - `staging`, which answers, through `/env/staging/...`, exactly as the local fixture API
 *    does, but says it is staging;
 *  - `lab`, which never answers: the relay's 502 `env_unreachable`, as when the tunnel is
 *    down. It is how the "unreachable since" state and its retry are exercised.
 *
 * Like the rest of the fixture API this does not enforce roles; it only asks for a bearer,
 * because the real routes are staff routes.
 */

const STAGING = { name: 'staging', kind: 'staging', label: 'Test copy of the game' }
const LAB = { name: 'lab', kind: 'staging', label: 'Lab (second test copy)' }

/** When `lab` is said to have stopped answering: a few minutes before the page loaded. */
const LAB_DOWN_SINCE = new Date(Date.now() - 7 * 60 * 1000).toISOString()

function local() {
  const kind = profileOf(envConfig().environment)
  const label =
    kind === 'production' ? 'Live game' : kind === 'staging' ? 'Test copy of the game' : 'Local'
  return { name: kind === 'unknown' ? 'local' : kind, kind, label }
}

function unauthorised() {
  return HttpResponse.json(
    {
      error: { code: 'missing_token', message: 'an access token is required', request_id: 'mock' },
    },
    { status: 401 },
  )
}

function unreachable(name: string) {
  return HttpResponse.json(
    {
      error: {
        code: 'env_unreachable',
        message: 'That environment cannot be reached right now.',
        hint: 'Check that the tunnel to it is running, then try again.',
        request_id: 'mock',
        details: { environment: name },
      },
    },
    { status: 502 },
  )
}

export const environmentHandlers = [
  http.get('/api/admin/env', ({ request }) => {
    if (!request.headers.get('authorization')) return unauthorised()
    return HttpResponse.json(local())
  }),

  http.get('/api/admin/environments', ({ request }) => {
    if (!request.headers.get('authorization')) return unauthorised()
    const checkedAt = new Date().toISOString()
    return HttpResponse.json({
      environments: [
        { ...local(), local: true, reachable: true, checked_at: checkedAt },
        { ...STAGING, local: false, reachable: true, checked_at: checkedAt },
        {
          ...LAB,
          local: false,
          reachable: false,
          unreachable_since: LAB_DOWN_SINCE,
          checked_at: checkedAt,
        },
      ],
    })
  }),

  // The unreachable one: every call, including the sign-in, meets the relay's 502.
  http.all('/env/lab/*', () => unreachable('lab')),

  // Who it says it is, through the relay: the remote's own answer.
  http.get('/env/staging/api/admin/env', ({ request }) => {
    if (!request.headers.get('authorization')) return unauthorised()
    return HttpResponse.json(STAGING)
  }),

  // Everything else for staging is the local fixture API with the prefix removed, which is
  // what the real relay does. The nested request is answered by the other handlers.
  http.all('/env/staging/*', async ({ request }) => {
    const target = new URL(request.url)
    target.pathname = target.pathname.replace(/^\/env\/staging/, '')
    const hasBody = request.method !== 'GET' && request.method !== 'HEAD'
    return fetch(target, {
      method: request.method,
      headers: request.headers,
      body: hasBody ? await request.arrayBuffer() : undefined,
    })
  }),

  // A name the registry does not hold.
  http.all('/env/:name/*', ({ params }) =>
    HttpResponse.json(
      {
        error: {
          code: 'unknown_environment',
          message: 'No environment is registered under that name.',
          request_id: 'mock',
          details: { environment: String(params.name) },
        },
      },
      { status: 404 },
    ),
  ),
]
