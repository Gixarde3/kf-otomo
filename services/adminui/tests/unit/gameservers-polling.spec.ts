import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createMemoryHistory, createRouter } from 'vue-router'

import type { GameServers } from '@/api/dashboard'

/**
 * The page's polling contract: it asks again every ten seconds, and leaving the
 * page stops the timer and aborts the request in flight. The API is mocked so the
 * timers can be faked without a network in the way.
 */

const getGameServers = vi.hoisted(() => vi.fn())

vi.mock('@/api/dashboard', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/api/dashboard')>()),
  getGameServers,
}))

import { GAME_SERVERS_POLL_MS } from '@/dashboard/gameservers'
import GameServersView from '@/views/dashboard/GameServersView.vue'

const EMPTY: GameServers = {
  generatedAt: '',
  headChannel: 'staging',
  headReleaseId: '42',
  servers: [],
  degraded: [],
}

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonButton: true,
  IonSpinner: true,
}

async function mountView() {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [{ path: '/', name: 'dashboard-gameservers', component: { template: '<div />' } }],
  })
  await router.push('/')
  await router.isReady()
  return mount(GameServersView, {
    global: { plugins: [router], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
}

beforeEach(() => {
  vi.useFakeTimers()
  getGameServers.mockReset()
  getGameServers.mockResolvedValue(EMPTY)
})

afterEach(() => {
  vi.useRealTimers()
})

describe('GameServersView polling', () => {
  it('polls every ten seconds', async () => {
    expect(GAME_SERVERS_POLL_MS).toBe(10_000)
    const wrapper = await mountView()
    await flushPromises()
    expect(getGameServers).toHaveBeenCalledTimes(1)

    await vi.advanceTimersByTimeAsync(10_000)
    expect(getGameServers).toHaveBeenCalledTimes(2)

    await vi.advanceTimersByTimeAsync(10_000)
    expect(getGameServers).toHaveBeenCalledTimes(3)
    wrapper.unmount()
  })

  it('stops polling when the page unmounts', async () => {
    const wrapper = await mountView()
    await flushPromises()
    expect(getGameServers).toHaveBeenCalledTimes(1)

    wrapper.unmount()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(getGameServers).toHaveBeenCalledTimes(1)
  })

  it('aborts the request in flight when the page unmounts', async () => {
    let signal: AbortSignal | undefined
    getGameServers.mockImplementation((s?: AbortSignal) => {
      signal = s
      return new Promise(() => {})
    })
    const wrapper = await mountView()
    await flushPromises()
    expect(signal).toBeDefined()
    expect(signal?.aborted).toBe(false)

    wrapper.unmount()
    expect(signal?.aborted).toBe(true)
  })

  it('does not show a failure for a request it aborted itself', async () => {
    getGameServers.mockImplementation(
      (s?: AbortSignal) =>
        new Promise((_resolve, reject) => {
          s?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))
        }),
    )
    const wrapper = await mountView()
    await flushPromises()
    wrapper.unmount()
    await flushPromises()
    expect(wrapper.text()).not.toContain('Try again')
  })
})
