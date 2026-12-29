<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, ref } from 'vue'

import { getGameServers, type GameServer, type GameServers } from '@/api/dashboard'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { Breadcrumbs, DataTable, PageHeader, StatusBadge, ViewState } from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'
import { usePolling } from '@/composables/usePolling'
import {
  GAME_SERVERS_POLL_MS,
  RELEASE_STATUS_LABELS,
  heartbeatAge,
  isStaleHeartbeat,
  releaseStatusKind,
  reported,
} from '@/dashboard/gameservers'

/**
 * Which release each running game server has installed.
 *
 * Game servers poll Patch and Config on their own clock, so the only way to know
 * whether one has picked up the newest release is for it to say so on its
 * heartbeat. This page shows what each reports next to the channel head the
 * Dashboard read from ops, with a chip that says whether the two agree:
 *
 *   Current  it reports the head docs release and has nothing staged
 *   Behind   it reports another release, or has one downloaded but not installed
 *   Unknown  it reports nothing (an older server, or one that just restarted), or
 *            the head could not be read to compare with
 *
 * "Not reported" is words, never a blank or a zero. `docs_release_id` is the authoritative installed-release
 * indicator; the config release is optional, so an empty one is a dash with a tooltip. The page polls every ten
 * seconds with the visibility-aware poller, so a background tab costs nothing and
 * leaving the page aborts the request in flight.
 */

const data = ref<GameServers | null>(null)
const loading = ref(true)
const failure = ref<FailureMessage | null>(null)

const columns: DataTableColumn[] = [
  { key: 'serverId', label: 'Server', mono: true },
  { key: 'internalAddr', label: 'Address', mono: true },
  { key: 'state', label: 'State' },
  { key: 'players', label: 'Players', align: 'end' },
  { key: 'build', label: 'Build', mono: true },
  { key: 'configRelease', label: 'Config release', mono: true },
  { key: 'docs', label: 'Docs release (installed / staged)', mono: true },
  { key: 'heartbeat', label: 'Last heartbeat' },
  { key: 'status', label: 'Release' },
]

const servers = computed<GameServer[]>(() => data.value?.servers ?? [])
const degraded = computed(() => data.value?.degraded ?? [])

async function load(signal?: AbortSignal): Promise<void> {
  try {
    const next = await getGameServers(signal)
    if (signal?.aborted) return
    data.value = next
    failure.value = null
  } catch (error) {
    // An abort is the page hiding or leaving, not a failure to describe.
    if (signal?.aborted) return
    failure.value = describeFailure(error)
  } finally {
    if (!signal?.aborted) loading.value = false
  }
}

usePolling({ fn: load, intervalMs: GAME_SERVERS_POLL_MS })

function refresh(): void {
  loading.value = true
  failure.value = null
  void load()
}

function stagedLabel(server: GameServer): string {
  return server.docsStagedReleaseId === null || server.docsStagedReleaseId === ''
    ? 'none staged'
    : server.docsStagedReleaseId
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
      <div class="ds-page" data-testid="gameservers-page">
        <PageHeader title="Game servers">
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <IonButton fill="clear" :disabled="loading" @click="refresh">Refresh</IonButton>
          </template>
        </PageHeader>

        <p v-if="data !== null" class="gs__head" data-testid="gameservers-head">
          <template v-if="data.headReleaseId !== null">
            The {{ data.headChannel }} channel is at docs release
            <code>{{ data.headReleaseId }}</code
            >.
          </template>
          <template v-else>
            The {{ data.headChannel }} channel's release could not be read, so servers cannot be
            compared with it.
          </template>
        </p>

        <p
          v-if="degraded.length > 0"
          class="gs__degraded"
          role="status"
          data-testid="gameservers-degraded"
        >
          The {{ degraded.join(', ') }} service could not be read: release statuses may read
          Unknown.
        </p>

        <ViewState
          :loading="loading"
          :failure="failure"
          :empty="servers.length === 0"
          loading-label="Loading the game servers..."
          empty-title="No game servers"
          empty-detail="No game server is registered with the allocator right now."
          @retry="refresh"
        >
          <DataTable :columns="columns" :rows="servers" row-key="serverId">
            <template #cell-players="{ row }">
              {{ row.playersConnected }} / {{ row.capacity }}
            </template>
            <template #cell-build="{ row }">
              <span :class="{ gs__missing: row.build === null }">{{ reported(row.build) }}</span>
            </template>
            <template #cell-configRelease="{ row }">
              <span
                v-if="row.configRelease === null || row.configRelease === ''"
                class="gs__missing"
                title="not reported by this server"
                data-testid="gameserver-config-release-empty"
                >—</span
              >
              <span v-else>{{ row.configRelease }}</span>
            </template>
            <template #cell-docs="{ row }">
              <span v-if="row.docsReleaseId === null" class="gs__missing">Not reported</span>
              <span v-else
                >{{ row.docsReleaseId }} /
                <span :class="{ gs__missing: stagedLabel(row) === 'none staged' }">{{
                  stagedLabel(row)
                }}</span></span
              >
            </template>
            <template #cell-heartbeat="{ row }">
              <time
                :datetime="row.lastHeartbeat"
                :class="{ gs__stale: isStaleHeartbeat(row.heartbeatAgeSeconds) }"
                data-testid="gameserver-heartbeat"
                >{{ heartbeatAge(row.heartbeatAgeSeconds) }}</time
              >
            </template>
            <template #cell-status="{ row }">
              <StatusBadge
                :status="releaseStatusKind(row.releaseStatus)"
                small
                :data-testid="`gameserver-status-${row.serverId}`"
              >
                {{ RELEASE_STATUS_LABELS[row.releaseStatus] }}
              </StatusBadge>
            </template>
          </DataTable>
        </ViewState>
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.gs__head {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-4);
}

.gs__degraded {
  background: var(--ds-warn-soft);
  border: 1px solid var(--ds-warn);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-4);
  padding: var(--ds-space-2) var(--ds-space-3);
}

.gs__missing {
  color: var(--ds-text-muted);
  font-style: italic;
}

.gs__stale {
  color: var(--ds-warn);
  font-weight: 600;
}
</style>
