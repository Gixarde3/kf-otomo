<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, ref } from 'vue'

import { hasAccessToken, scopeFor } from '@/api/client'
import { listEnvironments } from '@/api/environments'
import {
  createRegion,
  getFleet,
  mintToken,
  removeRegion,
  revokeNode,
  type Fleet,
  type FleetRegion,
  type MintedToken,
} from '@/api/fleet'
import { describeFailure, type FailureMessage } from '@/api/messages'
import ConfirmActionDialog from '@/admin/ConfirmActionDialog.vue'
import RoleGate from '@/components/RoleGate.vue'
import {
  Breadcrumbs,
  CopyableId,
  DataTable,
  EmptyState,
  FormField,
  PageHeader,
  Panel,
  StatTile,
  StatusBadge,
  TextInput,
  ViewState,
} from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'
import { usePolling } from '@/composables/usePolling'
import { useToast } from '@/composables/useToast'
import { heartbeatAge } from '@/dashboard/gameservers'
import {
  FLEET_POLL_MS,
  NODE_STATUS_LABELS,
  REGION_STATE_LABELS,
  capacityText,
  isValidRegionId,
  nodeStatusKind,
  regionStateKind,
  severityKind,
  skewText,
  versionText,
} from '@/fleet/model'

/**
 * Regions (design/40-regions-and-topology.md).
 *
 * This environment's control plane: its jurisdiction, the regions enrolled to it and each region's
 * nodes, with the version, health, capacity and last heartbeat each node reports, and the warnings
 * worth acting on (a version that drifted from the control plane's, a heartbeat that stopped, a clock
 * that is off, a certificate that was not renewed).
 *
 * Other jurisdictions are other environments in the switcher: each runs its own control plane, and
 * "Other control planes" below asks each one for its summary through the relay, with that
 * environment's own session. No control plane's data is copied to another; the page only reads.
 *
 * On a control plane without the fleet service (a single-region install) the page says so and lists
 * nothing: the control plane runs gameplay itself.
 */

const fleet = ref<Fleet | null>(null)
const notDeployed = ref(false)
const loading = ref(true)
const failure = ref<FailureMessage | null>(null)
const toast = useToast()

interface OtherPlane {
  name: string
  label: string
  state: 'ok' | 'no-session' | 'unreachable' | 'single-region'
  fleet: Fleet | null
}
const others = ref<OtherPlane[]>([])

const columns: DataTableColumn[] = [
  { key: 'id', label: 'Node', mono: true },
  { key: 'status', label: 'Status' },
  { key: 'version', label: 'Version', mono: true },
  { key: 'capacity', label: 'Game servers' },
  { key: 'heartbeat', label: 'Last heartbeat' },
  { key: 'warnings', label: 'Warnings' },
  { key: 'actions', label: '', align: 'end' },
]

const regions = computed<FleetRegion[]>(() => fleet.value?.regions ?? [])

async function load(signal?: AbortSignal): Promise<void> {
  try {
    const next = await getFleet(undefined, signal)
    if (signal?.aborted) return
    fleet.value = next
    notDeployed.value = next === null
    failure.value = null
  } catch (error) {
    if (signal?.aborted) return
    failure.value = describeFailure(error)
  } finally {
    if (!signal?.aborted) loading.value = false
  }
}

async function loadOthers(signal?: AbortSignal): Promise<void> {
  let envs
  try {
    envs = await listEnvironments(signal)
  } catch {
    // The environment registry is optional; without one there is nothing to federate.
    others.value = []
    return
  }
  const remote = envs.filter((e) => !e.local)
  others.value = await Promise.all(
    remote.map(async (e): Promise<OtherPlane> => {
      const scope = scopeFor(e.name)
      if (!e.reachable) return { name: e.name, label: e.label, state: 'unreachable', fleet: null }
      if (!hasAccessToken(scope))
        return { name: e.name, label: e.label, state: 'no-session', fleet: null }
      try {
        const f = await getFleet(scope, signal)
        return {
          name: e.name,
          label: e.label,
          state: f === null ? 'single-region' : 'ok',
          fleet: f,
        }
      } catch {
        return { name: e.name, label: e.label, state: 'unreachable', fleet: null }
      }
    }),
  )
}

usePolling({ fn: load, intervalMs: FLEET_POLL_MS })
usePolling({ fn: loadOthers, intervalMs: FLEET_POLL_MS * 4 })

function refresh(): void {
  loading.value = true
  failure.value = null
  void load()
}

// --- admin actions ---------------------------------------------------------

const newId = ref('')
const newLabel = ref('')
const creating = ref(false)
const idError = computed(() =>
  newId.value === '' || isValidRegionId(newId.value)
    ? null
    : '1-32 lowercase letters, digits and dashes, starting and ending with a letter or digit',
)

async function addRegion(): Promise<void> {
  if (!isValidRegionId(newId.value)) return
  creating.value = true
  try {
    await createRegion(newId.value, newLabel.value.trim())
    toast.success(`Region ${newId.value} added. Mint a token to enrol its first host.`)
    newId.value = ''
    newLabel.value = ''
    await load()
  } catch (error) {
    toast.error(describeFailure(error).summary)
  } finally {
    creating.value = false
  }
}

