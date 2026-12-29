<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'

import { listExperiments, type ExperimentSummary } from '@/api/experiments'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { Breadcrumbs, DataTable, PageHeader, StatusBadge, ViewState } from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'

/**
 * The experiments in the live release (`GET /api/admin/session/experiments`, viewer). A row
 * opens the results. The definitions are edited in Config's `experiments` namespace, so this
 * page only reads.
 */

const experiments = ref<ExperimentSummary[]>([])
const loading = ref(true)
const failure = ref<FailureMessage | null>(null)
const updatedAt = ref<number | null>(null)

const columns: DataTableColumn[] = [
  { key: 'id', label: 'Experiment', mono: true },
  { key: 'status', label: 'Status' },
  { key: 'primaryMetric', label: 'Primary metric', mono: true },
  { key: 'variants', label: 'Variants' },
  { key: 'window', label: 'Window' },
]

const STATUS_KIND: Record<string, 'ok' | 'warn' | 'neutral'> = {
  running: 'ok',
  scheduled: 'neutral',
  ended: 'neutral',
}

async function load(): Promise<void> {
  loading.value = true
  failure.value = null
  try {
    experiments.value = await listExperiments()
    updatedAt.value = Date.now()
  } catch (error) {
    experiments.value = []
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
}

function day(iso: string): string {
  return iso.slice(0, 10)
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
      <div class="ds-page" data-testid="experiments-page">
        <PageHeader
          title="Experiments"
          subtitle="The experiments in the live release. Edit them in Config, in the experiments namespace."
          :updated-at="updatedAt"
        >
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <IonButton fill="clear" :disabled="loading" @click="load">Refresh</IonButton>
          </template>
        </PageHeader>

        <ViewState
          :loading="loading"
          :failure="failure"
          loading-label="Reading the experiments..."
          @retry="load"
        >
          <p v-if="experiments.length === 0" data-testid="experiments-empty">
            The live release defines no experiments.
          </p>
          <DataTable v-else :columns="columns" :rows="experiments" row-key="id">
            <template #cell-id="{ row }">
              <RouterLink
                :to="`/liveops/experiments/${encodeURIComponent(row.id)}`"
                data-testid="experiment-link"
              >
                {{ row.id }}
              </RouterLink>
            </template>
            <template #cell-status="{ row }">
              <StatusBadge :status="STATUS_KIND[row.status] ?? 'neutral'" small>
                {{ row.status.replace('_', ' ') }}
              </StatusBadge>
            </template>
            <template #cell-variants="{ row }">
              {{
                row.variants
                  .map((v: { id: string; weight: number }) => `${v.id} (${v.weight / 100}%)`)
                  .join(', ')
              }}
            </template>
            <template #cell-window="{ row }"
              >{{ day(row.startsAt) }} to {{ day(row.endsAt) }}</template
            >
          </DataTable>
        </ViewState>
      </div>
    </IonContent>
  </IonPage>
</template>
