<script setup lang="ts">
import { IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onMounted, ref, watch } from 'vue'

import {
  approveProposal,
  approveSchemaProposal,
  getProposal,
  isProposalNotPending,
  isStaleRevision,
  listProposals,
  PROPOSAL_STATUSES,
  rejectProposal,
  schemaRefusalFrom,
  withdrawProposal,
  type Proposal,
  type ProposalDetail,
  type ProposalStatus,
  type SchemaFinding,
} from '@/api/config'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { hasRoleAtLeast } from '@/auth/roles'
import {
  Breadcrumbs,
  DataTable,
  FormField,
  PageHeader,
  Panel,
  SelectInput,
  StatusBadge,
  Toolbar,
  ViewState,
} from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'
import { showToast } from '@/composables/useToast'
import ProposalDialog from '@/config/ProposalDialog.vue'
import {
  canWithdraw,
  KIND_LABELS,
  proposalTarget,
  STATUS_LABELS_BY_PROPOSAL,
  statusKind,
  summaryLine,
} from '@/config/proposals'
import { useProposalsStore } from '@/stores/proposals'
import { useSessionStore } from '@/stores/session'

/**
 * Review: the change proposals live_ops write and an admin decides.
 *
 * Anyone who can sign in can read the list and open a proposal; only an admin sees
 * Approve and Reject, and only the author sees Withdraw. Those are the experience:
 * Config and the gateway refuse the same calls on their own.
 *
 * The status filter defaults to Pending, which is what a reviewer came for. After
 * any decision the list and the nav badge are re-read from the server rather than
 * patched locally, so what the page shows is what the next reviewer will see.
 */

const PAGE_SIZE = 25

const session = useSessionStore()
const proposalsStore = useProposalsStore()

const isAdmin = computed(
  () => session.status === 'authenticated' && hasRoleAtLeast(session.roles, 'admin'),
)

const columns: DataTableColumn[] = [
  { key: 'id', label: 'Proposal' },
  { key: 'kind', label: 'Change' },
  { key: 'target', label: 'Channel or namespace' },
  { key: 'message', label: 'Message' },
  { key: 'authorName', label: 'Proposed by' },
  { key: 'createdAt', label: 'Created' },
  { key: 'status', label: 'Status' },
]

const filter = ref<ProposalStatus | ''>('pending')
const loading = ref(true)
const failure = ref<FailureMessage | null>(null)
const rows = ref<Proposal[]>([])
const nextBefore = ref<number | null>(null)
const pendingCount = ref(0)

const dialogOpen = ref(false)
const detailLoading = ref(false)
const detailError = ref<string | null>(null)
const detail = ref<ProposalDetail | null>(null)
const acting = ref(false)
const actionError = ref<string | null>(null)
/** The breakage the last schema approval was refused for, so the dialog asks to accept it. */
const approvalBreaking = ref<SchemaFinding[] | null>(null)

