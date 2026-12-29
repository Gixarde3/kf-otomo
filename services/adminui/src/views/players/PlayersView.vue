<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'

import { listPlayers, playerTag, PRESENCE_STATUSES, type PlayerRow } from '@/api/players'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { hasRoleAtLeast } from '@/auth/roles'
import {
  Breadcrumbs,
  CopyableId,
  DataTable,
  FormField,
  PageHeader,
  SelectInput,
  StatusBadge,
  TextInput,
  ViewState,
} from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'
import DisbandPartyDialog from '@/players/DisbandPartyDialog.vue'
import { formatTime, isPlayerId, presenceKind, presenceLabel } from '@/players/format'
import { useSessionStore } from '@/stores/session'

/**
 * Find a player: Session's list and search (`GET /api/admin/session/players`).
 *
 * The search is the API's own: `q` is a player id, a name with its tag after a hash sign, or the start of a name.
 * The status filter is applied by Session AFTER it reads a page, because presence lives
 * in Valkey, so a filtered page can be short or even empty while `next_cursor` is still
 * set. This page therefore keeps "Load more" visible whenever there is a cursor and says
 * so, rather than reading a short page as the end of the list.
 *
 * `q` and `status` are URL state, so a search can be linked and survives the back button.
 * A pasted player id goes straight to that player's page instead of searching for it.
 */

const route = useRoute()
const router = useRouter()
const session = useSessionStore()

/** The row menu offers what the role can do: everyone can open a player, `live_ops` can act. */
const canAct = computed(
  () => session.status === 'authenticated' && hasRoleAtLeast(session.roles, 'live_ops'),
)

/** The player whose party the open dialog is about, or null when it is closed. */
const disbandFor = ref<string | null>(null)

function queryString(value: unknown): string {
  return typeof value === 'string' ? value : ''
}

const applied = computed(() => ({
  q: queryString(route.query.q),
  status: queryString(route.query.status),
}))

const draftQuery = ref(applied.value.q)
const draftStatus = ref(applied.value.status)

const rows = ref<PlayerRow[]>([])
const cursor = ref<string | null>(null)
const loading = ref(true)
const loadingMore = ref(false)
const failure = ref<FailureMessage | null>(null)
const updatedAt = ref<number | null>(null)

let controller: AbortController | null = null

const columns = computed<DataTableColumn[]>(() => [
  { key: 'name', label: 'Player' },
  { key: 'status', label: 'Status' },
  { key: 'party', label: 'Party' },
  { key: 'lastSeenAt', label: 'Last seen' },
  { key: 'id', label: 'Id' },
  { key: 'actions', label: '', align: 'end' },
])

const filtered = computed(() => applied.value.q !== '' || applied.value.status !== '')

async function load(): Promise<void> {
  controller?.abort()
  const mine = new AbortController()
  controller = mine
  loading.value = true
  failure.value = null
  try {
    const page = await listPlayers(
      { q: applied.value.q, status: applied.value.status },
      mine.signal,
    )
    if (mine.signal.aborted) return
    rows.value = page.items
    cursor.value = page.nextCursor
    updatedAt.value = Date.now()
  } catch (error) {
    if (mine.signal.aborted) return
    failure.value = describeFailure(error)
    rows.value = []
    cursor.value = null
  } finally {
    if (controller === mine) loading.value = false
  }
}

async function loadMore(): Promise<void> {
  if (cursor.value === null || loadingMore.value) return
  const mine = controller
  loadingMore.value = true
  failure.value = null
  try {
    const page = await listPlayers({
      q: applied.value.q,
      status: applied.value.status,
      cursor: cursor.value,
    })
    // The search changed while this page was in flight: it belongs to the old one.
    if (controller !== mine) return
    rows.value = [...rows.value, ...page.items]
    cursor.value = page.nextCursor
  } catch (error) {
    if (controller !== mine) return
    failure.value = describeFailure(error)
  } finally {
    loadingMore.value = false
  }
}

function search(): void {
  const q = draftQuery.value.trim()
  // An id is not a search: it is an address.
  if (isPlayerId(q) && draftStatus.value === '') {
    void router.push(`/players/${encodeURIComponent(q)}`)
    return
  }
  const query: Record<string, string> = {}
  if (q !== '') query.q = q
  if (draftStatus.value !== '') query.status = draftStatus.value
  void router.replace({ query })
}

function clear(): void {
  draftQuery.value = ''
  draftStatus.value = ''
  void router.replace({ query: {} })
}

function open(row: PlayerRow): void {
  void router.push(`/players/${encodeURIComponent(row.id)}`)
}

watch(applied, () => {
  draftQuery.value = applied.value.q
  draftStatus.value = applied.value.status
  void load()
})

onMounted(load)
onBeforeUnmount(() => controller?.abort())