/** The token just minted. Held only while its panel is open; closing it drops the value. */
const minted = ref<MintedToken | null>(null)

async function mint(region: FleetRegion): Promise<void> {
  try {
    minted.value = await mintToken(region.id)
  } catch (error) {
    toast.error(describeFailure(error).summary)
  }
}

function closeMinted(): void {
  minted.value = null
}

function expiryText(value: string): string {
  const at = Date.parse(value)
  return Number.isNaN(at) ? value : new Date(at).toLocaleString()
}

const removing = ref<FleetRegion | null>(null)
const removePending = ref(false)

async function confirmRemove(): Promise<void> {
  if (removing.value === null) return
  removePending.value = true
  try {
    await removeRegion(removing.value.id)
    toast.success(`Region ${removing.value.id} removed: its hosts are refused from now on.`)
    removing.value = null
    await load()
  } catch (error) {
    toast.error(describeFailure(error).summary)
  } finally {
    removePending.value = false
  }
}

async function revoke(region: FleetRegion, node: string): Promise<void> {
  try {
    await revokeNode(region.id, node)
    toast.success(`Node ${node} of ${region.id} revoked.`)
    await load()
  } catch (error) {
    toast.error(describeFailure(error).summary)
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
      <div class="ds-page" data-testid="fleet-page">
        <PageHeader title="Fleet">
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <IonButton fill="clear" :disabled="loading" @click="refresh">Refresh</IonButton>
          </template>
        </PageHeader>

        <ViewState
          :loading="loading"
          :failure="failure"
          :empty="false"
          loading-label="Loading the fleet..."
          @retry="refresh"
        >
          <EmptyState
            v-if="notDeployed"
            data-testid="fleet-single-region"
            title="Single region"
            detail="This control plane runs gameplay itself and has no regions on other hosts. To add one, switch the fleet profile on (docs/guide/add-a-region.md)."
          />

          <template v-else-if="fleet !== null">
            <p class="fleet__head" data-testid="fleet-head">
              Jurisdiction <strong>{{ fleet.jurisdiction.label }}</strong> (<code>{{
                fleet.jurisdiction.id
              }}</code
              >), control plane <code>{{ fleet.controlPlane.version }}</code
              >. Its own stack serves region <code>{{ fleet.controlPlane.localRegion }}</code
              >; regions enrol at <code>{{ fleet.controlPlane.linkUrl }}</code
              >.
            </p>

            <div class="fleet__tiles">
              <StatTile label="Regions" :value="fleet.summary.regions" />
              <StatTile
                label="Nodes online"
                :value="`${fleet.summary.online} / ${fleet.summary.nodes}`"
                :status="fleet.summary.online < fleet.summary.nodes ? 'warn' : 'ok'"
              />
              <StatTile
                label="Warnings"
                :value="fleet.summary.warnings"
                :status="fleet.summary.warnings > 0 ? 'warn' : 'ok'"
                data-testid="fleet-warning-count"
              />
            </div>

            <Panel
              v-for="region in regions"
              :key="region.id"
              :title="`${region.label} (${region.id})`"
              :data-testid="`fleet-region-${region.id}`"
            >
              <template #actions>
                <StatusBadge
                  :status="regionStateKind(region)"
                  small
                  :data-testid="`fleet-region-state-${region.id}`"
                >
                  {{ REGION_STATE_LABELS[region.state] }}
                </StatusBadge>
                <RoleGate v-if="region.state !== 'removed'" role="admin">
                  <IonButton
                    size="small"
                    fill="clear"
                    :data-testid="`fleet-mint-${region.id}`"
                    @click="mint(region)"
                  >
                    Mint enrolment token
                  </IonButton>
                  <IonButton
                    size="small"
                    fill="clear"
                    color="danger"
                    :data-testid="`fleet-remove-${region.id}`"
                    @click="removing = region"
                  >
                    Remove
                  </IonButton>
                </RoleGate>
              </template>

              <ul v-if="region.warnings.length > 0" class="fleet__warnings">
                <li v-for="w in region.warnings" :key="w.code">
                  <StatusBadge :status="severityKind(w)" small>{{ w.code }}</StatusBadge>
                  {{ w.message }}
                </li>
              </ul>

              <DataTable
                v-if="region.nodes.length > 0"
                :columns="columns"
                :rows="region.nodes"
                row-key="id"
              >
                <template #cell-status="{ row }">
                  <StatusBadge
                    :status="nodeStatusKind(row.status)"
                    small
                    :data-testid="`fleet-node-status-${region.id}-${row.id}`"
                  >
                    {{ NODE_STATUS_LABELS[row.status as keyof typeof NODE_STATUS_LABELS] }}
                  </StatusBadge>
                </template>
                <template #cell-version="{ row }">{{ versionText(row) }}</template>
                <template #cell-capacity="{ row }">{{ capacityText(row) }}</template>
                <template #cell-heartbeat="{ row }">
                  <time :datetime="row.lastHeartbeat">{{
                    heartbeatAge(row.heartbeatAgeSeconds)
                  }}</time>
                  <span v-if="skewText(row.clockSkewMs) !== ''" class="fleet__muted">
                    (clock {{ skewText(row.clockSkewMs) }})</span
                  >
                </template>
                <template #cell-warnings="{ row }">
                  <span v-if="row.warnings.length === 0" class="fleet__muted">None</span>
                  <ul
                    v-else
                    class="fleet__warnings"
                    :data-testid="`fleet-node-warnings-${region.id}-${row.id}`"
                  >
                    <li v-for="w in row.warnings" :key="w.code + w.message">
                      <StatusBadge :status="severityKind(w)" small>{{ w.code }}</StatusBadge>
                      {{ w.message }}
                    </li>
                  </ul>
                </template>
                <template #cell-actions="{ row }">
                  <RoleGate v-if="row.status !== 'revoked'" role="admin">
                    <IonButton
                      size="small"
                      fill="clear"
                      color="danger"
                      @click="revoke(region, row.id)"
                    >
                      Revoke
                    </IonButton>
                  </RoleGate>
                </template>
              </DataTable>
            </Panel>

            <EmptyState
              v-if="regions.length === 0"
              title="No regions yet"
              detail="This control plane has no regions on other hosts. An admin can add one below."
            />

            <RoleGate role="admin">
              <Panel title="Add a region" data-testid="fleet-add-region">
                <form class="fleet__form" @submit.prevent="addRegion">
                  <FormField
                    label="Region id"
                    :error="idError"
                    hint="As the region's ALLOCATOR_REGION, e.g. west-1"
                  >
                    <TextInput v-model="newId" data-testid="fleet-new-id" />
                  </FormField>
                  <FormField label="Label" hint="What the console shows (optional)">
                    <TextInput v-model="newLabel" data-testid="fleet-new-label" />
                  </FormField>
                  <IonButton
                    type="submit"
                    :disabled="creating || !isValidRegionId(newId)"
                    data-testid="fleet-add-submit"
                    >Add region</IonButton
                  >
                </form>
              </Panel>
            </RoleGate>
          </template>
        </ViewState>

        <Panel v-if="minted !== null" title="Enrolment token" data-testid="fleet-token">
          <CopyableId
            :value="minted.token"
            label="enrolment token"
            data-testid="fleet-token-value"
          />
          <p class="fleet__muted">
            For region <code>{{ minted.region }}</code> of <code>{{ minted.jurisdiction }}</code
            >; it enrols one host, once, until {{ expiryText(minted.expiresAt) }}.
          </p>
          <p class="fleet__warning" data-testid="fleet-token-warning">
            This token is shown once and is not stored. Paste it on the region host (<code
              >scripts/init-region.sh --token-stdin</code
            >); anyone holding it can join a host to this control plane until it is used or expires.
          </p>
          <IonButton fill="clear" data-testid="fleet-token-close" @click="closeMinted"
            >Done</IonButton
          >
        </Panel>

        <Panel v-if="others.length > 0" title="Other control planes" data-testid="fleet-others">
          <ul class="fleet__others">
            <li v-for="o in others" :key="o.name" :data-testid="`fleet-other-${o.name}`">
              <strong>{{ o.label }}</strong> (<code>{{ o.name }}</code
              >):
              <template v-if="o.state === 'ok' && o.fleet !== null">
                jurisdiction {{ o.fleet.jurisdiction.label }},
                {{ o.fleet.summary.regions }} regions, {{ o.fleet.summary.online }} /
                {{ o.fleet.summary.nodes }} nodes online, {{ o.fleet.summary.warnings }} warnings
              </template>
              <template v-else-if="o.state === 'single-region'">single region</template>
              <template v-else-if="o.state === 'no-session'"
                >switch to it to sign in and see its fleet</template
              >
              <template v-else>cannot be reached right now</template>
            </li>
          </ul>
        </Panel>

        <ConfirmActionDialog
          :is-open="removing !== null"
          :title="`Remove region ${removing?.id ?? ''}?`"
          message="Its hosts' certificates are refused at once and its unused tokens are cancelled. Matches running there lose the control plane. A removed region's id cannot be used again."
          confirm-label="Remove region"
          danger
          :pending="removePending"
          :require-text="removing?.id"
          confirm-test-id="fleet-remove-confirm"
          @confirm="confirmRemove"
          @cancel="removing = null"
        />
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.fleet__head {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-4);
}

.fleet__tiles {
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: repeat(auto-fit, minmax(10rem, 1fr));
  margin-bottom: var(--ds-space-4);
}

.fleet__warnings {
  list-style: none;
  margin: 0;
  padding: 0;
}

.fleet__warnings li + li {
  margin-top: var(--ds-space-1);
}

.fleet__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.fleet__warning {
  background: var(--ds-warn-soft);
  border: 1px solid var(--ds-warn);
  border-radius: var(--ds-radius-sm);
  padding: var(--ds-space-2) var(--ds-space-3);
}

.fleet__form {
  display: grid;
  gap: var(--ds-space-3);
  max-width: 28rem;
}

.fleet__others {
  margin: 0;
  padding-left: var(--ds-space-4);
}
</style>
