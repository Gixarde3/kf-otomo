<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, ref, watch } from 'vue'

import {
  purchaseReasonProblem,
  refundPurchase,
  regrantPurchase,
  type PurchaseAction,
  type PurchaseActionResult,
  type StaffPurchase,
} from '@/api/economy'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { CopyableId, Dialog, FormField, StatusBadge, TextArea, TextInput } from '@/components/ui'
import { preapproveNextChange } from '@/shell/mutationGate'
import { useLiveConfirm } from '@/shell/liveConfirm'
import { useToast } from '@/composables/useToast'
import { formatTime } from '@/players/format'
import {
  actionVerb,
  amountsText,
  purchaseBadge,
  purchasePriceText,
  staffEventFor,
} from '@/players/purchases'

/**
 * Refund or regrant one store purchase by hand (`POST /api/admin/economy/purchases/{id}/refund`
 * or `.../regrant`, `live_ops`).
 *
 * Neither moves money at the store. A refund here takes back what the purchase granted, by
 * the purchase's refund policy: what the player still holds is taken, and what they spent is
 * a shortfall (flagged for review, or recorded as a debt). The store's own refund is made in
 * the store's console, and the dialog says so, because an operator answering "I was charged"
 * must not believe this sent the money back. A regrant pays a held, refunded or revoked
 * purchase again, and can be refused by the same ceilings as any grant.
 *
 * The reason is required: Economy writes it on the purchase's event row with the staff
 * account, and that row is the audit record. The button names the action, and on LIVE the
 * word `live` is typed, the same gate the grant and disband dialogs use. The result shows the
 * purchase as the server returned it, and says plainly when there was nothing to do
 * (`changed: false`): a second press, or another operator who got there first.
 *
 * This dialog is shown only to `live_ops`; the page decides that. It is presentation: the
 * gateway and Economy refuse a lower role on their own.
 */

const props = defineProps<{
  open: boolean
  action: PurchaseAction
  purchase: StaffPurchase | null
  /** The name and tag, for the title. */
  playerLabel: string
}>()

const emit = defineEmits<{ close: []; done: [result: PurchaseActionResult] }>()

const toast = useToast()

const reason = ref('')
const typed = ref('')
const attempted = ref(false)
const busy = ref(false)
const failure = ref<FailureMessage | null>(null)
const result = ref<PurchaseActionResult | null>(null)

// The word follows the environment the server reported (src/shell/liveConfirm.ts).
const { isLive, word: LIVE_WORD } = useLiveConfirm()
const liveReady = computed(() => !isLive.value || typed.value.trim() === LIVE_WORD.value)
const reasonProblem = computed(() => (attempted.value ? purchaseReasonProblem(reason.value) : null))
const verb = computed(() => actionVerb(props.action))

watch(
  () => props.open,
  (open) => {
    if (!open) return
    reason.value = ''
    typed.value = ''
    attempted.value = false
    busy.value = false
    failure.value = null
    result.value = null
  },
  { immediate: true },
)

async function submit(): Promise<void> {
  if (busy.value || result.value !== null || props.purchase === null) return
  attempted.value = true
  if (purchaseReasonProblem(reason.value) !== null || !liveReady.value) return

  busy.value = true
  failure.value = null
  try {
    if (isLive.value) preapproveNextChange()
    const run = props.action === 'refund' ? refundPurchase : regrantPurchase
    const done = await run(props.purchase.id, reason.value)
    result.value = done
    if (!done.changed) {
      toast.info(
        props.action === 'refund'
          ? 'That purchase was not granted, so there was nothing to take back.'
          : 'That purchase was already granted, so nothing new was paid.',
      )
    } else {
      toast.success(
        props.action === 'refund'
          ? `Reversed ${done.purchase.productId} for ${props.playerLabel}.`
          : `Regranted ${done.purchase.productId} to ${props.playerLabel}.`,
      )
    }
    emit('done', done)
  } catch (error) {
    // The dialog stays open with the reason intact. A retry is safe: the act is idempotent
    // on the purchase's state, and a second one answers `changed: false`.
    failure.value = describeFailure(error)
  } finally {
    busy.value = false
  }
}

function close(): void {
  if (!busy.value) emit('close')
}

const recorded = computed(() =>
  result.value === null ? null : staffEventFor(result.value.purchase, props.action),
)

