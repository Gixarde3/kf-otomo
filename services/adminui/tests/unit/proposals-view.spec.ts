import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import {
  approveProposal,
  approveSchemaProposal,
  getProposal,
  listProposals,
  rejectProposal,
  withdrawProposal,
  type Proposal,
  type ProposalDetail,
  type ProposalPage,
  type ReleaseManifest,
} from '@/api/config'
import { ApiError } from '@/api/errors'
import { useProposalsStore } from '@/stores/proposals'
import { useSessionStore } from '@/stores/session'
import ProposalsView from '@/views/config/ProposalsView.vue'

/**
 * Review: the list, the status filter, and the dialog with its role-gated buttons.
 *
 * The requests are stubbed; the real diff walker, the real dialog and the real
 * session store run, so what is asserted is what a reviewer would see: Approve and
 * Reject only for an admin, Withdraw only for the author, the typed word for live, a
 * reason for a rejection, and an honest message when someone else decided first.
 */

vi.mock('@/api/config', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/config')>()
  return {
    ...actual,
    listProposals: vi.fn(),
    getProposal: vi.fn(),
    approveProposal: vi.fn(),
    approveSchemaProposal: vi.fn(),
    rejectProposal: vi.fn(),
    withdrawProposal: vi.fn(),
  }
})

const mockList = vi.mocked(listProposals)
const mockGet = vi.mocked(getProposal)
const mockApprove = vi.mocked(approveProposal)
const mockApproveSchema = vi.mocked(approveSchemaProposal)
const mockReject = vi.mocked(rejectProposal)
const mockWithdraw = vi.mocked(withdrawProposal)

function manifest(version: number, minimum = '1.1.0'): ReleaseManifest {
  return {
    format: 1,
    channel: 'staging',
    releaseId: 3,
    createdAt: '2026-09-20T00:00:00Z',
    minClientVersion: minimum,
    config: { 'balance.weapons': { version, sha256: `${version}`.padStart(64, '0'), size: 10 } },
    packs: [],
  }
}

function proposal(overrides: Partial<Proposal> = {}): Proposal {
  return {
    id: 7,
    kind: 'release',
    channel: 'staging',
    status: 'pending',
    message: 'Move balance to 12',
    payload: {},
    namespace: '',
    baseReleaseId: 3,
    baseSchemaVersion: 0,
    schemaSummary: null,
    appliedSchemaVersion: null,
    summary: {
      configsAdded: 0,
      configsChanged: 1,
      configsRemoved: 0,
      packsAdded: 0,
      packsRemoved: 0,
      minClientVersionChanged: false,
      clientUpdateChanged: false,
    },
    authorId: 'usr_dana',
    authorName: 'Dana Okoye',
    reviewerId: null,
    reviewerName: null,
    decisionReason: null,
    createdAt: '2026-09-20T10:00:00Z',
    decidedAt: null,
    appliedReleaseId: null,
    error: null,
    ...overrides,
  }
}

function detail(overrides: Partial<ProposalDetail> = {}): ProposalDetail {
  return {
    ...proposal(),
    diff: {
      beforeReleaseId: 3,
      before: { manifest: manifest(11), serverManifest: null },
      after: { manifest: manifest(12), serverManifest: null },
      skippedArchived: [],
    },
    currentHeadReleaseId: 3,
    schemaDiff: null,
    currentSchemaVersion: null,
    ...overrides,
  }
}

function page(proposals: Proposal[], pendingCount = proposals.length): ProposalPage {
  return { proposals, nextBefore: null, pendingCount, approvalChannels: ['staging'] }
}

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonSpinner: true,
  IonModal: true,
}

