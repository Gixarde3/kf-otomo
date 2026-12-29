<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, ref, watch } from 'vue'

import {
  grantProblems,
  grantReward,
  newIdempotencyKey,
  type Balance,
  type GrantProblems,
  type GrantResult,
} from '@/api/economy'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { CopyableId, Dialog, FormField, TextArea, TextInput } from '@/components/ui'
import { preapproveNextChange } from '@/shell/mutationGate'
import { useLiveConfirm } from '@/shell/liveConfirm'
import { useToast } from '@/composables/useToast'
import { formatAmount, formatDelta } from '@/players/format'

/**
 * Grant a reward class to a player by hand (`POST /api/admin/economy/grants`, `live_ops`).
 *
 * What it will not do is as deliberate as what it does. There is no amount field: the
 * body names a configured reward class and Economy decides what it pays, so a grant
 * cannot be larger than the configuration allows and an `amount` would be refused as an
 * unknown field. The reason is required, because a hand-made grant is the one way value
 * enters the economy with no game fact behind it. There is no revoke here either: Economy
 * has no route that takes value back, so this dialog does not pretend to.
 *
 * Three states, in order. The form collects the class, the reason and an optional
 * reference. The review restates exactly what is about to happen, to whom, with the wallet
 * as it stands, and is where the confirmation lives: a button that names the action, and on
 * LIVE the word `live` typed. The result shows the wallet before and after, both as the
 * server reported them (nothing is added up in the browser), and the ledger entry the grant
 * wrote, because for a staff grant that entry is the audit record: it carries the reason
 * and `staff:<account>` as its reference, taken from the verified token.
 *
 * The idempotency key is made when the dialog opens and kept for every retry of that
 * attempt: a double click, or a second press after a reply was lost, is one grant that
 * Economy answers twice (`replayed`). Reopening the dialog starts a new attempt.
 *
 * This dialog is shown only to `live_ops`; the page decides that. It is presentation:
 * the gateway and Economy refuse a lower role on their own.
 */

const props = defineProps<{
  open: boolean
  playerId: string
  /** The name and tag, for the title and the success line. */
  playerLabel: string
  /** Suggestions for the class field. Free text is accepted whatever this holds. */
  classes: readonly string[]
  /** The wallet as the page last read it: the "before" of a grant. Null if it is not loaded. */
  balances?: readonly Balance[] | null
}>()

const emit = defineEmits<{ close: []; granted: [result: GrantResult]; ledger: [] }>()

const toast = useToast()

type Step = 'form' | 'review'

const step = ref<Step>('form')
const rewardClass = ref('')
const reason = ref('')
const ref_ = ref('')
const typed = ref('')
const attempted = ref(false)
const busy = ref(false)
const failure = ref<FailureMessage | null>(null)
const result = ref<GrantResult | null>(null)
const key = ref('')
/** The wallet at the moment of the grant: the page refreshes its own the moment it lands. */
const before = ref<Balance[] | null>(null)

// The word follows the environment the server reported (src/shell/liveConfirm.ts).
const { isLive, word: LIVE_WORD } = useLiveConfirm()

const problems = computed<GrantProblems>(() =>
  attempted.value ? grantProblems({ class: rewardClass.value, reason: reason.value }) : {},
)
const liveReady = computed(() => !isLive.value || typed.value.trim() === LIVE_WORD.value)
const actionLabel = computed(() => {
  const name = rewardClass.value.trim()
  return name === '' ? 'Grant reward' : `Grant ${name}`
})

watch(
  () => props.open,
  (open) => {
    if (!open) return
    step.value = 'form'
    rewardClass.value = ''
    reason.value = ''
    ref_.value = ''
    typed.value = ''
    attempted.value = false
    busy.value = false
    failure.value = null
    result.value = null
    before.value = null
    key.value = newIdempotencyKey()
  },
  { immediate: true },
)

/** Form to review: the fields are checked here, so the review only ever shows a valid grant. */
function review(): void {
  attempted.value = true
  const found = grantProblems({ class: rewardClass.value, reason: reason.value })
  if (found.class !== undefined || found.reason !== undefined) return
  failure.value = null
  step.value = 'review'
}

