<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, onMounted, ref, watch } from 'vue'
import { RouterLink } from 'vue-router'

import { listDataRequests, stateKind, type RequestKind } from '@/api/dataRequests'
import { hasRoleAtLeast } from '@/auth/roles'
import { DataTable, Panel, StatusBadge, ViewState } from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'
import DataRequestDialog from '@/players/DataRequestDialog.vue'
import { formatTime } from '@/players/format'
import { useLoader } from '@/players/useLoader'
import { useSessionStore } from '@/stores/session'

/**
 * The player's export and erasure requests, on the player page (design/41). Reading them is a
 * viewer act; asking for one is admin, and below that the buttons are shown disabled with the
 * reason beside them, as the disband and grant controls are. A player's own requests (made in
 * the game) are listed here too, an erasure with the end of its cool-down.
 */

const props = defineProps<{ playerId: string; label: string }>()

const session = useSessionStore()
const canAsk = computed(() => hasRoleAtLeast(session.roles, 'admin'))

const requests = useLoader((signal) =>
  listDataRequests({ playerId: props.playerId, limit: 20 }, signal),
)
const dialogKind = ref<RequestKind | null>(null)

onMounted(() => void requests.load())
watch(
  () => props.playerId,
  () => void requests.load(),
)

const columns: DataTableColumn[] = [
  { key: 'kind', label: 'Kind' },
  { key: 'state', label: 'State' },
  { key: 'origin', label: 'Asked by' },
  { key: 'createdAt', label: 'Asked' },
  { key: 'notBefore', label: 'Due' },
]
</script>

<template>
  <Panel title="Player data" data-testid="player-data-panel">
    <template #actions>
      <IonButton
        size="small"
        fill="outline"
        :disabled="!canAsk"
        data-testid="export-open"
        @click="dialogKind = 'export'"
      >
        Export data
      </IonButton>
      <IonButton
        size="small"
        fill="outline"
        color="danger"
        :disabled="!canAsk"
        data-testid="erase-open"
        @click="dialogKind = 'erase'"
      >
        Erase player
      </IonButton>
    </template>
    <p v-if="!canAsk" class="pdata__muted" data-testid="data-role-note">
      Exporting or erasing a player needs the admin role.
    </p>
    <ViewState
      :loading="requests.loading.value"
      :failure="requests.failure.value"
      :empty="requests.data.value !== null && requests.data.value.items.length === 0"
      loading-label="Loading the player's data requests..."
      empty-title="No requests"
      empty-detail="Nobody has asked for this player's data to be exported or erased."
      @retry="requests.load"
    >
      <DataTable :columns="columns" :rows="requests.data.value?.items ?? []" row-key="id">
        <template #cell-kind="{ row }">
          <RouterLink :to="`/players/data-requests/${encodeURIComponent(row.id)}`">{{
            row.kind
          }}</RouterLink>
        </template>
        <template #cell-state="{ row }">
          <StatusBadge :status="stateKind(row.state)" small>{{ row.state }}</StatusBadge>
        </template>
        <template #cell-origin="{ row }">
          {{ row.origin === 'staff' ? row.requestedByName || 'staff' : 'the player' }}
        </template>
        <template #cell-createdAt="{ row }">{{ formatTime(row.createdAt) }}</template>
        <template #cell-notBefore="{ row }">{{ formatTime(row.notBefore) }}</template>
      </DataTable>
    </ViewState>
    <DataRequestDialog
      v-if="dialogKind !== null"
      :open="dialogKind !== null"
      :kind="dialogKind"
      :player-id="playerId"
      :label="label"
      @close="dialogKind = null"
      @requested="requests.load"
    />
  </Panel>
</template>

<style scoped>
.pdata__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-2);
}
</style>
