<script setup lang="ts">
import { IonSpinner } from '@ionic/vue'
import { computed, ref, watch } from 'vue'

import type { ProposalDetail, SchemaFinding } from '@/api/config'
import { Dialog, StatusBadge } from '@/components/ui'
import DiffView from '@/config/DiffView.vue'
import ReleaseDiffPanel from '@/config/ReleaseDiffPanel.vue'
import {
  approveNeedsTypedConfirm,
  KIND_LABELS,
  proposalDiffs,
  schemaMovedSince,
  schemaProposalChanges,
  STATUS_LABELS_BY_PROPOSAL,
  statusKind,
} from '@/config/proposals'

/**
 * One proposal in full: who wrote it, what it changes (the same release diff the
 * composer previews, read from the snapshot taken when it was written), and the
 * controls that fit the viewer's role and the proposal's state.
 *
 * It owns no request. The page passes `canDecide` (an admin), `canWithdraw` (the
 * author) and the pending flag, and hears `approve`, `reject` and `withdraw`.
 * Approving on live asks for the word typed, as publishing and promoting do;
 * rejecting asks for a reason, which Config requires and keeps.
 *
 * A schema proposal shows the schema diff instead of the manifests, what the save
 * warned about, and the existing values it would make invalid. When there are
 * any, approving asks the admin to accept that breakage first, the same choice
 * "Save anyway" is on the schema page.
 */

const props = defineProps<{
  open: boolean
  loading: boolean
  /** A failure to read the proposal, shown in place of it. */
  error: string | null
  proposal: ProposalDetail | null
  canDecide: boolean
  canWithdraw: boolean
  pending: boolean
  /** The refusal of the last action, shown above the buttons. */
  actionError: string | null
  /**
   * The breakage an approval was refused for (409 breaking_change): data changed
   * since the proposal was written, so it is newer than the proposal's own list.
   */
  approvalBreaking?: SchemaFinding[] | null
}>()

const emit = defineEmits<{
  approve: [acceptBreaking: boolean]
  reject: [reason: string]
  withdraw: []
  close: []
}>()

const typed = ref('')
const reason = ref('')
const rejecting = ref(false)
const acceptBreaking = ref(false)

watch(
  () => [props.open, props.proposal?.id] as const,
  () => {
    typed.value = ''
    reason.value = ''
    rejecting.value = false
    acceptBreaking.value = false
  },
)

const isSchema = computed(() => props.proposal?.kind === 'schema')
const diffs = computed(() =>
  props.proposal === null || isSchema.value ? null : proposalDiffs(props.proposal),
)
const schemaChanges = computed(() =>
  props.proposal === null ? null : schemaProposalChanges(props.proposal),
)
const schemaWarnings = computed(() => props.proposal?.schemaSummary?.warnings ?? [])
/** What approving would break: the approval's own refusal when there is one, else the snapshot's. */
const breaking = computed<SchemaFinding[]>(() => {
  if (props.approvalBreaking != null && props.approvalBreaking.length > 0) {
    return props.approvalBreaking
  }
  return props.proposal?.schemaSummary?.breaking ?? []
})
const isPending = computed(() => props.proposal?.status === 'pending')
const needsTyped = computed(
  () =>
    props.proposal !== null && !isSchema.value && approveNeedsTypedConfirm(props.proposal.channel),
)
const needsAccept = computed(() => isSchema.value && breaking.value.length > 0)
const headMoved = computed(
  () =>
    props.proposal !== null &&
    !isSchema.value &&
    isPending.value &&
    props.proposal.currentHeadReleaseId !== props.proposal.baseReleaseId,
)
const schemaMoved = computed(() => props.proposal !== null && schemaMovedSince(props.proposal))
const canApprove = computed(
  () =>
    !props.pending &&
    isPending.value &&
    (!needsTyped.value || typed.value === 'live') &&
    (!needsAccept.value || acceptBreaking.value),
)