const title = computed(() => {
  if (result.value !== null) {
    if (!result.value.changed) return 'Nothing to do'
    return props.action === 'refund' ? 'Purchase reversed' : 'Purchase regranted'
  }
  return `${verb.value} a purchase of ${props.playerLabel}`
})
</script>

<template>
  <Dialog
    :open="open"
    :title="title"
    :busy="busy"
    data-testid="purchase-action-dialog"
    @close="close"
  >
    <template v-if="result !== null">
      <p class="pact__lead" role="status" data-testid="purchase-action-result">
        <template v-if="!result.changed && action === 'refund'">
          This purchase was not granted, so there was nothing to take back.
        </template>
        <template v-else-if="!result.changed">
          This purchase was already granted, so nothing new was paid.
        </template>
        <template v-else-if="action === 'refund'">
          Reversed <strong>{{ result.purchase.productId }}</strong
          >. No money moved at the store.
        </template>
        <template v-else>
          Regranted <strong>{{ result.purchase.productId }}</strong> to {{ playerLabel }}.
        </template>
      </p>
      <dl class="pact__facts">
        <div>
          <dt>State now</dt>
          <dd>
            <StatusBadge
              :status="purchaseBadge(result.purchase.state).kind"
              small
              data-testid="purchase-action-state"
            >
              {{ purchaseBadge(result.purchase.state).label }}
            </StatusBadge>
          </dd>
        </div>
        <div v-if="action === 'regrant'">
          <dt>Paid</dt>
          <dd>
            {{
              amountsText(result.purchase.granted.currencies, result.purchase.granted.items) ||
              'Nothing'
            }}
          </dd>
        </div>
        <template v-if="action === 'refund' && result.purchase.reversal !== null">
          <div>
            <dt>Taken back</dt>
            <dd data-testid="purchase-action-taken">
              {{
                amountsText(result.purchase.reversal.taken, result.purchase.reversal.itemsTaken) ||
                'Nothing'
              }}
            </dd>
          </div>
          <div
            v-if="
              result.purchase.reversal.shortfall.length > 0 ||
              result.purchase.reversal.itemsShort.length > 0
            "
          >
            <dt>Could not be taken</dt>
            <dd data-testid="purchase-action-shortfall">
              {{
                amountsText(result.purchase.reversal.shortfall, result.purchase.reversal.itemsShort)
              }}
            </dd>
          </div>
          <div v-if="result.purchase.reversal.debt.length > 0">
            <dt>Owed as debt</dt>
            <dd data-testid="purchase-action-debt">
              {{ amountsText(result.purchase.reversal.debt) }}
            </dd>
          </div>
        </template>
      </dl>

      <section v-if="result.changed" class="pact__audit" data-testid="purchase-action-audit">
        <h3 class="pact__heading">Recorded</h3>
        <p class="pact__muted">
          Economy keeps the event this wrote on the purchase as its audit record.
        </p>
        <dl class="pact__facts">
          <div>
            <dt>Reason</dt>
            <dd data-testid="purchase-action-audit-reason">
              {{ recorded?.reason || reason.trim() }}
            </dd>
          </div>
          <div>
            <dt>By</dt>
            <dd data-testid="purchase-action-audit-actor">
              {{ recorded?.actor || 'recorded by Economy' }}
            </dd>
          </div>
          <div v-if="recorded !== null && recorded.createdAt !== ''">
            <dt>When</dt>
            <dd>{{ formatTime(recorded.createdAt) }}</dd>
          </div>
        </dl>
      </section>
    </template>

    <form v-else class="pact__form" novalidate @submit.prevent="submit">
      <p v-if="action === 'refund'" class="pact__lead" data-testid="purchase-action-lead">
        This takes back what the purchase granted, by its refund policy. What the player has spent
        cannot be taken and is flagged or recorded as a debt.
        <strong>It does not refund any money:</strong> make the store's refund in the store's own
        console.
      </p>
      <p v-else class="pact__lead" data-testid="purchase-action-lead">
        This pays what the purchase grants again. The same ceilings as any grant apply, and a
        refused grant pays nothing.
      </p>

      <dl v-if="purchase !== null" class="pact__facts" data-testid="purchase-action-review">
        <div>
          <dt>Player</dt>
          <dd>{{ playerLabel }}</dd>
        </div>
        <div>
          <dt>Product</dt>
          <dd class="pact__mono">{{ purchase.productId }}</dd>
        </div>
        <div>
          <dt>Store</dt>
          <dd>{{ purchase.store }}</dd>
        </div>
        <div>
          <dt>Transaction</dt>
          <dd><CopyableId :value="purchase.transactionId" label="transaction id" /></dd>
        </div>
        <div>
          <dt>Price</dt>
          <dd>{{ purchasePriceText(purchase) ?? 'Not reported by the store' }}</dd>
        </div>
        <div>
          <dt>State</dt>
          <dd>
            <StatusBadge :status="purchaseBadge(purchase.state).kind" small>
              {{ purchaseBadge(purchase.state).label }}
            </StatusBadge>
          </dd>
        </div>
        <div>
          <dt>{{ action === 'refund' ? 'Granted' : 'Grants' }}</dt>
          <dd>
            {{ amountsText(purchase.granted.currencies, purchase.granted.items) || 'Nothing' }}
          </dd>
        </div>
      </dl>

      <FormField
        v-slot="{ id, describedBy, invalid }"
        label="Reason"
        hint="Recorded on the purchase's event and in the log, with your account."
        :error="reasonProblem"
        required
      >
        <TextArea
          :id="id"
          v-model="reason"
          rows="3"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="purchase-action-reason"
        />
      </FormField>

      <div v-if="isLive" class="pact__live" data-testid="purchase-action-live-gate">
        <p class="pact__live-title">This changes what a player holds</p>
        <FormField v-slot="{ id }" :label="`Type ${LIVE_WORD} to confirm`">
          <TextInput
            :id="id"
            v-model="typed"
            autocomplete="off"
            :placeholder="`Type ${LIVE_WORD} to ${action}`"
            data-testid="purchase-action-live-confirm"
          />
        </FormField>
      </div>

      <div
        v-if="failure !== null"
        class="pact__failure"
        role="alert"
        data-testid="purchase-action-failure"
      >
        <p class="pact__failure-title">{{ failure.summary }}</p>
        <p v-if="failure.detail !== '' && failure.forbidden !== true">{{ failure.detail }}</p>
        <p v-if="failure.reference" class="pact__muted">Request {{ failure.reference }}</p>
        <p class="pact__muted">Nothing was changed unless a success is shown. Retrying is safe.</p>
      </div>
    </form>

    <template #actions>
      <IonButton v-if="result !== null" data-testid="purchase-action-done" @click="close">
        Done
      </IonButton>
      <template v-else>
        <IonButton fill="clear" color="medium" :disabled="busy" @click="close">Cancel</IonButton>
        <IonButton
          :color="action === 'refund' || isLive ? 'danger' : 'primary'"
          :disabled="busy || !liveReady || purchase === null"
          data-testid="purchase-action-submit"
          @click="submit"
        >
          {{ busy ? `${verb === 'Refund' ? 'Refunding' : 'Regranting'}...` : `${verb} purchase` }}
        </IonButton>
      </template>
    </template>
  </Dialog>
</template>

<style scoped>
.pact__form {
  display: grid;
  gap: var(--ds-space-3);
}

.pact__lead {
  margin: 0;
}

.pact__heading {
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-3) 0 var(--ds-space-1);
}

.pact__mono {
  font-family: var(--ds-font-mono);
}

.pact__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.pact__facts {
  display: grid;
  gap: var(--ds-space-2);
  margin: var(--ds-space-2) 0;
}

.pact__facts div {
  display: grid;
  gap: var(--ds-space-1);
  grid-template-columns: 8rem minmax(0, 1fr);
}

.pact__facts dt {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.pact__facts dd {
  margin: 0;
  overflow-wrap: anywhere;
}

.pact__audit {
  border-top: 1px solid var(--ds-border);
  margin-top: var(--ds-space-3);
  padding-top: var(--ds-space-2);
}

.pact__live {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-md);
  padding: var(--ds-space-3);
}

.pact__live-title {
  color: var(--ds-danger);
  font-weight: 600;
  margin: 0 0 var(--ds-space-2);
}

.pact__failure {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-md);
  padding: var(--ds-space-3);
}

.pact__failure p {
  margin: 0 0 var(--ds-space-1);
}

.pact__failure-title {
  font-weight: 600;
}
</style>