function back(): void {
  if (busy.value) return
  failure.value = null
  typed.value = ''
  step.value = 'form'
}

async function submit(): Promise<void> {
  if (busy.value || result.value !== null) return
  attempted.value = true
  const found = grantProblems({ class: rewardClass.value, reason: reason.value })
  if (found.class !== undefined || found.reason !== undefined || !liveReady.value) return

  busy.value = true
  failure.value = null
  // Taken now, before the reply: the page reloads its wallet as soon as the grant lands.
  before.value =
    props.balances === null || props.balances === undefined
      ? null
      : props.balances.map((b) => ({ ...b }))
  try {
    if (isLive.value) preapproveNextChange()
    const granted = await grantReward({
      playerId: props.playerId,
      class: rewardClass.value,
      reason: reason.value,
      idempotencyKey: key.value,
      ref: ref_.value,
    })
    result.value = granted
    toast.success(
      granted.replayed
        ? `That grant had already been made; nothing new was paid to ${props.playerLabel}.`
        : `Granted ${granted.class} to ${props.playerLabel}.`,
    )
    emit('granted', granted)
  } catch (error) {
    // The dialog stays open with the fields intact, and the key is kept: a retry of a
    // grant whose reply was lost must not become a second grant.
    failure.value = describeFailure(error)
  } finally {
    busy.value = false
  }
}

function close(): void {
  if (!busy.value) emit('close')
}

/** The wallet's currencies, before and after, in the order the server answered, then any it dropped. */
interface WalletRow {
  currency: string
  before: number | null
  after: number | null
}

const walletRows = computed<WalletRow[]>(() => {
  const granted = result.value
  if (granted === null) return []
  const priorBy = new Map((before.value ?? []).map((b) => [b.currency, b.balance]))
  const rows: WalletRow[] = granted.balances.map((b) => ({
    currency: b.currency,
    before: before.value === null ? null : (priorBy.get(b.currency) ?? 0),
    after: b.balance,
  }))
  return rows
})

/** The ledger entries that landed in the player's own accounts: what the audit record names. */
const recorded = computed(() =>
  (result.value?.entries ?? []).filter((e) => e.ownerKind === 'player'),
)
const recordedReason = computed(() => recorded.value[0]?.reason ?? reason.value)
const recordedRef = computed(() => recorded.value[0]?.ref ?? '')

const title = computed(() => {
  if (result.value !== null) return 'Grant complete'
  return step.value === 'review'
    ? `Confirm the grant to ${props.playerLabel}`
    : `Grant a reward to ${props.playerLabel}`
})
</script>

