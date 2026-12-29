<script setup lang="ts">
import { useRouteParam } from '@/composables/useRouteParam'
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onMounted, ref, watch } from 'vue'
import { RouterLink } from 'vue-router'

import {
  cancelDataRequest,
  getBundle,
  getDataRequest,
  retryDataRequest,
  saveBundle,
  stateKind,
  type DataRequest,
} from '@/api/dataRequests'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { hasRoleAtLeast } from '@/auth/roles'
import { Breadcrumbs, CopyableId, PageHeader, Panel, StatusBadge, ViewState } from '@/components/ui'
import { useToast } from '@/composables/useToast'
import { formatTime } from '@/players/format'
import { useLoader } from '@/players/useLoader'
import { useSessionStore } from '@/stores/session'

/**
 * One export or erasure request (`GET /api/admin/session/data-requests/{id}`, viewer) with
 * each service's step: the audit record of what that service did. An erasure step lists the
 * tables it deleted, anonymised or kept; a finished export step keeps only its size; a skipped
 * step is a service this deployment does not run or has no key for.
 *
 * Retry (a failed request), Cancel (one nothing has acted on yet) and Download (a finished
 * export) are admin; below that they are not offered. Session holds the same bars.
 */

const session = useSessionStore()
const toast = useToast()

const id = useRouteParam('id')
const isAdmin = computed(() => hasRoleAtLeast(session.roles, 'admin'))

const req = useLoader((signal) => getDataRequest(id.value, signal))
const busy = ref(false)
const actionFailure = ref<FailureMessage | null>(null)

onMounted(() => void req.load())
watch(id, () => void req.load())