async function mountView(roles: string[], userId = 'usr_test'): Promise<VueWrapper> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const session = useSessionStore()
  session.user = { id: userId, name: 'Test Operator', roles }
  session.status = 'authenticated'

  const router = createRouter({
    history: createMemoryHistory(),
    routes: [{ path: '/config/proposals', component: ProposalsView }],
  })
  await router.push('/config/proposals')
  await router.isReady()

  const wrapper = mount(ProposalsView, {
    global: { plugins: [router, pinia], stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  return wrapper
}

async function open(wrapper: VueWrapper, id = 7): Promise<void> {
  await wrapper.get(`[data-testid="proposal-open-${id}"]`).trigger('click')
  await flushPromises()
}

beforeEach(() => {
  mockList.mockReset()
  mockGet.mockReset()
  mockApprove.mockReset()
  mockReject.mockReset()
  mockWithdraw.mockReset()
  mockList.mockResolvedValue(page([proposal()]))
  mockGet.mockResolvedValue(detail())
})

describe('the list', () => {
  it('opens on pending proposals, with the count and what each one changes', async () => {
    const wrapper = await mountView(['viewer'])

    expect(mockList).toHaveBeenCalledWith(expect.objectContaining({ status: 'pending' }))
    expect(wrapper.get('[data-testid="proposals-pending-count"]').text()).toBe('1')
    const text = wrapper.get('[data-testid="proposals-page"]').text()
    expect(text).toContain('Move balance to 12')
    expect(text).toContain('Dana Okoye')
    expect(text).toContain('1 namespace')
    expect(text).toContain('Pending')
    wrapper.unmount()
  })

  it('re-reads with the chosen status, and All sends none', async () => {
    const wrapper = await mountView(['viewer'])

    await wrapper.get('[data-testid="proposals-filter"]').setValue('rejected')
    await flushPromises()
    expect(mockList).toHaveBeenLastCalledWith(expect.objectContaining({ status: 'rejected' }))

    await wrapper.get('[data-testid="proposals-filter"]').setValue('')
    await flushPromises()
    expect(mockList.mock.lastCall?.[0]?.status).toBeUndefined()
    wrapper.unmount()
  })

  it('says so when nothing is waiting', async () => {
    mockList.mockResolvedValue(page([], 0))
    const wrapper = await mountView(['viewer'])

    expect(wrapper.text()).toContain('Nothing is waiting for review.')
    wrapper.unmount()
  })

  it('feeds the nav badge and the approval channels to the store', async () => {
    mockList.mockResolvedValue(page([proposal()], 4))
    const wrapper = await mountView(['viewer'])

    const store = useProposalsStore()
    expect(store.pendingCount).toBe(4)
    expect(store.approvalChannels).toEqual(['staging'])
    wrapper.unmount()
  })

  it('shows a failure with a retry rather than an empty list', async () => {
    mockList.mockRejectedValue(new Error('boom'))
    const wrapper = await mountView(['viewer'])

    expect(wrapper.find('[data-testid="proposals-page"]').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('Nothing is waiting')
    wrapper.unmount()
  })
})

describe('the dialog', () => {
  it('shows the diff the proposer saw, from the snapshot', async () => {
    const wrapper = await mountView(['viewer'])
    await open(wrapper)

    const meta = wrapper.get('[data-testid="proposal-meta"]').text()
    expect(meta).toContain('Dana Okoye')
    expect(meta).toContain('release 3')
    expect(wrapper.text()).toContain('balance.weapons')
    expect(wrapper.text()).toContain('changed')
    wrapper.unmount()
  })

  it('gives a viewer neither decision nor withdraw', async () => {
    const wrapper = await mountView(['viewer'])
    await open(wrapper)

    expect(wrapper.find('[data-testid="proposal-approve"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="proposal-reject-open"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="proposal-withdraw"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('gives live_ops no decision, and Withdraw only on their own proposal', async () => {
    const stranger = await mountView(['live_ops'], 'usr_other')
    await open(stranger)
    expect(stranger.find('[data-testid="proposal-approve"]').exists()).toBe(false)
    expect(stranger.find('[data-testid="proposal-withdraw"]').exists()).toBe(false)
    stranger.unmount()

    const author = await mountView(['live_ops'], 'usr_dana')
    await open(author)
    expect(author.find('[data-testid="proposal-approve"]').exists()).toBe(false)
    expect(author.find('[data-testid="proposal-withdraw"]').exists()).toBe(true)
    author.unmount()
  })

  it('lets an admin approve a staging proposal in one click', async () => {
    mockApprove.mockResolvedValue({
      proposal: proposal({ status: 'applied', appliedReleaseId: 9 }),
      release: { releaseId: 9 } as Awaited<ReturnType<typeof approveProposal>>['release'],
    })
    const wrapper = await mountView(['admin'])
    await open(wrapper)

    const approve = wrapper.get('[data-testid="proposal-approve"]')
    expect(approve.attributes('disabled')).toBeUndefined()
    expect(wrapper.find('[data-testid="proposal-live-gate"]').exists()).toBe(false)
    await approve.trigger('click')
    await flushPromises()

    expect(mockApprove).toHaveBeenCalledWith(7)
    expect(mockList).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('asks for the word live before approving a live proposal', async () => {
    mockGet.mockResolvedValue(detail({ channel: 'live' }))
    const wrapper = await mountView(['admin'])
    await open(wrapper)

    const approve = wrapper.get('[data-testid="proposal-approve"]')
    expect(approve.attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="proposal-live-confirm"]').setValue('Live')
    expect(approve.attributes('disabled')).toBeDefined()
    await wrapper.get('[data-testid="proposal-live-confirm"]').setValue('live')
    expect(approve.attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('requires a reason to reject, and sends it trimmed', async () => {
    mockReject.mockResolvedValue(proposal({ status: 'rejected' }))
    const wrapper = await mountView(['admin'])
    await open(wrapper)

    await wrapper.get('[data-testid="proposal-reject-open"]').trigger('click')
    const confirm = wrapper.get('[data-testid="proposal-reject-confirm"]')
    expect(confirm.attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-testid="proposal-reason-hint"]').text()).toContain('required')

    await wrapper.get('[data-testid="proposal-reason-input"]').setValue('   ')
    expect(confirm.attributes('disabled')).toBeDefined()
    await wrapper
      .get('[data-testid="proposal-reason-input"]')
      .setValue('  Not before the freeze ends ')
    expect(confirm.attributes('disabled')).toBeUndefined()

    await confirm.trigger('click')
    await flushPromises()
    expect(mockReject).toHaveBeenCalledWith(7, 'Not before the freeze ends')
    wrapper.unmount()
  })

  it('withdraws the author’s own proposal', async () => {
    mockWithdraw.mockResolvedValue(proposal({ status: 'withdrawn' }))
    const wrapper = await mountView(['live_ops'], 'usr_dana')
    await open(wrapper)

    await wrapper.get('[data-testid="proposal-withdraw"]').trigger('click')
    await flushPromises()
    expect(mockWithdraw).toHaveBeenCalledWith(7)
    wrapper.unmount()
  })

  it('says the proposal went stale and re-reads it when the channel moved', async () => {
    mockApprove.mockRejectedValue(
      new ApiError({
        status: 409,
        code: 'stale_revision',
        message: 'channel staging has moved',
        requestId: null,
      }),
    )
    const wrapper = await mountView(['admin'])
    await open(wrapper)
    mockGet.mockResolvedValue(detail({ status: 'stale', currentHeadReleaseId: 5 }))

    await wrapper.get('[data-testid="proposal-approve"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="proposal-action-error"]').text()).toContain('stale')
    expect(wrapper.get('[data-testid="proposal-status"]').text()).toBe('Stale')
    expect(wrapper.find('[data-testid="proposal-approve"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('says someone else decided first when the proposal is no longer pending', async () => {
    mockApprove.mockRejectedValue(
      new ApiError({
        status: 409,
        code: 'proposal_not_pending',
        message: 'proposal is rejected, not pending',
        requestId: null,
      }),
    )
    const wrapper = await mountView(['admin'])
    await open(wrapper)
    mockGet.mockResolvedValue(
      detail({ status: 'rejected', reviewerName: 'Ana Ruiz', decisionReason: 'no' }),
    )

    await wrapper.get('[data-testid="proposal-approve"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="proposal-action-error"]').text()).toContain('first')
    expect(wrapper.get('[data-testid="proposal-reviewer"]').text()).toContain('Ana Ruiz')
    wrapper.unmount()
  })

  it('warns, before approving, that a moved channel will refuse it', async () => {
    mockGet.mockResolvedValue(detail({ currentHeadReleaseId: 5 }))
    const wrapper = await mountView(['admin'])
    await open(wrapper)

    expect(wrapper.get('[data-testid="proposal-head-moved"]').text()).toContain('release 5')
    wrapper.unmount()
  })

  it('tells the reviewer which archived namespaces a promote would leave out', async () => {
    const base = detail()
    mockGet.mockResolvedValue(detail({ diff: { ...base.diff!, skippedArchived: ['balance.old'] } }))
    const wrapper = await mountView(['admin'])
    await open(wrapper)

    expect(wrapper.get('[data-testid="proposal-skipped-archived"]').text()).toContain('balance.old')
    wrapper.unmount()
  })

  it('reports a proposal that cannot be read', async () => {
    mockGet.mockRejectedValue(new Error('gone'))
    const wrapper = await mountView(['viewer'])
    await open(wrapper)

    expect(wrapper.find('[data-testid="proposal-load-error"]').exists()).toBe(true)
    wrapper.unmount()
  })
})

describe('a schema proposal', () => {
  const finding = { source: 'draft', pointer: '/rows/0/damage', message: 'must be integer' }

  function schemaProposal(overrides: Partial<Proposal> = {}): Proposal {
    return proposal({
      id: 12,
      kind: 'schema',
      channel: '',
      namespace: 'balance.weapons',
      message: 'Damage is a whole number',
      baseReleaseId: 0,
      baseSchemaVersion: 4,
      summary: null,
      schemaSummary: { changes: 1, warnings: [], breaking: [] },
      ...overrides,
    })
  }

  function schemaDetail(overrides: Partial<ProposalDetail> = {}): ProposalDetail {
    return {
      ...schemaProposal(),
      diff: null,
      currentHeadReleaseId: 0,
      schemaDiff: {
        beforeSchemaVersion: 4,
        before: { type: 'object', properties: { damage: { type: 'number' } } },
        after: { type: 'object', properties: { damage: { type: 'integer' } } },
      },
      currentSchemaVersion: 4,
      ...overrides,
    }
  }

  beforeEach(() => {
    mockList.mockResolvedValue(page([schemaProposal()]))
    mockGet.mockResolvedValue(schemaDetail())
    mockApproveSchema.mockReset()
  })

  it('lists the namespace and how much it changes', async () => {
    const wrapper = await mountView(['viewer'])

    const text = wrapper.get('[data-testid="proposals-page"]').text()
    expect(text).toContain('Schema')
    expect(text).toContain('balance.weapons')
    expect(text).toContain('1 change')
    wrapper.unmount()
  })

  it('shows the schema diff and the version it was written against', async () => {
    const wrapper = await mountView(['viewer'])
    await open(wrapper, 12)

    expect(wrapper.get('[data-testid="proposal-target"]').text()).toContain('balance.weapons')
    expect(wrapper.get('[data-testid="proposal-meta"]').text()).toContain('schema v4')
    expect(wrapper.text()).toContain('damage')
    expect(wrapper.find('[data-testid="proposal-schema-moved"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('says when the schema has moved since', async () => {
    mockGet.mockResolvedValue(schemaDetail({ currentSchemaVersion: 6 }))
    const wrapper = await mountView(['admin'])
    await open(wrapper, 12)

    expect(wrapper.get('[data-testid="proposal-schema-moved"]').text()).toContain('v6')
    wrapper.unmount()
  })

  it('lets an admin approve it into the next schema version', async () => {
    mockApproveSchema.mockResolvedValue({
      proposal: schemaProposal({ status: 'applied', appliedSchemaVersion: 5 }),
      schema: {
        namespace: 'balance.weapons',
        schemaVersion: 5,
        schema: {},
        createdBy: 'usr_test',
        createdByName: 'Test Operator',
        createdAt: '2026-09-20T11:00:00Z',
      },
      warnings: [],
    })
    const wrapper = await mountView(['admin'])
    await open(wrapper, 12)

    await wrapper.get('[data-testid="proposal-approve"]').trigger('click')
    await flushPromises()

    expect(mockApproveSchema).toHaveBeenCalledWith(12, { acceptBreaking: false })
    expect(mockApprove).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('makes the admin accept the data it breaks before approving', async () => {
    mockGet.mockResolvedValue(
      schemaDetail({ schemaSummary: { changes: 1, warnings: [], breaking: [finding] } }),
    )
    mockApproveSchema.mockResolvedValue({
      proposal: schemaProposal({ status: 'applied', appliedSchemaVersion: 5 }),
      schema: {
        namespace: 'balance.weapons',
        schemaVersion: 5,
        schema: {},
        createdBy: '',
        createdByName: '',
        createdAt: '',
      },
      warnings: [finding],
    })
    const wrapper = await mountView(['admin'])
    await open(wrapper, 12)

    expect(wrapper.get('[data-testid="proposal-breaking"]').text()).toContain('/rows/0/damage')
    const approve = wrapper.get('[data-testid="proposal-approve"]')
    expect(approve.attributes('disabled')).toBeDefined()

    await wrapper.get('[data-testid="proposal-accept-breaking"]').setValue(true)
    expect(approve.attributes('disabled')).toBeUndefined()
    await approve.trigger('click')
    await flushPromises()

    expect(mockApproveSchema).toHaveBeenCalledWith(12, { acceptBreaking: true })
    wrapper.unmount()
  })

  it('asks again when the data changed and approval now breaks it', async () => {
    mockApproveSchema.mockRejectedValueOnce(
      new ApiError({
        status: 409,
        code: 'breaking_change',
        message: 'this schema would make 1 value(s) invalid',
        requestId: null,
        details: { errors: [finding], warnings: [] },
      }),
    )
    const wrapper = await mountView(['admin'])
    await open(wrapper, 12)

    await wrapper.get('[data-testid="proposal-approve"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="proposal-action-error"]').text()).toContain('data changed')
    expect(wrapper.get('[data-testid="proposal-breaking"]').text()).toContain('/rows/0/damage')
    expect(wrapper.find('[data-testid="proposal-accept-breaking"]').exists()).toBe(true)
    wrapper.unmount()
  })
})