<template>
  <Dialog :open="open" :title="title" :busy="busy" data-testid="grant-dialog" @close="close">
    <template v-if="result !== null">
      <p class="grant__lead" role="status" data-testid="grant-result">
        <template v-if="result.replayed">
          This grant had already been made, so nothing new was paid. This is the original answer.
        </template>
        <template v-else>
          Granted <strong>{{ result.class }}</strong> to {{ playerLabel }}.
        </template>
      </p>

      <h3 class="grant__heading">Wallet, before and after</h3>
      <table v-if="walletRows.length > 0" class="grant__table" data-testid="grant-balances">
        <thead>
          <tr>
            <th scope="col">Currency</th>
            <th scope="col" class="grant__num">Before</th>
            <th scope="col" class="grant__num">After</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in walletRows" :key="row.currency">
            <th scope="row" class="grant__currency">{{ row.currency }}</th>
            <td class="grant__num" data-testid="grant-before">
              {{ row.before === null ? 'not loaded' : formatAmount(row.before) }}
            </td>
            <td class="grant__num" data-testid="grant-after">{{ formatAmount(row.after ?? 0) }}</td>
          </tr>
        </tbody>
      </table>
      <p v-else class="grant__muted" data-testid="grant-balances">No currency changed.</p>

      <template v-if="result.entries.length > 0">
        <h3 class="grant__heading">Paid in</h3>
        <ul class="grant__list">
          <li v-for="entry in recorded" :key="entry.id">
            <span class="grant__currency">{{ entry.currency }}</span>
            <span class="grant__number">{{ formatDelta(entry.delta) }}</span>
          </li>
        </ul>
      </template>
      <template v-if="result.items.length > 0">
        <h3 class="grant__heading">Items</h3>
        <ul class="grant__list">
          <li v-for="move in result.items" :key="move.item">
            <span class="grant__currency">{{ move.item }}</span>
            <span class="grant__number"
              >+{{ formatAmount(move.qty) }} (holds {{ formatAmount(move.total) }})</span
            >
          </li>
        </ul>
      </template>
      <template v-if="result.duplicates.length > 0">
        <h3 class="grant__heading">Already owned, not granted again</h3>
        <ul class="grant__list">
          <li v-for="move in result.duplicates" :key="move.item">
            <span class="grant__currency">{{ move.item }}</span>
            <span class="grant__number">{{ formatAmount(move.qty) }}</span>
          </li>
        </ul>
      </template>

      <section class="grant__audit" data-testid="grant-audit">
        <h3 class="grant__heading">Recorded</h3>
        <p class="grant__muted">
          Economy keeps the ledger entry this grant wrote as its audit record.
        </p>
        <dl class="grant__facts">
          <div>
            <dt>Reason</dt>
            <dd data-testid="grant-audit-reason">{{ recordedReason }}</dd>
          </div>
          <div>
            <dt>Granted by</dt>
            <dd data-testid="grant-audit-ref">{{ recordedRef || 'recorded by Economy' }}</dd>
          </div>
          <div>
            <dt>Request key</dt>
            <dd><CopyableId :value="result.key || key" label="idempotency key" /></dd>
          </div>
        </dl>
        <IonButton
          fill="outline"
          size="small"
          data-testid="grant-view-ledger"
          @click="emit('ledger')"
        >
          See it in the ledger
        </IonButton>
      </section>
    </template>

    <template v-else-if="step === 'review'">
      <p class="grant__lead">
        Check this before it is made. A grant pays real value and cannot be taken back from here.
      </p>
      <dl class="grant__facts" data-testid="grant-review">
        <div>
          <dt>Player</dt>
          <dd>{{ playerLabel }}</dd>
        </div>
        <div>
          <dt>Reward class</dt>
          <dd class="grant__currency">{{ rewardClass.trim() }}</dd>
        </div>
        <div>
          <dt>Reason</dt>
          <dd>{{ reason.trim() }}</dd>
        </div>
        <div v-if="ref_.trim() !== ''">
          <dt>Reference</dt>
          <dd>{{ ref_.trim() }}</dd>
        </div>
      </dl>
      <p class="grant__muted">
        The class pays what the configuration says: you do not set an amount.
      </p>

      <div v-if="balances && balances.length > 0" data-testid="grant-review-wallet">
        <h3 class="grant__heading">Wallet now</h3>
        <ul class="grant__list">
          <li v-for="balance in balances" :key="balance.currency">
            <span class="grant__currency">{{ balance.currency }}</span>
            <span class="grant__number">{{ formatAmount(balance.balance) }}</span>
          </li>
        </ul>
      </div>

      <div v-if="isLive" class="grant__live" data-testid="grant-live-gate">
        <p class="grant__live-title">This changes what players hold</p>
        <FormField v-slot="{ id }" :label="`Type ${LIVE_WORD} to confirm`">
          <TextInput
            :id="id"
            v-model="typed"
            autocomplete="off"
            :placeholder="`Type ${LIVE_WORD} to grant to players`"
            data-testid="grant-live-confirm"
          />
        </FormField>
      </div>

      <div v-if="failure !== null" class="grant__failure" role="alert" data-testid="grant-failure">
        <p class="grant__failure-title">{{ failure.summary }}</p>
        <p v-if="failure.detail !== '' && failure.forbidden !== true">{{ failure.detail }}</p>
        <p v-if="failure.reference" class="grant__muted">Request {{ failure.reference }}</p>
        <p class="grant__muted">Nothing was changed unless a success is shown. Retrying is safe.</p>
      </div>
    </template>

    <form v-else class="grant__form" novalidate @submit.prevent="review">
      <p class="grant__lead">
        A reward class pays what the configuration says. You never set an amount.
      </p>

      <FormField
        v-slot="{ id, describedBy, invalid }"
        label="Reward class"
        hint="A class from economy.rules. Suggestions come from its draft; the server accepts only a configured class."
        :error="problems.class ?? null"
        required
      >
        <TextInput
          :id="id"
          v-model="rewardClass"
          list="grant-classes"
          autocomplete="off"
          spellcheck="false"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="grant-class"
        />
        <datalist id="grant-classes">
          <option v-for="name in classes" :key="name" :value="name" />
        </datalist>
      </FormField>

      <FormField
        v-slot="{ id, describedBy, invalid }"
        label="Reason"
        hint="Recorded on the ledger entry and in the log."
        :error="problems.reason ?? null"
        required
      >
        <TextArea
          :id="id"
          v-model="reason"
          rows="3"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="grant-reason"
        />
      </FormField>

      <FormField
        v-slot="{ id, describedBy }"
        label="Reference (optional)"
        hint="For example a ticket number. Your account is always recorded."
      >
        <TextInput
          :id="id"
          v-model="ref_"
          maxlength="64"
          :aria-describedby="describedBy"
          data-testid="grant-ref"
        />
      </FormField>

      <p class="grant__key">
        Idempotency key <CopyableId :value="key" label="idempotency key" />
        <span class="grant__muted"> A retry reuses it, so it cannot pay twice. </span>
      </p>
    </form>

    <template #actions>
      <template v-if="result !== null">
        <IonButton data-testid="grant-done" @click="close">Done</IonButton>
      </template>
      <template v-else-if="step === 'review'">
        <IonButton
          fill="clear"
          color="medium"
          :disabled="busy"
          data-testid="grant-back"
          @click="back"
        >
          Back
        </IonButton>
        <IonButton
          :color="isLive ? 'danger' : 'primary'"
          :disabled="busy || !liveReady"
          data-testid="grant-submit"
          @click="submit"
        >
          {{ busy ? 'Granting...' : actionLabel }}
        </IonButton>
      </template>
      <template v-else>
        <IonButton fill="clear" color="medium" :disabled="busy" @click="close">Cancel</IonButton>
        <IonButton data-testid="grant-review-open" @click="review">Review</IonButton>
      </template>
    </template>
  </Dialog>
