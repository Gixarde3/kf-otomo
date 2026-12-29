<script setup lang="ts">
import { useRouteParam } from '@/composables/useRouteParam'
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onMounted, ref } from 'vue'

import {
  DECISION_LABELS,
  decisionStatus,
  formatDifference,
  formatP,
  formatValue,
  getExperimentResults,
  type ExperimentResults,
} from '@/api/experiments'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { Breadcrumbs, PageHeader, Panel, StatusBadge, ViewState } from '@/components/ui'

/**
 * One experiment's results (`GET /api/admin/session/experiments/{id}/results`, viewer).
 *
 * Every number is Session's, computed with the stats package from the daily aggregates; the
 * page formats them and computes none. The sample-ratio check comes first: when it flags a
 * mismatch the split is not the one the definition asked for, and the metrics below it are
 * shown greyed with a warning rather than hidden, so the cause can be investigated.
 */

const id = useRouteParam('id')
const results = ref<ExperimentResults | null>(null)
const loading = ref(true)
const failure = ref<FailureMessage | null>(null)
const updatedAt = ref<number | null>(null)

const brokenSplit = computed(() => results.value?.srm?.mismatch === true)

async function load(): Promise<void> {
  loading.value = true
  failure.value = null
  try {
    results.value = await getExperimentResults(id.value)
    updatedAt.value = Date.now()
  } catch (error) {
    results.value = null
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
}

function pct(low: number, high: number, kind: string): string {
  return `${formatDifference(kind, low)} to ${formatDifference(kind, high)}`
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
      <div class="ds-page" data-testid="experiment-results-page">
        <PageHeader :title="id" subtitle="Experiment results" :updated-at="updatedAt">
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
          loading-label="Reading the results..."
          @retry="load"
        >
          <template v-if="results !== null">
            <Panel data-testid="experiment-decision">
              <StatusBadge :status="decisionStatus(results.decision)">
                {{ DECISION_LABELS[results.decision] ?? results.decision }}
              </StatusBadge>
              <p class="exp__reason">{{ results.decisionReason }}</p>
              <p class="exp__muted">
                Status: {{ results.status.replace('_', ' ') }}.
                <template v-if="results.computedThrough !== ''">
                  Computed through {{ results.computedThrough }}.
                </template>
              </p>
            </Panel>

            <Panel data-testid="experiment-srm">
              <h2 class="exp__title">Sample ratio</h2>
              <p v-if="results.srm === null" class="exp__muted">No players are enrolled yet.</p>
              <p v-else-if="results.srm.mismatch" class="exp__danger" role="alert">
                Mismatch (p = {{ formatP(results.srm.pValue) }}): the enrolled counts do not match
                the weights. Find the cause before reading any metric.
              </p>
              <p v-else class="exp__muted">
                The split matches the weights (p = {{ formatP(results.srm.pValue) }}).
              </p>
              <table class="exp__table">
                <thead>
                  <tr>
                    <th>Variant</th>
                    <th>Weight</th>
                    <th>Enrolled</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="e in results.enrollment" :key="e.variant">
                    <td class="exp__mono">{{ e.variant }}</td>
                    <td>{{ e.weight / 100 }}%</td>
                    <td>{{ e.enrolled.toLocaleString('en-US') }}</td>
                  </tr>
                </tbody>
              </table>
            </Panel>

            <Panel
              v-for="m in results.metrics"
              :key="m.metric"
              :class="{ 'exp--greyed': brokenSplit }"
              data-testid="experiment-metric"
            >
              <h2 class="exp__title">
                <span class="exp__mono">{{ m.metric }}</span>
                <StatusBadge v-if="m.primary" status="info" small>primary</StatusBadge>
              </h2>
              <p
                v-if="m.sampleSize !== null"
                class="exp__muted"
                data-testid="experiment-sample-size"
              >
                Planned sample: {{ m.sampleSize.neededPerVariant.toLocaleString('en-US') }} per
                variant; the smallest has
                {{ m.sampleSize.smallestVariantN.toLocaleString('en-US') }} ({{
                  m.sampleSize.reached ? 'reached' : 'not reached'
                }}).
              </p>
              <table class="exp__table">
                <thead>
                  <tr>
                    <th>Variant</th>
                    <th>Players</th>
                    <th>Value</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="v in m.variants" :key="v.variant">
                    <td class="exp__mono">{{ v.variant }}</td>
                    <td>{{ v.n.toLocaleString('en-US') }}</td>
                    <td>{{ formatValue(m.kind, v.value) }}</td>
                  </tr>
                </tbody>
              </table>
              <table class="exp__table">
                <thead>
                  <tr>
                    <th>Compared with {{ m.comparisons[0]?.control ?? 'control' }}</th>
                    <th>Effect</th>
                    <th>Interval</th>
                    <th>p</th>
                    <th>Sequential</th>
                  </tr>
                </thead>
                <tbody>
                  <tr
                    v-for="c in m.comparisons"
                    :key="c.variant"
                    data-testid="experiment-comparison"
                  >
                    <td class="exp__mono">{{ c.variant }}</td>
                    <template v-if="c.error === ''">
                      <td>
                        <strong>{{ formatDifference(m.kind, c.difference) }}</strong>
                        <StatusBadge v-if="c.significant" status="ok" small
                          >significant</StatusBadge
                        >
                      </td>
                      <td>{{ pct(c.interval.low, c.interval.high, m.kind) }}</td>
                      <td>{{ formatP(c.pValue) }}</td>
                      <td>
                        <template v-if="c.sequential !== null">
                          p = {{ formatP(c.sequential.pValue) }}
                          {{ c.sequential.reject ? '(conclusive)' : '(keep watching)' }}
                        </template>
                        <span v-else class="exp__muted">not for averages</span>
                      </td>
                    </template>
                    <td v-else colspan="4" class="exp__muted">{{ c.error }}</td>
                  </tr>
                </tbody>
              </table>
            </Panel>
          </template>
        </ViewState>
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.exp__title {
  display: flex;
  gap: var(--ds-space-2);
  align-items: center;
  margin: 0 0 var(--ds-space-2);
  font-size: 1rem;
}
.exp__reason {
  margin: var(--ds-space-2) 0;
}
.exp__muted {
  color: var(--ds-text-muted);
}
.exp__danger {
  color: var(--ds-danger);
  font-weight: 600;
}
.exp__mono {
  font-family: var(--ds-font-mono, monospace);
}
.exp__table {
  width: 100%;
  border-collapse: collapse;
  margin-top: var(--ds-space-2);
}
.exp__table th,
.exp__table td {
  text-align: left;
  padding: var(--ds-space-1) var(--ds-space-2);
  border-bottom: 1px solid var(--ds-border);
}
.exp--greyed {
  opacity: 0.55;
}
</style>
