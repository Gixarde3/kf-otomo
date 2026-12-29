<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'

import { listDataRequests, REQUEST_STATES, stateKind, type DataRequest } from '@/api/dataRequests'
import { describeFailure, type FailureMessage } from '@/api/messages'
import {
  Breadcrumbs,
  DataTable,
  FormField,
  PageHeader,
  SelectInput,
  StatusBadge,
  ViewState,
} from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'
import { formatTime } from '@/players/format'

/**
 * The export and erasure queue (`GET /api/admin/session/data-requests`, viewer): every
 * request, newest first, whoever asked (a player in the game, or staff). A player's erasure
 * shows when its cool-down ends; a failed request is where to look first. The state filter is
 * URL state, so a link to "the failed ones" can be shared.
 */

const route = useRoute()
const router = useRouter()

const state = computed(() => (typeof route.query.state === 'string' ? route.query.state : ''))
const draftState = ref(state.value)

const items = ref<DataRequest[]>([])
const cursor = ref<string | null>(null)
const loading = ref(false)
const loaded = ref(false)
const failure = ref<FailureMessage | null>(null)
const updatedAt = ref<number | null>(null)

async function load(more = false): Promise<void> {
  loading.value = true
  failure.value = null
  try {
    const page = await listDataRequests({ state: state.value, cursor: more ? cursor.value : null })
    items.value = more ? [...items.value, ...page.items] : page.items
    cursor.value = page.nextCursor
    loaded.value = true
    updatedAt.value = Date.now()
  } catch (error) {
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
}

function applyState(): void {
  void router.replace({ query: draftState.value === '' ? {} : { state: draftState.value } })
}

watch(state, () => {
  draftState.value = state.value
  void load()
})
onMounted(() => void load())

const columns: DataTableColumn[] = [
  { key: 'kind', label: 'Kind' },
  { key: 'state', label: 'State' },
  { key: 'playerId', label: 'Player', mono: true },
  { key: 'origin', label: 'Asked by' },
  { key: 'createdAt', label: 'Asked' },
  { key: 'notBefore', label: 'Due' },
]
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <IonMenuButton slot="start" />
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page" data-testid="data-requests-page">
        <PageHeader
          title="Data requests"
          subtitle="Exports and erasures of players' data, and what each service did."
          :updated-at="updatedAt"
        >
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <IonButton fill="clear" :disabled="loading" @click="load()">Refresh</IonButton>
          </template>
        </PageHeader>

        <form class="dreq__filters" @submit.prevent="applyState">
          <FormField v-slot="{ id }" label="State">
            <SelectInput
              :id="id"
              v-model="draftState"
              data-testid="data-requests-state"
              @change="applyState"
            >
              <option value="">Any state</option>
              <option v-for="option in REQUEST_STATES" :key="option" :value="option">
                {{ option }}
              </option>
            </SelectInput>
          </FormField>
        </form>

        <ViewState
          :loading="loading && !loaded"
          :failure="failure"
          :empty="loaded && items.length === 0"
          loading-label="Loading the queue..."
          empty-title="No requests"
          empty-detail="Nothing matches. Players ask from the game; staff ask from a player's page."
          @retry="load()"
        >
          <DataTable :columns="columns" :rows="items" row-key="id">
            <template #cell-kind="{ row }">
              <RouterLink :to="`/players/data-requests/${encodeURIComponent(row.id)}`">{{
                row.kind
              }}</RouterLink>
            </template>
            <template #cell-state="{ row }">
              <StatusBadge :status="stateKind(row.state)" small>{{ row.state }}</StatusBadge>
            </template>
            <template #cell-playerId="{ row }">
              <RouterLink :to="`/players/${encodeURIComponent(row.playerId)}`">{{
                row.playerId
              }}</RouterLink>
            </template>
            <template #cell-origin="{ row }">
              {{ row.origin === 'staff' ? row.requestedByName || 'staff' : 'the player' }}
            </template>
            <template #cell-createdAt="{ row }">{{ formatTime(row.createdAt) }}</template>
            <template #cell-notBefore="{ row }">{{ formatTime(row.notBefore) }}</template>
          </DataTable>
          <div v-if="cursor !== null" class="dreq__more">
            <IonButton fill="outline" :disabled="loading" @click="load(true)">Load more</IonButton>
          </div>
        </ViewState>
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.dreq__filters {
  display: flex;
  gap: var(--ds-space-3);
  margin-bottom: var(--ds-space-3);
  max-width: 20rem;
}

.dreq__more {
  margin-top: var(--ds-space-3);
}
</style>
