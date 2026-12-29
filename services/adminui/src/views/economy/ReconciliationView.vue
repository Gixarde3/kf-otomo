<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'

import { getReconciliation, type Imbalance, type Reconciliation } from '@/api/economy'
import { describeFailure, type FailureMessage } from '@/api/messages'
import {
  Breadcrumbs,
  CopyableId,
  DataTable,
  PageHeader,
  Panel,
  StatusBadge,
  ViewState,
} from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'
import { formatAmount, formatDelta } from '@/players/format'

/**
 * Economy's reconciliation report: the accounts whose cached balance no longer equals
 * the sum of their journal entries (`GET /api/admin/economy/reconciliation`, viewer).
 *
 * It repairs nothing, and neither does this page: which of the two numbers is true is a
 * decision for an operator with both in front of them, so both are shown, with the gap.
 *
 * Each row names a LEDGER ACCOUNT and, for a player's account, the owning `player_id`,
 * which links to that player's page. A system account (faucet, sink, escrow) has no
 * owner: its `player_id` is null and the row says so instead of linking.
 */

const report = ref<Reconciliation | null>(null)
const loading = ref(true)
const failure = ref<FailureMessage | null>(null)
const updatedAt = ref<number | null>(null)

const columns: DataTableColumn[] = [
  { key: 'accountId', label: 'Ledger account' },
  { key: 'player', label: 'Player' },
  { key: 'ownerKind', label: 'Owner kind' },
  { key: 'currency', label: 'Currency', mono: true },
  { key: 'cached', label: 'Cached balance', align: 'end' },
  { key: 'entries', label: 'Sum of entries', align: 'end' },
  { key: 'gap', label: 'Gap', align: 'end' },
  { key: 'reason', label: 'Why' },
]

const rows = computed(() => report.value?.imbalances ?? [])

async function load(): Promise<void> {
  loading.value = true
  failure.value = null
  try {
    report.value = await getReconciliation()
    updatedAt.value = Date.now()
  } catch (error) {
    report.value = null
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
}

function gap(row: Imbalance): number {
  return row.cached - row.entries
}

onMounted(load)
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <IonMenuButton slot="start" />
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page" data-testid="reconciliation-page">
        <PageHeader
          title="Reconciliation"
          subtitle="Accounts whose cached balance disagrees with the money journal."
          :updated-at="updatedAt"
        >
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <IonButton fill="clear" :disabled="loading" @click="load">Run again</IonButton>
          </template>
        </PageHeader>

        <ViewState
          :loading="loading"
          :failure="failure"
          loading-label="Checking every account against its journal..."
          @retry="load"
        >
          <Panel v-if="report !== null && rows.length === 0" data-testid="reconciliation-healthy">
            <div class="recon__healthy">
              <StatusBadge status="ok">Healthy</StatusBadge>
              <h2 class="recon__title">Every account matches its journal</h2>
              <p class="recon__detail">
                Every cached balance equals the sum of its entries. Nothing needs a decision.
              </p>
            </div>
          </Panel>

          <template v-else-if="report !== null">
            <p class="recon__summary" role="status" data-testid="reconciliation-count">
              <StatusBadge status="danger">
                {{ rows.length }}
                {{ rows.length === 1 ? 'account disagrees' : 'accounts disagree' }}
              </StatusBadge>
              Nothing has been changed. Decide with both numbers in front of you which is true.
            </p>
            <DataTable :columns="columns" :rows="rows" row-key="accountId">
              <template #cell-accountId="{ row }">
                <CopyableId :value="row.accountId" label="ledger account id" />
              </template>
              <template #cell-player="{ row }">
                <RouterLink
                  v-if="row.playerId !== null"
                  :to="`/players/${encodeURIComponent(row.playerId)}`"
                  data-testid="reconciliation-player-link"
                >
                  {{ row.playerId }}
                </RouterLink>
                <span v-else class="recon__detail">System account</span>
              </template>
              <template #cell-cached="{ row }">{{ formatAmount(row.cached) }}</template>
              <template #cell-entries="{ row }">{{ formatAmount(row.entries) }}</template>
              <template #cell-gap="{ row }">
                <strong class="recon__gap">{{ formatDelta(gap(row)) }}</strong>
              </template>
            </DataTable>
          </template>
        </ViewState>
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.recon__healthy {
  display: grid;
  gap: var(--ds-space-2);
  justify-items: start;
}

.recon__title {
  font-size: var(--ds-font-size-lg);
  margin: 0;
}

.recon__detail {
  color: var(--ds-text-muted);
  margin: 0;
}

.recon__summary {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3);
  margin: 0 0 var(--ds-space-3);
}

.recon__gap {
  color: var(--ds-danger);
  font-variant-numeric: tabular-nums;
}
</style>