function findingText(finding: SchemaFinding): string {
  const at = finding.pointer === '' ? '/' : finding.pointer
  return `${finding.source} ${at}: ${finding.message}`
}
const canReject = computed(() => !props.pending && reason.value.trim() !== '')

function formatWhen(value: string | null): string {
  if (value === null) return ''
  const at = Date.parse(value)
  return Number.isNaN(at) ? value : new Date(at).toLocaleString()
}
</script>

<template>
  <Dialog
    :open="props.open"
    :title="props.proposal ? `Proposal ${props.proposal.id}` : 'Proposal'"
    size="lg"
    :busy="props.pending"
    @close="emit('close')"
  >
    <div v-if="props.loading" class="proposal__busy">
      <IonSpinner name="dots" />
      <p>Reading the proposal...</p>
    </div>

    <p v-else-if="props.error !== null" class="proposal__error" data-testid="proposal-load-error">
      {{ props.error }}
    </p>

    <template v-else-if="props.proposal !== null">
      <dl class="proposal__meta" data-testid="proposal-meta">
        <dt>Change</dt>
        <dd v-if="isSchema" data-testid="proposal-target">
          Schema of <strong>{{ props.proposal.namespace }}</strong>
        </dd>
        <dd v-else data-testid="proposal-target">
          {{ KIND_LABELS[props.proposal.kind] }} on <strong>{{ props.proposal.channel }}</strong>
        </dd>
        <dt>Status</dt>
        <dd>
          <StatusBadge
            :status="statusKind(props.proposal.status)"
            small
            data-testid="proposal-status"
            >{{ STATUS_LABELS_BY_PROPOSAL[props.proposal.status] }}</StatusBadge
          >
        </dd>
        <dt>Proposed by</dt>
        <dd data-testid="proposal-author">
          {{ props.proposal.authorName }} · {{ formatWhen(props.proposal.createdAt) }}
        </dd>
        <dt>Message</dt>
        <dd>{{ props.proposal.message }}</dd>
        <dt>Written against</dt>
        <dd v-if="isSchema">schema v{{ props.proposal.baseSchemaVersion }}</dd>
        <dd v-else>release {{ props.proposal.baseReleaseId }}</dd>
        <template v-if="props.proposal.reviewerName !== null">
          <dt>Decided by</dt>
          <dd data-testid="proposal-reviewer">
            {{ props.proposal.reviewerName }} · {{ formatWhen(props.proposal.decidedAt) }}
          </dd>
        </template>
        <template v-if="props.proposal.decisionReason !== null">
          <dt>Reason</dt>
          <dd data-testid="proposal-reason">{{ props.proposal.decisionReason }}</dd>
        </template>
        <template v-if="props.proposal.appliedReleaseId !== null">
          <dt>Release</dt>
          <dd>{{ props.proposal.appliedReleaseId }}</dd>
        </template>
        <template v-if="props.proposal.appliedSchemaVersion !== null">
          <dt>Saved as</dt>
          <dd data-testid="proposal-applied-schema">
            schema v{{ props.proposal.appliedSchemaVersion }}
          </dd>
        </template>
        <template v-if="props.proposal.error !== null">
          <dt>Error</dt>
          <dd data-testid="proposal-failure">{{ props.proposal.error }}</dd>
        </template>
      </dl>

      <p v-if="headMoved" class="proposal__warn" role="status" data-testid="proposal-head-moved">
        {{ props.proposal.channel }} is now at release {{ props.proposal.currentHeadReleaseId }}.
        This proposal was written against {{ props.proposal.baseReleaseId }}, so approving it will
        be refused as stale.
      </p>

      <p
        v-if="props.proposal.diff !== null && props.proposal.diff.skippedArchived.length > 0"
        class="proposal__warn"
        role="status"
        data-testid="proposal-skipped-archived"
      >
        Archived, so left out of this promote: {{ props.proposal.diff.skippedArchived.join(', ') }}.
      </p>

      <p
        v-if="schemaMoved"
        class="proposal__warn"
        role="status"
        data-testid="proposal-schema-moved"
      >
        The {{ props.proposal.namespace }} schema is now at v{{
          props.proposal.currentSchemaVersion
        }}. This proposal was written against v{{ props.proposal.baseSchemaVersion }}; approving
        merges its changes onto the newer version, and is refused as stale if a save since changed
        the same parts.
      </p>

      <template v-if="isSchema">
        <section
          v-if="breaking.length > 0"
          class="proposal__breaking"
          role="status"
          data-testid="proposal-breaking"
        >
          <p class="proposal__live-title">This change breaks existing data</p>
          <p>
            Under this schema, {{ breaking.length }}
            {{ breaking.length === 1 ? 'value' : 'values' }} that are valid now would not be.
          </p>
          <ul class="proposal__findings">
            <li v-for="(finding, index) in breaking" :key="index">{{ findingText(finding) }}</li>
          </ul>
        </section>

        <section
          v-if="schemaWarnings.length > 0"
          class="proposal__warn"
          role="status"
          data-testid="proposal-schema-warnings"
        >
          <p class="proposal__live-title">Warnings</p>
          <ul class="proposal__findings">
            <li v-for="(finding, index) in schemaWarnings" :key="index">
              {{ findingText(finding) }}
            </li>
          </ul>
        </section>

        <template v-if="schemaChanges !== null && props.proposal.schemaDiff !== null">
          <h3 class="proposal__subheading">Schema</h3>
          <DiffView
            :changes="schemaChanges"
            :from-ref="`v${props.proposal.schemaDiff.beforeSchemaVersion}`"
            to-ref="proposed"
            :from-document="props.proposal.schemaDiff.before"
            :to-document="props.proposal.schemaDiff.after"
            compact
          />
        </template>
        <p v-else class="proposal__hint" data-testid="proposal-no-diff">
          This proposal carries no diff snapshot.
        </p>
      </template>

      <template v-else-if="diffs !== null">
        <h3 class="proposal__subheading">Client manifest</h3>
        <ReleaseDiffPanel :diff="diffs.client" />
        <h3 class="proposal__subheading">Server manifest</h3>
        <ReleaseDiffPanel :diff="diffs.server" />
      </template>
      <p v-else class="proposal__hint" data-testid="proposal-no-diff">
        This proposal carries no diff snapshot.
      </p>

      <div
        v-if="props.canDecide && isPending"
        class="proposal__decide"
        data-testid="proposal-decide"
      >
        <div v-if="needsTyped" class="proposal__live" data-testid="proposal-live-gate">
          <p class="proposal__live-title">Approving applies this to players</p>
          <label class="proposal__field">
            <span>Type <code>live</code> to approve</span>
            <input
              v-model="typed"
              class="proposal__input"
              type="text"
              aria-label="Type live to confirm"
              data-testid="proposal-live-confirm"
              placeholder="Type live to approve"
            />
          </label>
        </div>

        <label v-if="needsAccept && !rejecting" class="proposal__check">
          <input v-model="acceptBreaking" type="checkbox" data-testid="proposal-accept-breaking" />
          <span>
            Approve anyway: the data above needs fixing before the next version can be cut
          </span>
        </label>

        <label v-if="rejecting" class="proposal__field">
          <span>Reason for rejecting</span>
          <textarea
            v-model="reason"
            class="proposal__input proposal__reason"
            rows="3"
            aria-label="Reason for rejecting"
            data-testid="proposal-reason-input"
            placeholder="Why is this being rejected?"
          />
        </label>
        <p
          v-if="rejecting && reason.trim() === ''"
          class="proposal__hint proposal__hint--danger"
          data-testid="proposal-reason-hint"
        >
          A reason is required.
        </p>
      </div>

      <p
        v-if="props.actionError !== null"
        class="proposal__error"
        role="alert"
        data-testid="proposal-action-error"
      >
        {{ props.actionError }}
      </p>
    </template>

    <template #actions>
      <template v-if="props.proposal !== null && isPending">
        <template v-if="props.canDecide">
          <template v-if="!rejecting">
            <button
              type="button"
              class="proposal__btn proposal__btn--primary"
              :class="{ 'proposal__btn--danger': needsTyped || needsAccept }"
              :disabled="!canApprove"
              data-testid="proposal-approve"
              @click="emit('approve', needsAccept && acceptBreaking)"
            >
              Approve and apply
            </button>
            <button
              type="button"
              class="proposal__btn"
              :disabled="props.pending"
              data-testid="proposal-reject-open"
              @click="rejecting = true"
            >
              Reject...
            </button>
          </template>
          <template v-else>
            <button
              type="button"
              class="proposal__btn proposal__btn--primary"
              :disabled="!canReject"
              data-testid="proposal-reject-confirm"
              @click="emit('reject', reason.trim())"
            >
              Reject proposal
            </button>
            <button
              type="button"
              class="proposal__btn"
              :disabled="props.pending"
              data-testid="proposal-reject-back"
              @click="rejecting = false"
            >
              Back
            </button>
          </template>
        </template>
        <button
          v-if="props.canWithdraw"
          type="button"
          class="proposal__btn"
          :disabled="props.pending"
          data-testid="proposal-withdraw"
          @click="emit('withdraw')"
        >
          Withdraw
        </button>
      </template>
      <button
        type="button"
        class="proposal__btn"
        data-testid="proposal-close"
        @click="emit('close')"
      >
        Close
      </button>
    </template>
  </Dialog>
