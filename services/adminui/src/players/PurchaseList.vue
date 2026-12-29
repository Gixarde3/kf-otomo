<script setup lang="ts">
import { IonButton } from '@ionic/vue'

import type { PurchaseAction, StaffPurchase } from '@/api/economy'
import { CopyableId, StatusBadge } from '@/components/ui'
import { formatAmount, formatTime } from '@/players/format'
import {
  amountsText,
  canRefund,
  canRegrant,
  eventLabel,
  heldReasonLabel,
  purchaseBadge,
  purchasePriceText,
} from '@/players/purchases'

/**
 * A player's store purchases, as the service reports them, each with its audit trail.
 * Presentational: the page owns loading, failure and the dialog. The Refund and Regrant
 * buttons are drawn only when `canAct` is set (the page sets it for `live_ops` and up), and
 * only where the state allows the act; the row emits which one was asked for.
 */
withDefaults(defineProps<{ rows: StaffPurchase[]; canAct?: boolean }>(), { canAct: false })

const emit = defineEmits<{ act: [action: PurchaseAction, purchase: StaffPurchase] }>()
</script>

<template>
  <ul class="pur" data-testid="purchase-list">
    <li
      v-for="row in rows"
      :key="row.id"
      class="pur__row"
      data-testid="purchase-row"
      :data-state="row.state"
    >
      <div class="pur__head">
        <strong class="pur__product" data-testid="purchase-product">{{ row.productId }}</strong>
        <span v-if="row.quantity !== 1" class="pur__muted">x{{ formatAmount(row.quantity) }}</span>
        <StatusBadge :status="purchaseBadge(row.state).kind" small data-testid="purchase-state">
          {{ purchaseBadge(row.state).label }}
        </StatusBadge>
        <StatusBadge v-if="row.review" status="warn" small data-testid="purchase-review">
          Needs review
        </StatusBadge>
        <span v-if="row.environment !== '' && row.environment !== 'production'" class="pur__muted">
          {{ row.environment }}
        </span>
        <span class="pur__muted">
          <time :datetime="row.purchasedAt">{{ formatTime(row.purchasedAt) }}</time>
        </span>
        <span v-if="canAct" class="pur__actions">
          <IonButton
            v-if="canRefund(row)"
            color="danger"
            fill="outline"
            size="small"
            data-testid="purchase-refund"
            @click="emit('act', 'refund', row)"
          >
            Refund
          </IonButton>
          <IonButton
            v-if="canRegrant(row)"
            fill="outline"
            size="small"
            data-testid="purchase-regrant"
            @click="emit('act', 'regrant', row)"
          >
            Regrant
          </IonButton>
        </span>
      </div>

      <dl class="pur__facts">
        <dt>Store</dt>
        <dd data-testid="purchase-store">
          {{ row.store }}
          <span v-if="row.storeProductId !== ''" class="pur__muted">
            product <code>{{ row.storeProductId }}</code>
          </span>
        </dd>
        <dt>Transaction</dt>
        <dd data-testid="purchase-transaction">
          <CopyableId :value="row.transactionId" label="transaction id" />
          <span
            v-if="row.originalId !== '' && row.originalId !== row.transactionId"
            class="pur__muted"
          >
            original <code>{{ row.originalId }}</code>
          </span>
        </dd>
        <dt>Price</dt>
        <dd data-testid="purchase-price">
          <template v-if="purchasePriceText(row) !== null">{{ purchasePriceText(row) }}</template>
          <span v-else class="pur__muted">Not reported by the store</span>
          <span class="pur__muted"> · value {{ formatAmount(row.value) }}</span>
        </dd>
        <template v-if="row.state === 'held' && row.heldReason !== ''">
          <dt>Held</dt>
          <dd data-testid="purchase-held">
            {{ heldReasonLabel(row.heldReason) }}
            <code class="pur__muted">{{ row.heldReason }}</code>
          </dd>
        </template>
        <dt>Granted</dt>
        <dd data-testid="purchase-granted">
          <template v-if="amountsText(row.granted.currencies, row.granted.items) !== ''">
            {{ amountsText(row.granted.currencies, row.granted.items) }}
          </template>
          <span v-else class="pur__muted">Nothing</span>
        </dd>
        <template v-if="row.reversal !== null">
          <dt>Reversed</dt>
          <dd data-testid="purchase-reversal">
            <span class="pur__muted">
              policy <code>{{ row.reversal.policy }}</code>
              <template v-if="row.reversal.at !== ''">
                · <time :datetime="row.reversal.at">{{ formatTime(row.reversal.at) }}</time>
              </template>
            </span>
            <ul class="pur__reversal">
              <li data-testid="purchase-taken">
                <span class="pur__muted">Taken back</span>
                {{ amountsText(row.reversal.taken, row.reversal.itemsTaken) || 'Nothing' }}
              </li>
              <li
                v-if="row.reversal.shortfall.length > 0 || row.reversal.itemsShort.length > 0"
                class="pur__short"
                data-testid="purchase-shortfall"
              >
                <span class="pur__muted">Could not be taken</span>
                {{ amountsText(row.reversal.shortfall, row.reversal.itemsShort) }}
              </li>
              <li v-if="row.reversal.debt.length > 0" data-testid="purchase-debt">
                <span class="pur__muted">Owed as debt</span>
                {{ amountsText(row.reversal.debt) }}
              </li>
            </ul>
          </dd>
        </template>
        <dt>Events</dt>
        <dd data-testid="purchase-events">
          <span v-if="row.events.length === 0" class="pur__muted">None recorded</span>
          <ol v-else class="pur__events">
            <li v-for="event in row.events" :key="event.id" data-testid="purchase-event">
              <time class="pur__muted" :datetime="event.createdAt">{{
                formatTime(event.createdAt)
              }}</time>
              <strong>{{ eventLabel(event.kind) }}</strong>
              <code class="pur__muted">{{ event.actor }}</code>
              <span v-if="event.reason !== ''" data-testid="purchase-event-reason">{{
                event.reason
              }}</span>
            </li>
          </ol>
        </dd>
      </dl>
    </li>
  </ul>
</template>

<style scoped>
.pur,
.pur__reversal,
.pur__events {
  list-style: none;
  margin: 0;
  padding: 0;
}

.pur__row {
  border-top: 1px solid var(--ds-border);
  padding: var(--ds-space-3) 0;
}

.pur__row:first-child {
  border-top: 0;
  padding-top: 0;
}

.pur__head {
  align-items: baseline;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3);
}

.pur__product {
  font-family: var(--ds-font-mono);
}

.pur__actions {
  display: inline-flex;
  gap: var(--ds-space-2);
  margin-left: auto;
}

.pur__facts {
  display: grid;
  gap: var(--ds-space-1) var(--ds-space-5);
  grid-template-columns: 7rem 1fr;
  margin: var(--ds-space-2) 0 0;
}

.pur__facts dt {
  color: var(--ds-text-muted);
}

.pur__facts dd {
  margin: 0;
  overflow-wrap: anywhere;
}

.pur__reversal li,
.pur__events li {
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  padding: var(--ds-space-1) 0 0;
}

.pur__short {
  color: var(--ds-danger);
}

.pur__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}
</style>