async function act(what: 'retry' | 'cancel' | 'download'): Promise<void> {
  if (busy.value || req.data.value === null) return
  busy.value = true
  actionFailure.value = null
  try {
    const current: DataRequest = req.data.value
    if (what === 'download') {
      saveBundle(current.id, await getBundle(current.id))
      toast.success('The export was saved.')
    } else {
      req.data.value =
        what === 'retry' ? await retryDataRequest(current.id) : await cancelDataRequest(current.id)
      toast.success(what === 'retry' ? 'The request is queued again.' : 'The request is cancelled.')
    }
  } catch (error) {
    actionFailure.value = describeFailure(error)
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <IonMenuButton slot="start" />
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page" data-testid="data-request-page">
        <PageHeader title="Data request" :subtitle="id">
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <IonButton fill="clear" :disabled="req.loading.value" @click="req.load"
              >Refresh</IonButton
            >
          </template>
        </PageHeader>

        <ViewState :loading="req.loading.value" :failure="req.failure.value" @retry="req.load">
          <template v-if="req.data.value !== null">
            <Panel title="Request">
              <dl class="dreq__facts">
                <div>
                  <dt>Kind</dt>
                  <dd data-testid="request-kind">{{ req.data.value.kind }}</dd>
                </div>
                <div>
                  <dt>State</dt>
                  <dd>
                    <StatusBadge
                      :status="stateKind(req.data.value.state)"
                      small
                      data-testid="request-state"
                    >
                      {{ req.data.value.state }}
                    </StatusBadge>
                  </dd>
                </div>
                <div>
                  <dt>Player</dt>
                  <dd>
                    <RouterLink :to="`/players/${encodeURIComponent(req.data.value.playerId)}`">
                      {{ req.data.value.playerId }}
                    </RouterLink>
                  </dd>
                </div>
                <div>
                  <dt>Asked by</dt>
                  <dd>
                    {{
                      req.data.value.origin === 'staff'
                        ? req.data.value.requestedByName || 'staff'
                        : 'the player'
                    }}
                    · {{ formatTime(req.data.value.createdAt) }}
                  </dd>
                </div>
                <div v-if="req.data.value.reason !== ''">
                  <dt>Reason</dt>
                  <dd>{{ req.data.value.reason }}</dd>
                </div>
                <div>
                  <dt>Due</dt>
                  <dd>{{ formatTime(req.data.value.notBefore) }}</dd>
                </div>
                <div v-if="req.data.value.finishedAt !== null">
                  <dt>Finished</dt>
                  <dd>{{ formatTime(req.data.value.finishedAt) }}</dd>
                </div>
                <div v-if="req.data.value.lastError !== ''">
                  <dt>Last error</dt>
                  <dd data-testid="request-error">{{ req.data.value.lastError }}</dd>
                </div>
                <div>
                  <dt>Id</dt>
                  <dd><CopyableId :value="req.data.value.id" label="request id" /></dd>
                </div>
              </dl>
              <div v-if="isAdmin" class="dreq__actions">
                <IonButton
                  v-if="req.data.value.state === 'failed'"
                  size="small"
                  :disabled="busy"
                  data-testid="request-retry"
                  @click="act('retry')"
                >
                  Retry
                </IonButton>
                <IonButton
                  v-if="req.data.value.cancellable"
                  size="small"
                  fill="outline"
                  color="danger"
                  :disabled="busy"
                  data-testid="request-cancel"
                  @click="act('cancel')"
                >
                  Cancel request
                </IonButton>
                <IonButton
                  v-if="req.data.value.bundleAvailable"
                  size="small"
                  fill="outline"
                  :disabled="busy"
                  data-testid="request-download"
                  @click="act('download')"
                >
                  Download export
                </IonButton>
              </div>
              <p
                v-if="actionFailure !== null"
                class="dreq__failure"
                role="alert"
                data-testid="request-action-failure"
              >
                {{ actionFailure.summary }}
              </p>
            </Panel>

            <Panel title="What each service did">
              <ol class="dreq__steps" data-testid="request-steps">
                <li v-for="step in req.data.value.steps" :key="step.service" class="dreq__step">
                  <div class="dreq__step-head">
                    <strong>{{ step.service }}</strong>
                    <StatusBadge :status="stateKind(step.state)" small>{{
                      step.state
                    }}</StatusBadge>
                    <span class="dreq__muted">
                      {{ step.attempts }} {{ step.attempts === 1 ? 'attempt' : 'attempts' }}
                      <template v-if="step.finishedAt !== null">
                        · {{ formatTime(step.finishedAt) }}</template
                      >
                    </span>
                  </div>
                  <p v-if="step.skipped !== null" class="dreq__muted">
                    Not asked: {{ step.skipped }}.
                  </p>
                  <p v-if="step.exportedBytes !== null" class="dreq__muted">
                    Exported {{ step.exportedBytes }} bytes.
                  </p>
                  <table v-if="step.actions.length > 0" class="dreq__actions-table">
                    <thead>
                      <tr>
                        <th scope="col">Table</th>
                        <th scope="col">Rule</th>
                        <th scope="col">Rows</th>
                        <th scope="col">Note</th>
                      </tr>
                    </thead>
                    <tbody>
                      <tr v-for="action in step.actions" :key="action.table">
                        <td>
                          <code>{{ action.table }}</code>
                        </td>
                        <td>{{ action.rule }}</td>
                        <td>{{ action.rows }}</td>
                        <td>{{ action.note }}</td>
                      </tr>
                    </tbody>
                  </table>
                  <p v-if="step.lastError !== ''" class="dreq__failure">{{ step.lastError }}</p>
                </li>
              </ol>
            </Panel>
          </template>
        </ViewState>
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.dreq__facts {
  display: grid;
  gap: var(--ds-space-2);
  margin: 0;
}

.dreq__facts div {
  display: grid;
  gap: var(--ds-space-1);
  grid-template-columns: 8rem minmax(0, 1fr);
}

.dreq__facts dt,
.dreq__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.dreq__facts dd {
  margin: 0;
  overflow-wrap: anywhere;
}

.dreq__actions {
  display: flex;
  gap: var(--ds-space-2);
  margin-top: var(--ds-space-3);
}

.dreq__steps {
  display: grid;
  gap: var(--ds-space-3);
  margin: 0;
  padding-left: var(--ds-space-4);
}

.dreq__step-head {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
}

.dreq__step p {
  margin: var(--ds-space-1) 0 0;
}

.dreq__actions-table {
  border-collapse: collapse;
  font-size: var(--ds-font-size-sm);
  margin-top: var(--ds-space-2);
  width: 100%;
}

.dreq__actions-table th,
.dreq__actions-table td {
  border-bottom: 1px solid var(--ds-border);
  padding: var(--ds-space-1) var(--ds-space-2);
  text-align: left;
}

.dreq__failure {
  color: var(--ds-danger);
  margin: var(--ds-space-2) 0 0;
}
</style>