</template>

<style scoped>
.grant__form {
  display: grid;
  gap: var(--ds-space-3);
}

.grant__lead {
  color: var(--ds-text-muted);
  margin: 0;
}

.grant__heading {
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-3) 0 var(--ds-space-1);
}

.grant__list {
  list-style: none;
  margin: 0;
  padding: 0;
}

.grant__list li {
  display: flex;
  gap: var(--ds-space-3);
  justify-content: space-between;
  padding: var(--ds-space-1) 0;
}

.grant__table {
  border-collapse: collapse;
  width: 100%;
}

.grant__table th,
.grant__table td {
  border-top: 1px solid var(--ds-border);
  padding: var(--ds-space-1) var(--ds-space-2);
  text-align: left;
}

.grant__table thead th {
  border-top: 0;
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  font-weight: 600;
}

.grant__table .grant__num {
  font-variant-numeric: tabular-nums;
  text-align: right;
}

.grant__currency {
  font-family: var(--ds-font-mono);
}

.grant__number {
  font-variant-numeric: tabular-nums;
}

.grant__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.grant__facts {
  display: grid;
  gap: var(--ds-space-2);
  margin: var(--ds-space-2) 0;
}

.grant__facts div {
  display: grid;
  gap: var(--ds-space-1);
  grid-template-columns: 8rem minmax(0, 1fr);
}

.grant__facts dt {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.grant__facts dd {
  margin: 0;
  overflow-wrap: anywhere;
}

.grant__audit {
  border-top: 1px solid var(--ds-border);
  margin-top: var(--ds-space-3);
  padding-top: var(--ds-space-2);
}

.grant__key {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  margin: 0;
}

.grant__live {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-md);
  margin-top: var(--ds-space-3);
  padding: var(--ds-space-3);
}

.grant__live-title {
  color: var(--ds-danger);
  font-weight: 600;
  margin: 0 0 var(--ds-space-2);
}

.grant__failure {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-md);
  margin-top: var(--ds-space-3);
  padding: var(--ds-space-3);
}

.grant__failure p {
  margin: 0 0 var(--ds-space-1);
}

.grant__failure-title {
  font-weight: 600;
}
</style>
