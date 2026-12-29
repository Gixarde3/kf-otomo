import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import {
  getChannelHead,
  getReleaseSuggestion,
  listNamespaces,
  listPacks,
  listVersions,
  publishRelease,
  rollbackRelease,
  type NamespaceSummary,
  type PackSummary,
  type Release,
  type VersionPage,
} from '@/api/config'
import { ApiError } from '@/api/errors'
import { useSessionStore } from '@/stores/session'
import ReleaseComposeView from '@/views/config/ReleaseComposeView.vue'

/**
 * The composer's guard against the release that took a channel's content away: four
 * live releases went out with no packs and no update gate, because the head the page
 * built on had been read without its manifest. The setup is release-compose-view's: a
 * head with two packs, here also with an update gate.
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

const AUDIO_SHA = '22'.repeat(32)
const WEAPONS_SHA = '11'.repeat(32)

function namespace(name: string, audience: string, latestVersion: number): NamespaceSummary {
  return {
    name,
    audience,
    description: '',
    latestVersion,
    draft: { revision: 1, updatedAt: '2026-09-20T00:00:00Z', hasUnpublishedChanges: false },
  }
}

function versionPage(versions: number[]): VersionPage {
  return {
    versions: versions.map((version) => ({
      version,
      schemaVersion: 1,
      sha256: `${version}`.padStart(64, '0'),
      message: `v${version}`,
      createdBy: 'usr_admin',
      createdByName: 'Ana Ruiz',
      createdAt: '2026-09-20T00:00:00Z',
    })),
    nextBefore: null,
  }
}

const BALANCE = namespace('balance.weapons', 'client', 11)
const UI = namespace('ui.presentation', 'client', 6)
const SERVER = namespace('server.tuning', 'server', 2)

function release(id: number, channel: string): Release {
  return {
    releaseId: id,
    channel,
    manifestSha256: 'ff'.repeat(32),
    serverManifestSha256: 'ee'.repeat(32),
    minClientVersion: '1.1.0',
    message: `release ${id}`,
    createdBy: 'admin@example.com',
    createdAt: '2026-09-20T00:00:00Z',
    manifest: {
      format: 1,
      channel,
      releaseId: id,
      createdAt: '2026-09-20T00:00:00Z',
      minClientVersion: '1.1.0',
      config: {
        'balance.weapons': { version: 11, sha256: '33'.repeat(32), size: 640 },
        'ui.presentation': { version: 6, sha256: '66'.repeat(32), size: 256 },
      },
      packs: [
        { name: 'audio.pak', sha256: AUDIO_SHA, size: 4096 },
        { name: 'weapons.pak', sha256: WEAPONS_SHA, size: 2048 },
      ],
    },
    serverManifest: {
      format: 1,
      channel,
      releaseId: id,
      createdAt: '2026-09-20T00:00:00Z',
      minClientVersion: '1.1.0',
      config: {
        'server.tuning': { version: 2, sha256: 'aa'.repeat(32), size: 128 },
      },
      packs: [],
    },
  }
}

const PACKS: PackSummary[] = [
  {
    packId: 'p1',
    name: 'audio.pak',
    sha256: AUDIO_SHA,
    size: 4096,
    uploadedBy: 'admin@example.com',
    uploadedAt: '2026-09-18T09:00:00Z',
  },
  {
    packId: 'p2',
    name: 'weapons.pak',
    sha256: WEAPONS_SHA,
    size: 2048,
    uploadedBy: 'liveops@example.com',
    uploadedAt: '2026-09-20T11:30:00Z',
  },
]

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: true,
  IonModal: true,
  IonTitle: true,
  IonButtons: true,
}

async function mountComposer(
  channel: string,
  roles: string[],
): Promise<{ wrapper: VueWrapper; router: Router }> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'

  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      {
        path: '/config/releases/:channel/compose',
        name: 'config-release-compose',
        component: ReleaseComposeView,
      },
      {
        path: '/config/releases/:channel/:releaseId',
        name: 'config-release-diff',
        component: { template: '<div />' },
      },
    ],
  })
  await router.push(`/config/releases/${channel}/compose`)
  await router.isReady()

  const wrapper = mount(ReleaseComposeView, {
    global: {
      plugins: [router, pinia],
      stubs: IONIC_STUBS,
      renderStubDefaultSlot: true,
    },
  })
  await flushPromises()
  await flushPromises()
  return { wrapper, router }
}

function publishButton(wrapper: VueWrapper) {
  return wrapper.get('[data-testid="compose-publish"]')
}

function reviewButton(wrapper: VueWrapper) {
  return wrapper.get('[data-testid="compose-review-open"]')
}

/** Opens the review step, the only place the real publish button lives. */
async function openReviewStep(wrapper: VueWrapper): Promise<void> {
  await reviewButton(wrapper).trigger('click')
  await flushPromises()
}