function rowKey(row: PlayerRow): string {
  return row.id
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
      <div class="ds-page" data-testid="players-page">
        <PageHeader
          title="Players"
          subtitle="Find a player by name, name and tag, or id."
          :updated-at="updatedAt"
        >
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <IonButton fill="clear" :disabled="loading" @click="load">Refresh</IonButton>
          </template>
        </PageHeader>

        <form class="players__search" role="search" @submit.prevent="search">
          <FormField
            v-slot="{ id }"
            label="Search"
            hint="A player id, a name with its #tag, or the start of a name."
          >
            <TextInput
              :id="id"
              v-model="draftQuery"
              placeholder="A name or a player id"
              autocomplete="off"
              data-testid="players-search"
            />
          </FormField>
          <FormField v-slot="{ id }" label="Status">
            <SelectInput :id="id" v-model="draftStatus" data-testid="players-status">
              <option value="">Any status</option>
              <option v-for="status in PRESENCE_STATUSES" :key="status" :value="status">
                {{ presenceLabel(status) }}
              </option>
            </SelectInput>
          </FormField>
          <div class="players__buttons">
            <IonButton type="submit" data-testid="players-submit">Search</IonButton>
            <IonButton v-if="filtered" fill="clear" color="medium" @click="clear">Clear</IonButton>
          </div>
        </form>

        <ViewState
          :loading="loading"
          :failure="failure"
          :empty="rows.length === 0 && cursor === null"
          loading-label="Loading players..."
          empty-title="No players found"
          :empty-detail="
            filtered
              ? 'Nothing matches this search. Check the spelling, or search by id.'
              : 'No player has signed in to this environment yet.'
          "
          @retry="load"
        >
          <p
            v-if="rows.length === 0"
            class="players__note"
            role="status"
            data-testid="players-short-page"
          >
            This page held no match after Session filtered by status, but there are more to look
            through.
          </p>
          <DataTable v-else :columns="columns" :rows="rows" :row-key="rowKey" @row-click="open">
            <template #cell-name="{ row }">
              <RouterLink
                class="players__name"
                :to="`/players/${encodeURIComponent(row.id)}`"
                data-testid="player-link"
                @click.stop
              >
                {{ playerTag(row) }}
              </RouterLink>
            </template>
            <template #cell-status="{ row }">
              <StatusBadge :status="presenceKind(row.status)" small>
                {{ presenceLabel(row.status) }}
              </StatusBadge>
            </template>
            <template #cell-party="{ row }">
              <StatusBadge v-if="row.partyId !== null" status="info" small :icon="false">
                In a party
              </StatusBadge>
              <span v-else class="players__muted">None</span>
            </template>
            <template #cell-lastSeenAt="{ row }">
              <time v-if="row.lastSeenAt !== null" :datetime="row.lastSeenAt">
                {{ formatTime(row.lastSeenAt) }}
              </time>
              <span v-else class="players__muted">Not online now</span>
            </template>
            <template #cell-id="{ row }">
              <span @click.stop><CopyableId :value="row.id" label="player id" /></span>
            </template>
            <template #cell-actions="{ row }">
              <span class="players__actions" @click.stop>
                <IonButton fill="clear" size="small" data-testid="player-open" @click="open(row)">
                  Open
                </IonButton>
                <IonButton
                  v-if="canAct && row.partyId !== null"
                  fill="clear"
                  size="small"
                  color="danger"
                  data-testid="player-disband"
                  @click="disbandFor = row.id"
                >
                  Disband party
                </IonButton>
              </span>
            </template>
          </DataTable>

          <div v-if="cursor !== null" class="players__more">
            <IonButton
              fill="outline"
              :disabled="loadingMore"
              data-testid="players-more"
              @click="loadMore"
            >
              {{ loadingMore ? 'Loading...' : 'Load more' }}
            </IonButton>
            <span v-if="applied.status !== ''" class="players__muted">
              Pages can be short when a status is chosen; keep loading to see the rest.
            </span>
          </div>
        </ViewState>

        <DisbandPartyDialog
          v-if="canAct"
          :open="disbandFor !== null"
          :player-id="disbandFor ?? ''"
          @close="disbandFor = null"
          @disbanded="load"
        />
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.players__search {
  align-items: end;
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: minmax(14rem, 28rem) minmax(10rem, 14rem) auto;
  margin-bottom: var(--ds-space-4);
}

@media (max-width: 720px) {
  .players__search {
    grid-template-columns: 1fr;
  }
}

.players__buttons {
  display: flex;
  gap: var(--ds-space-2);
}

.players__name {
  color: var(--ds-accent);
  font-weight: 600;
  text-decoration: none;
}

.players__name:hover {
  text-decoration: underline;
}

.players__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.players__actions {
  display: inline-flex;
  flex-wrap: wrap;
  justify-content: flex-end;
}

.players__note {
  color: var(--ds-text-muted);
  margin: 0 0 var(--ds-space-3);
}

.players__more {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3);
  margin-top: var(--ds-space-3);
}
</style>
