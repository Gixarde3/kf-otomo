import { flushPromises, mount } from '@vue/test-utils'
import { HttpResponse, http } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { LOCAL_SCOPE, request, resetClient, scopeFor, setActiveEnvironment } from '@/api/client'
import { ApiError } from '@/api/errors'
import EnvironmentConfirmHost from '@/components/EnvironmentConfirmHost.vue'
import { server } from '@/mocks/server'
import {
  answerConfirmation,
  installMutationGate,
  preapproveNextChange,
  resetMutationGate,
  waitingConfirmation,
} from '@/shell/mutationGate'
import { useEnvironmentStore } from '@/stores/environment'

/**
 * Every change to an environment passes the gate: refused until the server has said which
 * environment it is, and in production (or an environment that will not say) held until the
 * word `production` is typed.
 */

const env = vi.hoisted(() => ({ environment: 'live' }))

vi.mock('@/api/env', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/env')>()
  return {
    ...actual,
    envConfig: () => ({ ...actual.envConfig(), environment: env.environment }),
  }
})

let sent: { method: string; path: string }[]

function arm(kind: 'production' | 'staging' | 'unknown', label: string, verified = true) {
  const store = useEnvironmentStore()
  store.choose(kind === 'staging' ? 'staging' : null)
  store.reported = { name: store.name, kind, label }
  store.verification = verified ? 'ok' : 'idle'
  installMutationGate()
  return store
}

beforeEach(() => {
  setActivePinia(createPinia())
  resetClient()
  resetMutationGate()
  env.environment = 'live'
  sent = []
  server.use(
    http.all('*/api/admin/thing', ({ request: req }) => {
      sent.push({ method: req.method, path: new URL(req.url).pathname })
      return HttpResponse.json({ ok: true })
    }),
    http.all('*/env/staging/api/admin/thing', ({ request: req }) => {
      sent.push({ method: req.method, path: new URL(req.url).pathname })
      return HttpResponse.json({ ok: true })
    }),
  )
})

afterEach(() => {
  resetMutationGate()
  setActiveEnvironment(LOCAL_SCOPE)
})

async function settle(): Promise<void> {
  await flushPromises()
}

describe('production', () => {
  it('holds a change until the word is confirmed, then sends it', async () => {
    arm('production', 'Live game')
    const call = request('/api/admin/thing', { method: 'PUT', body: {} })
    await settle()

    expect(sent).toHaveLength(0)
    expect(waitingConfirmation().value).toMatchObject({
      environmentName: 'production',
      environmentLabel: 'Live game (production)',
      method: 'PUT',
      path: '/api/admin/thing',
    })

    answerConfirmation(true)
    await call
    expect(sent).toEqual([{ method: 'PUT', path: '/api/admin/thing' }])
    expect(waitingConfirmation().value).toBeNull()
  })

  it('sends nothing when the person cancels, and says so', async () => {
    arm('production', 'Live game')
    const call = request('/api/admin/thing', { method: 'DELETE' })
    await settle()
    answerConfirmation(false)

    const error = await call.catch((e: unknown) => e)
    expect(error).toBeInstanceOf(ApiError)
    expect((error as ApiError).code).toBe('environment_confirmation_declined')
    expect((error as ApiError).message).toContain('Live game (production)')
    expect(sent).toHaveLength(0)
  })

  it('does not ask about reads', async () => {
    arm('production', 'Live game')
    await request('/api/admin/thing')
    expect(waitingConfirmation().value).toBeNull()
    expect(sent).toHaveLength(1)
  })

  it('asks one change at a time and keeps the others waiting in order', async () => {
    arm('production', 'Live game')
    const first = request('/api/admin/thing', { method: 'POST' })
    const second = request('/api/admin/thing', { method: 'PATCH' })
    await settle()
    expect(waitingConfirmation().value?.method).toBe('POST')
    answerConfirmation(true)
    await first
    await settle()
    expect(waitingConfirmation().value?.method).toBe('PATCH')
    answerConfirmation(false)
    await expect(second).rejects.toMatchObject({ code: 'environment_confirmation_declined' })
    expect(sent.map((s) => s.method)).toEqual(['POST'])
  })

  it('lets one change through, once, after a screen has collected the word itself', async () => {
    arm('production', 'Live game')
    preapproveNextChange()
    await request('/api/admin/thing', { method: 'PUT' })
    expect(sent).toHaveLength(1)

    const next = request('/api/admin/thing', { method: 'PUT' })
    await settle()
    expect(waitingConfirmation().value).not.toBeNull()
    answerConfirmation(false)
    await next.catch(() => undefined)
  })

  it('lets a preapproval lapse', async () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    try {
      arm('production', 'Live game')
      preapproveNextChange()
      vi.setSystemTime(Date.now() + 60_000)
      const call = request('/api/admin/thing', { method: 'PUT' })
      await settle()
      expect(waitingConfirmation().value).not.toBeNull()
      answerConfirmation(false)
      await call.catch(() => undefined)
    } finally {
      vi.useRealTimers()
    }
  })
})

