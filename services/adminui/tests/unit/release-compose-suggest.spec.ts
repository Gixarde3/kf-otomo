import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import {
  getChannelHead,
  getReleaseSuggestion,
  listNamespaces,
  listPacks,
  listVersions,
  publishRelease,
  rollbackRelease,
  type NamespaceSummary,
  type Release,
  type ReleaseSuggestion,
} from '@/api/config'
import { ApiError } from '@/api/errors'
import { useSessionStore } from '@/stores/session'
import ReleaseComposeView from '@/views/config/ReleaseComposeView.vue'

/**
 * What the composer prefills, and what it does with a person's own words.
 *
 * Config's suggestion is stubbed so each case controls it; the timers are fake because a
 * changed selection asks again after a short pause, and the test must say exactly how long.
 */

vi.mock('@/api/config', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/config')>()
  return {
    ...actual,
    getChannelHead: vi.fn(),
    listNamespaces: vi.fn(),
    listVersions: vi.fn(),
    listPacks: vi.fn(),
    publishRelease: vi.fn(),
    getReleaseSuggestion: vi.fn(),
    rollbackRelease: vi.fn(),
  }
})

const mockHead = vi.mocked(getChannelHead)
const mockNamespaces = vi.mocked(listNamespaces)
const mockVersions = vi.mocked(listVersions)
const mockPacks = vi.mocked(listPacks)
const mockPublish = vi.mocked(publishRelease)
const mockSuggest = vi.mocked(getReleaseSuggestion)
const mockRollback = vi.mocked(rollbackRelease)

const BALANCE: NamespaceSummary = {
  name: 'balance.weapons',
  audience: 'client',
  description: '',
  latestVersion: 11,
  draft: { revision: 1, updatedAt: '2026-09-20T00:00:00Z', hasUnpublishedChanges: false },
}

function release(id: number, channel: string, message = `release ${id}`): Release {
  return {
    releaseId: id,
    channel,
    manifestSha256: 'ff'.repeat(32),
    serverManifestSha256: 'ee'.repeat(32),
    minClientVersion: '1.1.0',
    message,
    createdBy: 'admin@example.com',
    createdAt: '2026-09-20T00:00:00Z',
    manifest: {
      format: 1,
      channel,
      releaseId: id,
      createdAt: '2026-09-20T00:00:00Z',
      minClientVersion: '1.1.0',
      config: { 'balance.weapons': { version: 11, sha256: '33'.repeat(32), size: 640 } },
      packs: [],
    },
    serverManifest: {
      format: 1,
      channel,
      releaseId: id,
      createdAt: '2026-09-20T00:00:00Z',
      minClientVersion: '1.1.0',
      config: {},
      packs: [],
    },
  }
}

function suggestion(over: Partial<ReleaseSuggestion> = {}): ReleaseSuggestion {
  return {
    channel: 'dev',
    baseReleaseId: 3,
    nextVersion: '1.1.0',
    title: 'Update balance.weapons (3 changed)',
    body: '- balance.weapons: 3 changed [damage]',
    message: 'Update balance.weapons (3 changed)\n\n- balance.weapons: 3 changed [damage]',
    changes: [
      {
        namespace: 'balance.weapons',
        audience: 'client',
        status: 'changed',
        fromVersion: 11,
        toVersion: 10,
        added: 0,
        removed: 0,
        changed: 3,
        paths: ['damage'],
      },
    ],
    packsAdded: [],
    packsRemoved: [],
    warnings: [],
    ...over,
  }
}

const STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: true,
  IonModal: true,
}