async function load(): Promise<void> {
  loading.value = true
  failure.value = null
  try {
    const page = await listProposals({
      status: filter.value === '' ? undefined : filter.value,
      limit: PAGE_SIZE,
    })
    rows.value = page.proposals
    nextBefore.value = page.nextBefore
    pendingCount.value = page.pendingCount
    proposalsStore.adopt(page.pendingCount, page.approvalChannels)
  } catch (error) {
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
}

async function loadOlder(): Promise<void> {
  if (nextBefore.value === null) return
  try {
    const page = await listProposals({
      status: filter.value === '' ? undefined : filter.value,
      before: nextBefore.value,
      limit: PAGE_SIZE,
    })
    rows.value = [...rows.value, ...page.proposals]
    nextBefore.value = page.nextBefore
  } catch (error) {
    failure.value = describeFailure(error)
  }
}

watch(filter, () => void load())
onMounted(load)

function formatWhen(value: string): string {
  const at = Date.parse(value)
  return Number.isNaN(at) ? value : new Date(at).toLocaleString()
}

async function openProposal(row: Proposal): Promise<void> {
  dialogOpen.value = true
  detailLoading.value = true
  detailError.value = null
  actionError.value = null
  approvalBreaking.value = null
  detail.value = null
  try {
    detail.value = await getProposal(row.id)
  } catch (error) {
    detailError.value = describeFailure(error).summary
  } finally {
    detailLoading.value = false
  }
}

function closeDialog(): void {
  dialogOpen.value = false
  detail.value = null
}

/** Re-read the open proposal and the list, after a decision or a refusal. */
async function reloadAfter(id: number): Promise<void> {
  await load()
  try {
    detail.value = await getProposal(id)
  } catch {
    // The list is already fresh; the dialog keeps what it had.
  }
}

/**
 * Approving a schema proposal saves the next schema version. A 409 breaking_change
 * leaves the proposal pending with the values it would break, so the dialog asks
 * the admin to accept them and approve again; the other refusals read as a release's.
 */
async function approveSchema(current: ProposalDetail, acceptBreaking: boolean): Promise<void> {
  try {
    const done = await approveSchemaProposal(current.id, { acceptBreaking })
    const warned = done.warnings.length
    showToast(
      'success',
      `Saved ${current.namespace} schema v${done.schema.schemaVersion}` +
        (warned > 0 ? ` with ${warned} warning${warned === 1 ? '' : 's'}` : ''),
    )
    closeDialog()
    await load()
  } catch (error) {
    const refused = schemaRefusalFrom(error)
    if (refused?.kind === 'breaking') {
      approvalBreaking.value = refused.findings
      actionError.value =
        'The data changed since this was proposed, and approving now would break the values listed. Accept them to approve anyway.'
      await reloadAfter(current.id)
    } else if (isStaleRevision(error)) {
      actionError.value = `A save to the ${current.namespace} schema since this was proposed changed the same parts, so it was not applied and is now marked stale. Ask the author to propose again.`
      await reloadAfter(current.id)
    } else if (isProposalNotPending(error)) {
      actionError.value = 'Someone else decided this proposal first.'
      await reloadAfter(current.id)
    } else {
      // A located 400 means the schema is refused now (the proposal is failed): its
      // message names what broke.
      actionError.value = refused !== null ? refused.message : describeFailure(error).summary
      await reloadAfter(current.id)
    }
  }
}

async function approve(acceptBreaking = false): Promise<void> {
  const current = detail.value
  if (current === null) return
  acting.value = true
  actionError.value = null
  if (current.kind === 'schema') {
    try {
      await approveSchema(current, acceptBreaking)
    } finally {
      acting.value = false
    }
    return
  }
  try {
    const done = await approveProposal(current.id)
    showToast('success', `Applied as release ${done.release.releaseId} on ${current.channel}`)
    closeDialog()
    await load()
  } catch (error) {
    if (isStaleRevision(error)) {
      actionError.value = `${current.channel} moved since this was proposed, so it was not applied and is now marked stale. Ask the author to propose again.`
      await reloadAfter(current.id)
    } else if (isProposalNotPending(error)) {
      actionError.value = 'Someone else decided this proposal first.'
      await reloadAfter(current.id)
    } else {
      actionError.value = describeFailure(error).summary
      await reloadAfter(current.id)
    }
  } finally {
    acting.value = false
  }
}

async function reject(reason: string): Promise<void> {
  const current = detail.value
  if (current === null) return
  acting.value = true
  actionError.value = null
  try {
    await rejectProposal(current.id, reason)
    showToast('success', `Rejected proposal ${current.id}`)
    closeDialog()
    await load()
  } catch (error) {
    actionError.value = isProposalNotPending(error)
      ? 'Someone else decided this proposal first.'
      : describeFailure(error).summary
    await reloadAfter(current.id)
  } finally {
    acting.value = false
  }
}

async function withdraw(): Promise<void> {
  const current = detail.value
  if (current === null) return
  acting.value = true
  actionError.value = null
  try {
    await withdrawProposal(current.id)
    showToast('success', `Withdrew proposal ${current.id}`)
    closeDialog()
    await load()
  } catch (error) {
    actionError.value = isProposalNotPending(error)
      ? 'This proposal was already decided.'
      : describeFailure(error).summary
    await reloadAfter(current.id)
  } finally {
    acting.value = false
  }
}

const withdrawable = computed(
  () => detail.value !== null && canWithdraw(detail.value, session.user?.id),
)
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <IonMenuButton slot="start" />
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page" data-testid="proposals-page">
        <PageHeader title="Review">
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
        </PageHeader>

        <p class="proposals__lede">
          Changes live_ops propose to a channel or to a namespace's schema wait here for an admin.
          <strong data-testid="proposals-pending-count">{{ pendingCount }}</strong>
          pending.
        </p>

        <Toolbar class="proposals__filters">
          <FormField label="Status">
            <SelectInput v-model="filter" aria-label="Status" data-testid="proposals-filter">
              <option value="">All</option>
              <option v-for="status in PROPOSAL_STATUSES" :key="status" :value="status">
                {{ STATUS_LABELS_BY_PROPOSAL[status] }}
              </option>
            </SelectInput>
          </FormField>
        </Toolbar>

        <ViewState
          :loading="loading"
          :failure="failure"
          :empty="rows.length === 0"
          loading-label="Loading proposals..."
          empty-title="No proposals"
          :empty-detail="
            filter === 'pending'
              ? 'Nothing is waiting for review.'
              : 'No proposal matches this status.'
          "
          @retry="load"
        >
          <Panel title="Proposals" :padding="false">
            <DataTable
              :columns="columns"
              :rows="rows"
              row-key="id"
              @row-click="(row: Proposal) => void openProposal(row)"
            >
              <template #cell-id="{ row }">
                <button
                  type="button"
                  class="proposals__open"
                  :data-testid="`proposal-open-${row.id}`"
                  @click.stop="openProposal(row)"
                >
                  {{ row.id }}
                </button>
              </template>
              <template #cell-kind="{ row }">{{ KIND_LABELS[row.kind] }}</template>
              <template #cell-target="{ row }">{{ proposalTarget(row) }}</template>
              <template #cell-message="{ row }">
                {{ row.message }}
                <span v-if="summaryLine(row) !== ''" class="proposals__summary">
                  ({{ summaryLine(row) }})
                </span>
              </template>
              <template #cell-createdAt="{ row }">{{ formatWhen(row.createdAt) }}</template>
              <template #cell-status="{ row }">
                <StatusBadge :status="statusKind(row.status)" small>{{
                  STATUS_LABELS_BY_PROPOSAL[row.status]
                }}</StatusBadge>
              </template>
            </DataTable>
          </Panel>
          <p v-if="nextBefore !== null" class="proposals__more">
            <button type="button" data-testid="proposals-older" @click="loadOlder">
              Show older
            </button>
          </p>
        </ViewState>
      </div>
    </IonContent>

    <ProposalDialog
      :open="dialogOpen"
      :loading="detailLoading"
      :error="detailError"
      :proposal="detail"
      :can-decide="isAdmin"
      :can-withdraw="withdrawable"
      :pending="acting"
      :action-error="actionError"
      :approval-breaking="approvalBreaking"
      @approve="approve"
      @reject="reject"
      @withdraw="withdraw"
      @close="closeDialog"
    />
  </IonPage>
</template>

<style scoped>
.proposals__lede {
  color: var(--ds-text-muted);
  margin: 0 0 var(--ds-space-3);
}

.proposals__filters {
  margin-bottom: var(--ds-space-4);
}

.proposals__open {
  background: none;
  border: 0;
  color: var(--ds-accent);
  cursor: pointer;
  font: inherit;
  padding: 0;
  text-decoration: underline;
}

.proposals__summary {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
}

.proposals__more {
  margin-top: var(--ds-space-3);
}
</style>