describe('the other kinds', () => {
  it('lets a change through in staging without the word', async () => {
    arm('staging', 'Test copy of the game')
    setActiveEnvironment(scopeFor('staging'))
    await request('/api/admin/thing', { method: 'PUT' })
    expect(sent).toEqual([{ method: 'PUT', path: '/env/staging/api/admin/thing' }])
    expect(waitingConfirmation().value).toBeNull()
  })

  it('treats an environment that would not say what it is as production', async () => {
    arm('unknown', 'Mystery')
    const call = request('/api/admin/thing', { method: 'PUT' })
    await settle()
    expect(waitingConfirmation().value).not.toBeNull()
    answerConfirmation(false)
    await call.catch(() => undefined)
  })
})

describe('refusing to change anything unverified', () => {
  it('refuses until the server has said which environment it is', async () => {
    arm('staging', 'Test copy', false)
    setActiveEnvironment(scopeFor('staging'))
    await expect(request('/api/admin/thing', { method: 'PUT' })).rejects.toMatchObject({
      code: 'environment_unverified',
    })
    expect(sent).toHaveLength(0)
  })

  it('refuses outright on a mismatch, even in staging', async () => {
    const store = arm('staging', 'Test copy')
    setActiveEnvironment(scopeFor('staging'))
    store.verification = 'mismatch'
    const error = await request('/api/admin/thing', { method: 'PUT' }).catch((e: unknown) => e)
    expect((error as ApiError).code).toBe('environment_unverified')
    expect((error as ApiError).message).toContain('not talking to the environment you chose')
    expect(sent).toHaveLength(0)
  })

  it('refuses a change addressed to an environment other than the one on screen', async () => {
    arm('production', 'Live game')
    await expect(
      request('/api/admin/thing', { method: 'PUT', environment: scopeFor('staging') }),
    ).rejects.toMatchObject({ code: 'environment_mismatch' })
    expect(sent).toHaveLength(0)
  })
})

describe('the dialog', () => {
  const STUBS = {
    IonModal: { props: ['isOpen'], template: '<div v-if="isOpen"><slot /></div>' },
    IonHeader: true,
    IonToolbar: true,
    IonTitle: true,
    IonSpinner: true,
    IonButton: { template: '<button v-bind="$attrs"><slot /></button>' },
  }

  it('names the environment and the request, and unlocks only on the exact word', async () => {
    arm('production', 'Live game')
    const wrapper = mount(EnvironmentConfirmHost, { global: { stubs: STUBS } })
    expect(wrapper.find('[data-testid="confirm-dialog"]').exists()).toBe(false)

    const call = request('/api/admin/thing', { method: 'PUT' })
    await settle()

    const text = wrapper.text()
    expect(text).toContain('Change the live game?')
    expect(text).toContain('Live game (production)')
    expect(wrapper.get('[data-testid="environment-confirm-what"]').text()).toContain(
      'PUT /api/admin/thing',
    )
    expect(text).toContain('Type production to confirm')

    const confirm = wrapper.get('[data-testid="environment-confirm"]')
    expect(confirm.attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="confirm-dialog-typed"]').setValue('live')
    expect(confirm.attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="confirm-dialog-typed"]').setValue('production')
    expect(confirm.attributes('disabled')).toBeUndefined()

    await confirm.trigger('click')
    await call
    expect(sent).toHaveLength(1)
    wrapper.unmount()
  })

  it('cancelling it stops the change', async () => {
    arm('production', 'Live game')
    const wrapper = mount(EnvironmentConfirmHost, { global: { stubs: STUBS } })
    const call = request('/api/admin/thing', { method: 'PUT' })
    await settle()
    await wrapper.get('button').trigger('click') // Cancel is the first button
    await expect(call).rejects.toMatchObject({ code: 'environment_confirmation_declined' })
    expect(sent).toHaveLength(0)
    wrapper.unmount()
  })
})