</template>

<style scoped>
.proposal__busy {
  align-items: center;
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
}

.proposal__meta {
  display: grid;
  gap: var(--ds-space-1) var(--ds-space-4);
  grid-template-columns: max-content 1fr;
  margin: 0 0 var(--ds-space-4);
}

.proposal__meta dt {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  text-transform: uppercase;
}

.proposal__meta dd {
  margin: 0;
}

.proposal__subheading {
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-4) 0 var(--ds-space-2);
}

.proposal__error {
  color: var(--ds-danger);
}

.proposal__warn {
  background: var(--ds-warn-soft);
  border: 1px solid var(--ds-warn);
  border-radius: var(--ds-radius-sm);
  padding: var(--ds-space-2) var(--ds-space-3);
}

.proposal__hint {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.proposal__hint--danger {
  color: var(--ds-danger);
}

.proposal__decide {
  margin-top: var(--ds-space-4);
}

.proposal__field {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-1);
  margin-top: var(--ds-space-3);
}

.proposal__input {
  background: var(--ds-surface);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text);
  font-family: inherit;
  font-size: var(--ds-font-size-sm);
  max-width: 20rem;
  padding: var(--ds-space-2);
}

.proposal__reason {
  max-width: none;
  min-height: 5rem;
  resize: vertical;
}

