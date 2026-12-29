import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import {
  createProposal,
  getApprovalChannels,
  getChannelHead,
  listNamespaces,
  listPacks,
  listVersions,
  publishRelease,
  type NamespaceSummary,
  type Release,
} from '@/api/config'
import { ApiError } from '@/api/errors'
import { useSessionStore } from '@/stores/session'
import ReleaseComposeView from '@/views/config/ReleaseComposeView.vue'

/**
 * The composer's second face: "Propose change" for a live_ops session on a channel
 * the deployment routes through approval (CONFIG_APPROVAL_CHANNELS).
 *
 * The same selection builds one body; what differs is where it is sent. So the tests
 * pin the three decisions that matter: who proposes (live_ops, not admin, on a listed
 * channel), that a proposal goes to POST /proposals and never to the publish route,
 * and that an unreadable list means the ordinary Publish, since Config still refuses
 * what it must.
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
    getReleaseSuggestion: vi.fn().mockRejectedValue(new Error('suggest unavailable')),
    createProposal: vi.fn(),
    getApprovalChannels: vi.fn(),
  }
})

const mockHead = vi.mocked(getChannelHead)
const mockNamespaces = vi.mocked(listNamespaces)
const mockVersions = vi.mocked(listVersions)
const mockPacks = vi.mocked(listPacks)
const mockPublish = vi.mocked(publishRelease)
const mockPropose = vi.mocked(createProposal)
const mockApproval = vi.mocked(getApprovalChannels)

const BALANCE: NamespaceSummary = {
  name: 'balance.weapons',
  audience: 'client',
  description: '',
  latestVersion: 11,
  draft: { revision: 1, updatedAt: '2026-09-20T00:00:00Z', hasUnpublishedChanges: false },
}

function release(id: number, channel: string): Release {
  const manifest = {
    format: 1,
    channel,
    releaseId: id,
    createdAt: '2026-09-20T00:00:00Z',
    minClientVersion: '1.1.0',
    config: { 'balance.weapons': { version: 11, sha256: '33'.repeat(32), size: 640 } },
    packs: [],
  }
  return {
    releaseId: id,
    channel,
    manifestSha256: 'ff'.repeat(32),
    serverManifestSha256: null,
    minClientVersion: '1.1.0',
    message: `release ${id}`,
    createdBy: 'admin@example.com',
    createdAt: '2026-09-20T00:00:00Z',
    manifest,
    serverManifest: { ...manifest, config: {} },
  }
}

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
      { path: '/config/releases/:channel/compose', component: ReleaseComposeView },
      { path: '/config/releases/:channel/:releaseId', component: { template: '<div />' } },
      { path: '/config/proposals', component: { template: '<div />' } },
    ],
  })
  await router.push(`/config/releases/${channel}/compose`)
  await router.isReady()

  const wrapper = mount(ReleaseComposeView, {
    global: { plugins: [router, pinia], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  await flushPromises()
  return { wrapper, router }
}

/** Change the selection so there is something to send, and give it a message. */
async function readyToSend(wrapper: VueWrapper): Promise<void> {
  await wrapper.get('[data-testid="compose-message"]').setValue('Move balance 11 to 10')
  await wrapper
    .get<HTMLSelectElement>('[data-testid="compose-version-balance.weapons"]')
    .setValue('10')
  await flushPromises()
}

function button(wrapper: VueWrapper) {
  return wrapper.get('[data-testid="compose-publish"]')
}

function reviewButton(wrapper: VueWrapper) {
  return wrapper.get('[data-testid="compose-review-open"]')
}

/** The final button lives in the review step. */
async function openReview(wrapper: VueWrapper): Promise<void> {
  await reviewButton(wrapper).trigger('click')
  await flushPromises()
}

beforeEach(() => {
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
  mockPropose.mockReset()
  mockApproval.mockReset()
  mockApproval.mockResolvedValue(['staging'])
})