beforeEach(() => {
  mockHead.mockResolvedValue({ headReleaseId: 3, release: release(3, 'dev') })
  mockNamespaces.mockResolvedValue([BALANCE, UI, SERVER])
  mockVersions.mockImplementation(async (namespaceName) => {
    if (namespaceName === 'balance.weapons') return versionPage([11, 10])
    if (namespaceName === 'server.tuning') return versionPage([2, 1])
    return versionPage([6])
  })
  mockPacks.mockResolvedValue(PACKS)
  mockPublish.mockReset()
  mockRollback.mockReset()
  mockSuggest.mockReset()
  // Config's suggestion is its own test file; here it is unavailable, so the form falls
  // back to a message built from the preview and the page still works.
  mockSuggest.mockRejectedValue(new Error('suggest unavailable'))
})

const GATE = {
  latest_version: '1.2.0',
  min_version: { default: '1.1.0' },
  launcher: 'custom',
  action: { type: 'url', url: 'https://downloads.example.com/game' },
  message: { default: 'Update to keep playing.' },
}

function gatedHead(): Release {
  return { ...release(3, 'dev'), clientUpdate: GATE, manifestMissing: false }
}

async function changeSomething(wrapper: VueWrapper): Promise<void> {
  await wrapper.get('[data-testid="compose-message"]').setValue('Move balance 11 to 10')
  await wrapper
    .get<HTMLSelectElement>('[data-testid="compose-version-balance.weapons"]')
    .setValue('10')
  await flushPromises()
}

async function uncheckEveryPack(wrapper: VueWrapper): Promise<void> {
  for (const check of wrapper.findAll<HTMLInputElement>('[data-testid="compose-pack"] input')) {
    await check.setValue(false)
  }
  await flushPromises()
}

