<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, ref } from 'vue'

import {
  DataTable,
  EmptyState,
  FormField,
  Panel,
  SelectInput,
  StatusBadge,
  TextInput,
} from '@/components/ui'
import type { DataTableColumn, StatusKind } from '@/components/ui'

/**
 * A players list with filters: a table, status badges, and the empty result of a
 * search that matched nothing. Sample only; the players are made up.
 *
 * What to look at: the filters narrow the table live, a search with no match shows
 * the empty state with a way back, and a table too wide for the window scrolls
 * inside its own box rather than moving the page (narrow the window to try it).
 */

type PlayerStatus = 'online' | 'offline' | 'banned'

interface Player {
  id: string
  name: string
  status: PlayerStatus
  region: string
  level: number
  lastSeen: string
}

const PLAYERS: Player[] = [
  {
    id: 'p_1001',
    name: 'Mika',
    status: 'online',
    region: 'ap-southeast',
    level: 42,
    lastSeen: 'now',
  },
  {
    id: 'p_1002',
    name: 'Ren',
    status: 'offline',
    region: 'ap-northeast',
    level: 7,
    lastSeen: '2 days ago',
  },
  { id: 'p_1003', name: 'Sol', status: 'online', region: 'eu-west', level: 63, lastSeen: 'now' },
  {
    id: 'p_1004',
    name: 'Kade',
    status: 'banned',
    region: 'us-east',
    level: 18,
    lastSeen: '3 weeks ago',
  },
  {
    id: 'p_1005',
    name: 'Imogen',
    status: 'offline',
    region: 'eu-west',
    level: 29,
    lastSeen: '5 hours ago',
  },
  { id: 'p_1006', name: 'Tobias', status: 'online', region: 'us-west', level: 51, lastSeen: 'now' },
  {
    id: 'p_1007',
    name: 'Yuki',
    status: 'offline',
    region: 'ap-northeast',
    level: 88,
    lastSeen: 'yesterday',
  },
  {
    id: 'p_1008',
    name: 'Dara',
    status: 'banned',
    region: 'ap-southeast',
    level: 3,
    lastSeen: '6 days ago',
  },
]

const search = ref('')
const status = ref('all')

const visible = computed(() => {
  const needle = search.value.trim().toLowerCase()
  return PLAYERS.filter(
    (player) =>
      (status.value === 'all' || player.status === status.value) &&
      (needle === '' ||
        player.name.toLowerCase().includes(needle) ||
        player.id.toLowerCase().includes(needle)),
  )
})

function clearFilters(): void {
  search.value = ''
  status.value = 'all'
}

const columns: DataTableColumn[] = [
  { key: 'id', label: 'Id', mono: true },
  { key: 'name', label: 'Name' },
  { key: 'status', label: 'Status' },
  { key: 'region', label: 'Region' },
  { key: 'level', label: 'Level', align: 'end' },
  { key: 'lastSeen', label: 'Last seen' },
]

const STATUS_KIND: Record<PlayerStatus, StatusKind> = {
  online: 'ok',
  offline: 'neutral',
  banned: 'danger',
}

function rowKey(row: Player): string {
  return row.id
}
</script>

<template>
  <div class="example">
    <p class="example__real" data-testid="sandbox-real-page">
      This is a sample on made-up players. The real page is <code>Players</code> in the menu
      (<code>/players</code>), which searches Session's list and opens each player's account.
    </p>
    <Panel title="Filters">
      <div class="example__filters">
        <FormField v-slot="{ id }" label="Search">
          <TextInput :id="id" v-model="search" placeholder="Name or id" />
        </FormField>
        <FormField v-slot="{ id }" label="Status">
          <SelectInput :id="id" v-model="status">
            <option value="all">Any status</option>
            <option value="online">Online</option>
            <option value="offline">Offline</option>
            <option value="banned">Banned</option>
          </SelectInput>
        </FormField>
      </div>
    </Panel>

    <Panel :title="`Players (${visible.length} of ${PLAYERS.length})`" :padding="false">
      <EmptyState
        v-if="visible.length === 0"
        title="No players match"
        detail="Try a different search."
      >
        <template #actions>
          <IonButton fill="outline" @click="clearFilters">Clear filters</IonButton>
        </template>
      </EmptyState>
      <DataTable v-else :columns="columns" :rows="visible" :row-key="rowKey">
        <template #cell-status="{ row }">
          <StatusBadge :status="STATUS_KIND[row.status]" small>{{ row.status }}</StatusBadge>
        </template>
      </DataTable>
    </Panel>
  </div>
</template>

<style scoped>
.example {
  display: grid;
  gap: var(--ds-space-4);
}

.example__real {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.example__filters {
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: repeat(auto-fit, minmax(12rem, 20rem));
}
</style>