describe('Propose change', () => {
  it('replaces Publish for a live_ops session on a channel that needs approval', async () => {
    const { wrapper } = await mountComposer('staging', ['live_ops'])

    expect(reviewButton(wrapper).text()).toContain('Review and propose')
    expect(wrapper.get('[data-testid="compose-propose-note"]').text()).toContain('approval')
    wrapper.unmount()
  })

  it('sends the composed body to POST /proposals, never to the publish route', async () => {
    mockPropose.mockResolvedValue({ id: 41 } as Awaited<ReturnType<typeof createProposal>>)
    const { wrapper, router } = await mountComposer('staging', ['live_ops'])
    await readyToSend(wrapper)
    await openReview(wrapper)

    await button(wrapper).trigger('click')
    await flushPromises()

    expect(mockPublish).not.toHaveBeenCalled()
    expect(mockPropose).toHaveBeenCalledTimes(1)
    expect(mockPropose).toHaveBeenCalledWith({
      kind: 'release',
      channel: 'staging',
      payload: {
        base_release_id: 3,
        versions: [{ namespace: 'balance.weapons', version: 10 }],
        packs: [],
        min_client_version: '1.1.0',
        message: 'Move balance 11 to 10',
        client_update: null,
      },
    })
    expect(router.currentRoute.value.path).toBe('/config/proposals')
    wrapper.unmount()
  })

  it('keeps Publish on a channel the deployment does not route through approval', async () => {
    const { wrapper } = await mountComposer('dev', ['live_ops'])

    expect(reviewButton(wrapper).text()).toContain('Review and publish')
    expect(wrapper.find('[data-testid="compose-propose-note"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('never turns an admin into a proposer, and does not even ask', async () => {
    const { wrapper } = await mountComposer('staging', ['admin'])

    expect(reviewButton(wrapper).text()).toContain('Review and publish')
    expect(mockApproval).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('treats an unreadable list as no approval channels', async () => {
    mockApproval.mockRejectedValue(new Error('network'))
    const { wrapper } = await mountComposer('staging', ['live_ops'])

    expect(reviewButton(wrapper).text()).toContain('Review and publish')
    wrapper.unmount()
  })

  it('lets live_ops compose live when live is an approval channel, with no typed word', async () => {
    mockApproval.mockResolvedValue(['live'])
    const { wrapper } = await mountComposer('live', ['live_ops'])

    expect(wrapper.find('[data-testid="compose-live-denied"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="compose-live-gate"]').exists()).toBe(false)
    expect(reviewButton(wrapper).text()).toContain('Review and propose')
    wrapper.unmount()
  })

  it('still refuses live_ops on live when live is not an approval channel', async () => {
    const { wrapper } = await mountComposer('live', ['live_ops'])

    expect(wrapper.get('[data-testid="compose-live-denied"]').text()).toContain('administrators')
    wrapper.unmount()
  })

  it('shows the stale dialog when the head moved under the proposal', async () => {
    mockPropose.mockRejectedValue(
      new ApiError({
        status: 409,
        code: 'stale_release',
        message: 'channel staging has moved from release 3 to 5',
        requestId: null,
      }),
    )
    const { wrapper } = await mountComposer('staging', ['live_ops'])
    await readyToSend(wrapper)
    await openReview(wrapper)

    await button(wrapper).trigger('click')
    await flushPromises()

    expect(wrapper.findComponent({ name: 'StaleReleaseDialog' }).exists()).toBe(true)
    wrapper.unmount()
  })

  it('explains an approval_required refusal from a stale idea of the list', async () => {
    mockApproval.mockResolvedValue([])
    mockPublish.mockRejectedValue(
      new ApiError({
        status: 403,
        code: 'approval_required',
        message: 'changes to staging need an admin approval',
        requestId: null,
      }),
    )
    const { wrapper } = await mountComposer('staging', ['live_ops'])
    await readyToSend(wrapper)
    await openReview(wrapper)

    await button(wrapper).trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="compose-error"]').text()).toContain('approve')
    wrapper.unmount()
  })
})