describe('a head read without its manifest', () => {
  it('stops the page instead of composing a release that carries nothing', async () => {
    // The incident: Config's history rows carry no manifest unless asked, so the head read
    // as "no packs, no settings, no gate" and the default selection was empty.
    const bare = release(3, 'live')
    mockHead.mockResolvedValue({
      headReleaseId: 3,
      release: {
        ...bare,
        manifest: { ...bare.manifest, config: {}, packs: [], minClientVersion: '' },
        serverManifest: null,
        clientUpdate: null,
        manifestMissing: true,
      },
    })
    const { wrapper } = await mountComposer('live', ['admin'])

    expect(wrapper.text()).toContain('Could not read what live serves now')
    expect(wrapper.text()).toContain('Publishing is turned off')
    expect(wrapper.find('[data-testid="compose-review-open"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="compose-pack"]').exists()).toBe(false)
    expect(mockPublish).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('stops the page when the head cannot be read at all', async () => {
    mockHead.mockRejectedValue(new Error('network down'))
    const { wrapper } = await mountComposer('dev', ['live_ops'])

    expect(wrapper.find('[data-testid="compose-review-open"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="compose-pack"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('carrying the head forward', () => {
  it('publishes the head packs and update gate unchanged, at the gate minimum', async () => {
    mockHead.mockResolvedValue({ headReleaseId: 3, release: gatedHead() })
    mockPublish.mockResolvedValue(release(4, 'dev'))
    const { wrapper } = await mountComposer('dev', ['live_ops'])

    expect(wrapper.get<HTMLInputElement>('[data-testid="compose-gate-keep"]').element.checked).toBe(
      true,
    )
    expect(
      wrapper.get<HTMLInputElement>('[data-testid="compose-min-client"]').attributes('disabled'),
    ).toBeDefined()
    await changeSomething(wrapper)
    await openReviewStep(wrapper)
    expect(wrapper.find('[data-testid="compose-removal-gate"]').exists()).toBe(false)

    await publishButton(wrapper).trigger('click')
    await flushPromises()

    expect(mockPublish).toHaveBeenCalledTimes(1)
    const body = mockPublish.mock.calls[0][1]
    expect(body.packs.map((pack) => pack.sha256).sort()).toEqual([WEAPONS_SHA, AUDIO_SHA].sort())
    expect(body.client_update).toEqual(GATE)
    expect(body.min_client_version).toBe('1.1.0')
    expect(body.confirm_removals).toBeUndefined()
    wrapper.unmount()
  })

  it('sends client_update null on a channel that has no gate', async () => {
    mockPublish.mockResolvedValue(release(4, 'dev'))
    const { wrapper } = await mountComposer('dev', ['live_ops'])
    expect(wrapper.find('[data-testid="compose-gate"]').exists()).toBe(false)
    await changeSomething(wrapper)
    await openReviewStep(wrapper)

    await publishButton(wrapper).trigger('click')
    await flushPromises()

    const body = mockPublish.mock.calls[0][1]
    expect(body.client_update).toBeNull()
    expect(body.confirm_removals).toBeUndefined()
    wrapper.unmount()
  })
})

describe('a release that removes what players have', () => {
  it('asks for the channel name before a release with no packs, then confirms it', async () => {
    mockHead.mockResolvedValue({ headReleaseId: 3, release: gatedHead() })
    mockPublish.mockResolvedValue(release(4, 'live'))
    const { wrapper } = await mountComposer('live', ['admin'])
    await changeSomething(wrapper)
    await uncheckEveryPack(wrapper)

    expect(wrapper.get('[data-testid="compose-packs-removed"]').text()).toContain(
      'removes every pack',
    )
    await openReviewStep(wrapper)
    const gate = wrapper.get('[data-testid="compose-removal-gate"]')
    expect(gate.text()).toContain('Removes all 2 content packs')
    expect(gate.text()).toContain('stops loading')

    // The live word alone is not enough: the removal has its own confirmation.
    await wrapper.get('[data-testid="compose-live-confirm"]').setValue('live')
    expect(publishButton(wrapper).attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="compose-removal-confirm"]').setValue('dev')
    expect(publishButton(wrapper).attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="compose-removal-confirm"]').setValue('live')
    expect(publishButton(wrapper).attributes('disabled')).toBeUndefined()

    await publishButton(wrapper).trigger('click')
    await flushPromises()

    const body = mockPublish.mock.calls[0][1]
    expect(body.packs).toEqual([])
    expect(body.client_update).toEqual(GATE)
    expect(body.confirm_removals).toBe(true)
    wrapper.unmount()
  })

  it('treats unticking the update gate as a removal to confirm', async () => {
    mockHead.mockResolvedValue({ headReleaseId: 3, release: gatedHead() })
    mockPublish.mockResolvedValue(release(4, 'dev'))
    const { wrapper } = await mountComposer('dev', ['live_ops'])
    await changeSomething(wrapper)
    await wrapper.get('[data-testid="compose-gate-keep"]').setValue(false)
    await flushPromises()

    expect(wrapper.get('[data-testid="compose-gate-removed"]').text()).toContain(
      'turns the update gate off',
    )
    expect(
      wrapper.get<HTMLInputElement>('[data-testid="compose-min-client"]').attributes('disabled'),
    ).toBeUndefined()
    await openReviewStep(wrapper)
    expect(wrapper.get('[data-testid="compose-removal-gate"]').text()).toContain(
      'Turns off the update gate',
    )
    expect(publishButton(wrapper).attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="compose-removal-confirm"]').setValue('dev')

    await publishButton(wrapper).trigger('click')
    await flushPromises()

    const body = mockPublish.mock.calls[0][1]
    expect(body.client_update).toBeNull()
    expect(body.packs).toHaveLength(2)
    expect(body.confirm_removals).toBe(true)
    wrapper.unmount()
  })

  it('says nothing was published when Config refuses an unconfirmed removal', async () => {
    mockPublish.mockRejectedValue(
      new ApiError({
        status: 422,
        code: 'removals_unconfirmed',
        message: 'this release removes all 2 assets of the channel head',
        requestId: 'req_test',
      }),
    )
    const { wrapper } = await mountComposer('dev', ['live_ops'])
    await changeSomething(wrapper)
    await openReviewStep(wrapper)

    await publishButton(wrapper).trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="compose-error"]').text()).toContain('Nothing was published')
    wrapper.unmount()
  })
})