.proposal__live {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-md);
  color: var(--ds-danger);
  padding: var(--ds-space-3);
}

.proposal__live-title {
  font-weight: 600;
  margin: 0;
}

.proposal__breaking {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-md);
  margin-bottom: var(--ds-space-3);
  padding: var(--ds-space-3);
}

.proposal__findings {
  font-family: var(--ds-font-mono);
  font-size: var(--ds-font-size-xs);
  margin: var(--ds-space-2) 0 0;
  padding-left: var(--ds-space-4);
}

.proposal__check {
  align-items: flex-start;
  display: flex;
  gap: var(--ds-space-2);
  margin-top: var(--ds-space-3);
}

.proposal__btn {
  background: transparent;
  border: 1px solid var(--ds-accent);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-accent);
  cursor: pointer;
  font: inherit;
  font-size: var(--ds-font-size-sm);
  min-height: 2.25rem;
  padding: var(--ds-space-2) var(--ds-space-4);
}

.proposal__btn--primary {
  background: var(--ds-accent);
  color: var(--ds-accent-contrast);
}

.proposal__btn--danger {
  background: var(--ds-danger);
  border-color: var(--ds-danger);
  color: var(--ds-danger-contrast);
}

.proposal__btn:disabled {
  cursor: not-allowed;
  opacity: 0.5;
}
</style>