async function mountComposer(channel: string, roles: string[]): Promise<VueWrapper> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/config/releases/:channel/compose', component: ReleaseComposeView },
      { path: '/config/releases/:channel/:releaseId', component: { template: '<div />' } },
    ],
  })
  await router.push(`/config/releases/${channel}/compose`)
  await router.isReady()
  const wrapper = mount(ReleaseComposeView, {
    global: { plugins: [router, pinia], stubs: STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return wrapper
}

const message = (w: VueWrapper) => w.get<HTMLTextAreaElement>('[data-testid="compose-message"]')
const minClient = (w: VueWrapper) => w.get<HTMLInputElement>('[data-testid="compose-min-client"]')

async function pickVersion(w: VueWrapper, version: string): Promise<void> {
  await w
    .get<HTMLSelectElement>('[data-testid="compose-version-balance.weapons"]')
    .setValue(version)
}

beforeEach(() => {
  vi.useFakeTimers()
  mockHead.mockImplementation(async (channel) => ({
    headReleaseId: 3,
    release: release(3, channel),
  }))
  mockNamespaces.mockResolvedValue([BALANCE])
  mockVersions.mockResolvedValue({
    versions: [11, 10].map((version) => ({
      version,
      schemaVersion: 1,
      sha256: `${version}`.padStart(64, '0'),
      message: `v${version}`,
      createdBy: 'usr_admin',
      createdByName: 'Ana Ruiz',
      createdAt: '2026-09-20T00:00:00Z',
    })),
    nextBefore: null,
  })
  mockPacks.mockResolvedValue([])
  mockPublish.mockReset()
  mockRollback.mockReset()
  mockSuggest.mockReset()
  mockSuggest.mockResolvedValue(suggestion())
})

afterEach(() => {
  vi.useRealTimers()
})

describe('prefill', () => {
  it('starts with the suggested message and version instead of a blank form', async () => {
    const w = await mountComposer('dev', ['live_ops'])

    expect(message(w).element.value).toBe(suggestion().message)
    expect(minClient(w).element.value).toBe('1.1.0')
    expect(w.find('[data-testid="compose-message-suggested"]').exists()).toBe(true)
    expect(w.find('[data-testid="compose-message-hint"]').exists()).toBe(false)
    expect(mockSuggest).toHaveBeenCalledWith(
      'dev',
      expect.objectContaining({ versions: { 'balance.weapons': 11 } }),
    )
    w.unmount()
  })

  it('is never blank when the suggestion cannot be read, and says so', async () => {
    mockSuggest.mockRejectedValue(new Error('down'))
    const w = await mountComposer('dev', ['live_ops'])

    expect(message(w).element.value).toBe('Update dev release')
    expect(minClient(w).element.value).toBe('1.1.0')
    expect(w.get('[data-testid="compose-suggest-failed"]').text()).toContain('not available')
    w.unmount()
  })

  it('asks again after the selection settles, and the untouched message follows', async () => {
    const w = await mountComposer('dev', ['live_ops'])
    mockSuggest.mockResolvedValue(
      suggestion({ message: 'Update balance.weapons (new version)', nextVersion: '1.1.0' }),
    )
    mockSuggest.mockClear()

    await pickVersion(w, '10')
    await vi.advanceTimersByTimeAsync(399)
    expect(mockSuggest).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(2)
    await flushPromises()

    expect(mockSuggest).toHaveBeenCalledTimes(1)
    expect(mockSuggest).toHaveBeenCalledWith(
      'dev',
      expect.objectContaining({ versions: { 'balance.weapons': 10 } }),
    )
    expect(message(w).element.value).toBe('Update balance.weapons (new version)')
    w.unmount()
  })

  it('debounces a burst of changes into one request', async () => {
    const w = await mountComposer('dev', ['live_ops'])
    mockSuggest.mockClear()

    await pickVersion(w, '10')
    await vi.advanceTimersByTimeAsync(200)
    await pickVersion(w, '11')
    await pickVersion(w, '10')
    await vi.advanceTimersByTimeAsync(500)
    await flushPromises()

    expect(mockSuggest).toHaveBeenCalledTimes(1)
    w.unmount()
  })

  it('never overwrites what the person typed, and Use suggestion brings the suggestion back', async () => {
    const w = await mountComposer('dev', ['live_ops'])
    await message(w).setValue('Nerf the sword, as agreed in standup')
    expect(w.find('[data-testid="compose-message-suggested"]').exists()).toBe(false)

    mockSuggest.mockResolvedValue(suggestion({ message: 'A different suggestion' }))
    await pickVersion(w, '10')
    await vi.advanceTimersByTimeAsync(500)
    await flushPromises()
    expect(message(w).element.value).toBe('Nerf the sword, as agreed in standup')

    await w.get('[data-testid="compose-message-reset"]').trigger('click')
    expect(message(w).element.value).toBe('A different suggestion')
    expect(w.find('[data-testid="compose-message-suggested"]').exists()).toBe(true)
    w.unmount()
  })

  it('lets the minimum version be edited and reset on its own', async () => {
    const w = await mountComposer('dev', ['live_ops'])
    await minClient(w).setValue('1.3.0')
    expect(w.find('[data-testid="compose-min-suggested"]').exists()).toBe(false)

    await w.get('[data-testid="compose-min-reset"]').trigger('click')
    expect(minClient(w).element.value).toBe('1.1.0')
    w.unmount()
  })

  it('passes an edited minimum to the next suggestion so a lowered gate is warned about', async () => {
    const w = await mountComposer('dev', ['live_ops'])
    await minClient(w).setValue('1.0.0')
    await vi.advanceTimersByTimeAsync(500)
    await flushPromises()

    expect(mockSuggest).toHaveBeenLastCalledWith(
      'dev',
      expect.objectContaining({ minClientVersion: '1.0.0' }),
    )
    w.unmount()
  })
})

describe('review and publish', () => {
  async function ready(w: VueWrapper): Promise<void> {
    await pickVersion(w, '10')
    await vi.advanceTimersByTimeAsync(500)
    await flushPromises()
  }

  it('shows no publish button until the review step is open', async () => {
    const w = await mountComposer('dev', ['live_ops'])
    await ready(w)

    expect(w.find('[data-testid="compose-publish"]').exists()).toBe(false)
    await w.get('[data-testid="compose-review-open"]').trigger('click')
    await flushPromises()

    const review = w.get('[data-testid="compose-review"]')
    expect(review.text()).toContain('Test (dev)')
    expect(review.text()).toContain('Real players are not affected')
    expect(review.get('[data-testid="review-changes"]').text()).toContain(
      'balance.weapons: 3 values changed',
    )
    expect(review.text()).toContain('Who can undo it')
    expect(w.get('[data-testid="compose-publish"]').text()).toContain('Publish to Test (dev)')
    expect(w.find('[data-testid="compose-live-gate"]').exists()).toBe(false)
    w.unmount()
  })

  it('closes the review when the form is edited, so it never describes something else', async () => {
    const w = await mountComposer('dev', ['live_ops'])
    await ready(w)
    await w.get('[data-testid="compose-review-open"]').trigger('click')
    await flushPromises()

    await message(w).setValue('Changed my mind')
    await flushPromises()
    expect(w.find('[data-testid="compose-review"]').exists()).toBe(false)
    w.unmount()
  })

  it('on live asks for the channel name, and Enter publishes only once it is typed', async () => {
    mockPublish.mockResolvedValue(release(4, 'live'))
    const w = await mountComposer('live', ['admin'])
    await ready(w)
    await w.get('[data-testid="compose-review-open"]').trigger('click')
    await flushPromises()

    expect(w.get('[data-testid="compose-env"]').classes()).toContain('compose__env--live')
    const word = w.get('[data-testid="compose-live-confirm"]')
    expect(w.get('[data-testid="compose-live-gate"]').text()).toContain('Type live to confirm')

    await word.setValue('1.1.0')
    await word.trigger('keydown.enter')
    await flushPromises()
    expect(mockPublish).not.toHaveBeenCalled()

    await word.setValue('live')
    await word.trigger('keydown.enter')
    await flushPromises()
    expect(mockPublish).toHaveBeenCalledTimes(1)
    w.unmount()
  })

  it('does not ask for a typed word on dev or staging', async () => {
    const w = await mountComposer('staging', ['admin'])
    await ready(w)
    await w.get('[data-testid="compose-review-open"]').trigger('click')
    await flushPromises()

    expect(w.find('[data-testid="compose-live-confirm"]').exists()).toBe(false)
    expect(w.get('[data-testid="compose-publish"]').attributes('disabled')).toBeUndefined()
    w.unmount()
  })

  it('says what to do next when the server refuses a field', async () => {
    mockPublish.mockRejectedValue(
      new ApiError({
        status: 400,
        code: 'validation_failed',
        message: 'message is required',
        requestId: null,
      }),
    )
    const w = await mountComposer('dev', ['admin'])
    await ready(w)
    await w.get('[data-testid="compose-review-open"]').trigger('click')
    await flushPromises()
    await w.get('[data-testid="compose-publish"]').trigger('click')
    await flushPromises()

    expect(w.get('[data-testid="compose-error"]').text()).toContain(
      'press Review and publish again',
    )
    w.unmount()
  })
})

describe('after publishing', () => {
  async function published(roles: string[], channel = 'dev'): Promise<VueWrapper> {
    mockPublish.mockResolvedValue(release(4, channel, 'Update balance.weapons (3 changed)'))
    const w = await mountComposer(channel, roles)
    await pickVersion(w, '10')
    await vi.advanceTimersByTimeAsync(500)
    await flushPromises()
    await w.get('[data-testid="compose-review-open"]').trigger('click')
    await flushPromises()
    if (channel === 'live') {
      await w.get('[data-testid="compose-live-confirm"]').setValue('live')
    }
    await w.get('[data-testid="compose-publish"]').trigger('click')
    await flushPromises()
    return w
  }

  it('offers Undo to an admin and rolls back to the release it was built on', async () => {
    mockRollback.mockResolvedValue(release(3, 'dev'))
    const w = await published(['admin'])

    const success = w.get('[data-testid="compose-success"]')
    expect(success.text()).toContain('Release 4 is published to Test (dev)')

    await w.get('[data-testid="compose-undo"]').trigger('click')
    expect(mockRollback).not.toHaveBeenCalled()
    expect(w.get('[data-testid="compose-undo"]').text()).toContain('back on release 3')

    await w.get('[data-testid="compose-undo"]').trigger('click')
    await flushPromises()
    expect(mockRollback).toHaveBeenCalledWith('dev', { release_id: 3, base_release_id: 4 })
    expect(w.get('[data-testid="compose-undone"]').text()).toContain('back on release 3')
    w.unmount()
  })

  it('lets the person change their mind at the undo confirmation', async () => {
    const w = await published(['admin'])
    await w.get('[data-testid="compose-undo"]').trigger('click')
    await w.get('[data-testid="compose-undo-cancel"]').trigger('click')

    expect(w.get('[data-testid="compose-undo"]').text()).toBe('Undo this release')
    expect(mockRollback).not.toHaveBeenCalled()
    w.unmount()
  })

  it('explains a stale undo instead of failing silently', async () => {
    mockRollback.mockRejectedValue(
      new ApiError({ status: 409, code: 'stale_release', message: 'moved', requestId: null }),
    )
    const w = await published(['admin'])
    await w.get('[data-testid="compose-undo"]').trigger('click')
    await w.get('[data-testid="compose-undo"]').trigger('click')
    await flushPromises()

    expect(w.get('[data-testid="compose-undo-error"]').text()).toContain('Release history')
    w.unmount()
  })

  it('does not offer Undo to live_ops, who are pointed to an administrator', async () => {
    const w = await published(['live_ops'])
    expect(w.find('[data-testid="compose-undo"]').exists()).toBe(false)
    expect(w.get('[data-testid="compose-undo-note"]').text()).toContain('administrator')
    w.unmount()
  })

  it('copies release notes that name the release, channel and message', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    vi.stubGlobal('navigator', { clipboard: { writeText } })
    const w = await published(['admin'])
    await w.get('[data-testid="compose-copy-notes"]').trigger('click')
    await flushPromises()

    expect(writeText).toHaveBeenCalledTimes(1)
    const text = String(writeText.mock.calls[0][0])
    expect(text).toContain('Release 4 on Test (dev)')
    expect(text).toContain('Update balance.weapons (3 changed)')
    expect(text).toContain('Oldest allowed game version: 1.1.0')
    vi.unstubAllGlobals()
    w.unmount()
  })
})

describe('help', () => {
  it('opens the what-does-this-do drawer from the header', async () => {
    const w = await mountComposer('dev', ['live_ops'])

    await w.get('[data-testid="compose-help"]').trigger('click')
    await flushPromises()
    expect(w.get('[data-testid="release-help"]').text()).toContain('Undo this release')
    w.unmount()
  })
})
