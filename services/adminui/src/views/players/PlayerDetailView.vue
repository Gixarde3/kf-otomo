<script setup lang="ts">
import { useRouteParam } from '@/composables/useRouteParam'
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'

import {
  getEconomyPlayer,
  getEntitlements,
  getLedger,
  getPlayerPurchases,
  LEDGER_MAX,
  LEDGER_STEP,
  listRewardClasses,
  type PurchaseAction,
  type StaffPurchase,
  type TrackState,
} from '@/api/economy'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { getPlayer, getTimeline, playerTag, type TimelineEvent } from '@/api/players'
import { hasRoleAtLeast } from '@/auth/roles'
import {
  Breadcrumbs,
  CopyableId,
  DataTable,
  EmptyState,
  Grid,
  PageHeader,
  Panel,
  StatTile,
  StatusBadge,
  ViewState,
} from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'
import EntitlementList from '@/players/EntitlementList.vue'
import {
  formatAmount,
  formatDelta,
  formatTime,
  presenceKind,
  presenceLabel,
  timelineLabel,
  timelineSummary,
} from '@/players/format'
import DisbandPartyDialog from '@/players/DisbandPartyDialog.vue'
import GrantDialog from '@/players/GrantDialog.vue'
import ItemAttrs from '@/players/ItemAttrs.vue'
import PlayerDataPanel from '@/players/PlayerDataPanel.vue'
import PurchaseActionDialog from '@/players/PurchaseActionDialog.vue'
import PurchaseList from '@/players/PurchaseList.vue'
import { amountsText } from '@/players/purchases'
import { useLoader } from '@/players/useLoader'
import { useSessionStore } from '@/stores/session'

/**
 * One player, in the manner of Nakama's account page: who they are up top, then the
 * facts a support request needs in tabs.
 *
 *   Profile   Session's detail: name#tag, id, presence, party, and the player's export and
 *             erasure requests (design/41), with Export and Erase for an admin
 *   Timeline  Session's recent events for the player
 *   Economy   Economy's wallet, inventory and tracks, in one call; an item's attributes
 *             are rendered from the instance's declared set, not from names baked in here
 *   Entitlements  the rewards owed to the player, open ones first, claimed on request
 *   Purchases the player's store purchases with their audit trail and any debt, and the
 *             staff Refund and Regrant on each
 *   Ledger    the money journal, newest first
 *
 * Each tab loads on first view and has its own states, so a failing ledger does not
 * take the profile with it, and a 403 on one is that tab's refusal and nothing else.
 *
 * Grant is a `live_ops` act. Below that role the button is shown disabled with the
 * reason beside it, rather than missing: an operator who cannot find the control asks
 * where it went. The role check is presentation; Economy's gateway route refuses a
 * lower role regardless.
 *
 * Refund and Regrant on a purchase are `live_ops` acts too, but they belong to a row, not to
 * the page: below that role the rows are drawn without them and the panel says why once,
 * rather than every row carrying two disabled buttons.
 */

const TABS = [
  { id: 'profile', label: 'Profile' },
  { id: 'timeline', label: 'Timeline' },
  { id: 'economy', label: 'Economy' },
  { id: 'entitlements', label: 'Entitlements' },
  { id: 'purchases', label: 'Purchases' },
  { id: 'ledger', label: 'Ledger' },
] as const
type TabId = (typeof TABS)[number]['id']

const route = useRoute()
const router = useRouter()
const session = useSessionStore()

// Pinned to the last player the route named (src/composables/useRouteParam.ts).
const playerId = useRouteParam('id')
const canGrant = computed(() => hasRoleAtLeast(session.roles, 'live_ops'))

const tab = computed<TabId>(() => {
  const asked = route.query.tab
  return TABS.find((candidate) => candidate.id === asked)?.id ?? 'profile'
})

function selectTab(id: TabId): void {
  void router.replace({ query: id === 'profile' ? {} : { tab: id } })
}

function onTabKeydown(event: KeyboardEvent, index: number): void {
  const delta = event.key === 'ArrowRight' ? 1 : event.key === 'ArrowLeft' ? -1 : 0
  if (delta === 0) return
  event.preventDefault()
  const next = TABS[(index + delta + TABS.length) % TABS.length]
  selectTab(next.id)
  document.getElementById(`player-tab-${next.id}`)?.focus()
}

/* Profile: also the page's identity, so its failure is the page's failure. */
const profile = useLoader((signal) => getPlayer(playerId.value, signal))

/** The player's `ext` as readable JSON, or null when nothing is written (`{}`). */
const extText = computed<string | null>(() => {
  const ext = profile.data.value?.ext
  if (ext === undefined || Object.keys(ext).length === 0) return null
  return JSON.stringify(ext, null, 2)
})

/** A sign-in method as staff read it (design/21): the known ones by name, any other as given. */
const METHOD_LABELS: Record<string, string> = { device: 'Device', steam: 'Steam', google: 'Google' }
function methodLabel(method: string): string {
  return METHOD_LABELS[method] ?? method
}
const title = computed(() =>
  profile.data.value === null ? 'Player' : playerTag(profile.data.value),
)
const updatedAt = ref<number | null>(null)

/* Timeline: the first page from the loader, older pages appended here. */
const timeline = useLoader((signal) => getTimeline(playerId.value, {}, signal))
const timelineEvents = ref<TimelineEvent[]>([])
const timelineCursor = ref<string | null>(null)
const timelineMore = ref(false)
const timelineMoreFailure = ref<FailureMessage | null>(null)

watch(timeline.data, (page) => {
  timelineEvents.value = page?.events ?? []
  timelineCursor.value = page?.nextCursor ?? null
})

async function loadOlderTimeline(): Promise<void> {
  if (timelineCursor.value === null || timelineMore.value) return
  timelineMore.value = true
  timelineMoreFailure.value = null
  try {
    const page = await getTimeline(playerId.value, { cursor: timelineCursor.value })
    timelineEvents.value = [...timelineEvents.value, ...page.events]
    timelineCursor.value = page.nextCursor
  } catch (error) {
    timelineMoreFailure.value = describeFailure(error)
  } finally {
    timelineMore.value = false
  }
}

/* Economy. */
const economy = useLoader((signal) => getEconomyPlayer(playerId.value, signal))

/* Entitlements: open rows by default; the claimed ones are a request, so a reload honours it. */
const showClaimed = ref(false)
const entitlements = useLoader((signal) =>
  getEntitlements(playerId.value, { includeClaimed: showClaimed.value }, signal),
)

function toggleClaimed(): void {
  showClaimed.value = !showClaimed.value
  void entitlements.load()
}

/* Purchases: the list, the player's debts, and the staff refund and regrant on a row. */
const purchases = useLoader((signal) => getPlayerPurchases(playerId.value, signal))
const purchaseAction = ref<PurchaseAction>('refund')
const purchaseTarget = ref<StaffPurchase | null>(null)
const purchaseOpen = ref(false)

function openPurchaseAction(action: PurchaseAction, purchase: StaffPurchase): void {
  if (!canGrant.value) return
  purchaseAction.value = action
  purchaseTarget.value = purchase
  purchaseOpen.value = true
}

function onPurchaseDone(): void {
  // The row's state, its events and the debts all changed: read them again, and the wallet
  // and journal a reversal or a regrant moved, where they are already loaded.
  void purchases.load()
  if (economy.started.value) void economy.load()
  if (ledger.started.value) {
    ledgerLimit.value = LEDGER_STEP
    void ledger.load()
  }
}

/* Ledger: Economy takes a limit and no cursor, so older rows are a larger limit. */
const ledgerLimit = ref(LEDGER_STEP)
const ledger = useLoader((signal) => getLedger(playerId.value, ledgerLimit.value, signal))
const ledgerHasMore = computed(
  () => (ledger.data.value?.length ?? 0) >= ledgerLimit.value && ledgerLimit.value < LEDGER_MAX,
)
const ledgerAtCeiling = computed(
  () => ledgerLimit.value >= LEDGER_MAX && (ledger.data.value?.length ?? 0) >= LEDGER_MAX,
)

function loadOlderLedger(): void {
  ledgerLimit.value = Math.min(LEDGER_MAX, ledgerLimit.value + LEDGER_STEP)
  void ledger.load()
}

function ensureTab(id: TabId): void {
  if (id === 'timeline' && !timeline.started.value) void timeline.load()
  if (id === 'economy' && !economy.started.value) void economy.load()
  // The wallet view shows the newest ledger entries beside it, so it needs them too.
  if (id === 'economy' && !ledger.started.value) void ledger.load()
  if (id === 'entitlements' && !entitlements.started.value) void entitlements.load()
  if (id === 'purchases' && !purchases.started.value) void purchases.load()
  if (id === 'ledger' && !ledger.started.value) void ledger.load()
}

watch(tab, ensureTab)

function loadProfile(): Promise<void> {
  return profile.load().then(() => {
    updatedAt.value = Date.now()
  })
}

function refreshAll(): void {
  void loadProfile()
  if (timeline.started.value) void timeline.load()
  if (economy.started.value) void economy.load()
  if (entitlements.started.value) void entitlements.load()
  if (purchases.started.value) void purchases.load()
  if (ledger.started.value) {
    ledgerLimit.value = LEDGER_STEP
    void ledger.load()
  }
}

/* A different player in the same page instance: nothing of the last one may remain. */
watch(playerId, () => {
  timeline.started.value = false
  economy.started.value = false
  entitlements.started.value = false
  purchases.started.value = false
  ledger.started.value = false
  timeline.data.value = null
  economy.data.value = null
  entitlements.data.value = null
  showClaimed.value = false
  purchases.data.value = null
  purchaseOpen.value = false
  purchaseTarget.value = null
  ledger.data.value = null
  ledgerLimit.value = LEDGER_STEP
  void loadProfile()
  ensureTab(tab.value)
})

onMounted(() => {
  void loadProfile()
  ensureTab(tab.value)
})

/* Grant. */
const grantOpen = ref(false)
const classes = ref<string[]>([])
let classesLoaded = false

async function openGrant(): Promise<void> {
  grantOpen.value = true
  // The button is on every tab, but the "before" of a grant is the wallet, which only the
  // Economy tab used to read. Read it now so the review and the result can show it.
  if (!economy.started.value) void economy.load()
  if (classesLoaded) return
  classesLoaded = true
  classes.value = await listRewardClasses()
}

/** How many ledger entries the wallet view shows before sending the reader to the Ledger tab. */
const RECENT_LEDGER = 5
const recentLedger = computed(() => (ledger.data.value ?? []).slice(0, RECENT_LEDGER))

function showLedger(): void {
  grantOpen.value = false
  selectTab('ledger')
}

function onGranted(): void {
  // The wallet is what the person came to change: refresh it, and the journal that
  // explains it, now rather than when the tab is next opened.
  void economy.load()
  if (entitlements.started.value) void entitlements.load()
  if (ledger.started.value) {
    ledgerLimit.value = LEDGER_STEP
    void ledger.load()
  }
}

/* Force-disband: a live_ops act on the party this player is in. */
const disbandOpen = ref(false)

function onDisbanded(): void {
  // The party is gone, and the timeline records it: read both again now, not when next opened.
  void loadProfile()
  if (timeline.started.value) void timeline.load()
}

/* Table definitions. */
const timelineColumns: DataTableColumn[] = [
  { key: 'at', label: 'Time' },
  { key: 'kind', label: 'Event' },
  { key: 'detail', label: 'Detail' },
]

const itemColumns: DataTableColumn[] = [
  { key: 'item', label: 'Item', mono: true },
  { key: 'qty', label: 'Quantity', align: 'end' },
  { key: 'attrs', label: 'State' },
  { key: 'acquiredAt', label: 'Acquired' },
]

/**
 * A row of the inventory is an item and, for a copy of an instanced item, its ref: a player
 * may hold several copies of one item, and keying by the item alone made them one row.
 */
function itemRowKey(row: { item: string; uniqueRef: string }): string {
  return `${row.item}|${row.uniqueRef}`
}

const ledgerColumns: DataTableColumn[] = [
  { key: 'createdAt', label: 'Time' },
  { key: 'currency', label: 'Currency', mono: true },
  { key: 'delta', label: 'Change', align: 'end' },
  { key: 'reason', label: 'Reason' },
  { key: 'ref', label: 'Reference' },
]

function stepState(step: TrackState['steps'][number]): {
  kind: 'ok' | 'info' | 'neutral'
  label: string
} {
  if (step.claimed) return { kind: 'ok', label: 'Claimed' }
  if (step.claimable) return { kind: 'info', label: 'Claimable' }
  if (step.reached) return { kind: 'info', label: 'Reached' }
  return { kind: 'neutral', label: 'Not reached' }
}

function eventKey(event: TimelineEvent): string {
  return `${event.at}|${event.kind}|${event.detail.matchId}|${event.detail.partyId}|${event.detail.status}`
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
      <div class="ds-page" data-testid="player-page">
        <PageHeader :title="title" :subtitle="playerId" :updated-at="updatedAt">
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <IonButton fill="clear" :disabled="profile.loading.value" @click="refreshAll">
              Refresh
            </IonButton>
            <IonButton
              :disabled="!canGrant || profile.data.value === null"
              :title="canGrant ? undefined : 'Granting needs the live_ops role.'"
              data-testid="grant-open"
              @click="openGrant"
            >
              Grant reward
            </IonButton>
            <IonButton
              fill="outline"
              :disabled="!canGrant || profile.data.value === null"
              :title="
                canGrant
                  ? 'Put a gift with a note in their in-game gift box'
                  : 'Sending a gift needs the live_ops role.'
              "
              data-testid="gift-open"
              @click="router.push({ path: '/economy/gifts', query: { players: playerId } })"
            >
              Send a gift
            </IonButton>
          </template>
        </PageHeader>

        <p v-if="!canGrant" class="player__note" data-testid="grant-role-note">
          You can read this player but not grant them anything. Granting needs the
          <code>live_ops</code> role.
        </p>

        <ViewState
          :loading="profile.loading.value && profile.data.value === null"
          :failure="profile.failure.value"
          loading-label="Loading the player..."
          @retry="loadProfile"
        >
          <div class="player__tabs" role="tablist" aria-label="Player sections">
            <button
              v-for="(candidate, index) in TABS"
              :id="`player-tab-${candidate.id}`"
              :key="candidate.id"
              type="button"
              role="tab"
              class="player__tab"
              :class="{ 'player__tab--active': tab === candidate.id }"
              :aria-selected="tab === candidate.id"
              :aria-controls="`player-panel-${candidate.id}`"
              :tabindex="tab === candidate.id ? 0 : -1"
              :data-testid="`player-tab-${candidate.id}`"
              @click="selectTab(candidate.id)"
              @keydown="onTabKeydown($event, index)"
            >
              {{ candidate.label }}
            </button>
          </div>

          <!-- Profile -->
          <section
            v-if="tab === 'profile' && profile.data.value !== null"
            id="player-panel-profile"
            role="tabpanel"
            aria-labelledby="player-tab-profile"
            class="player__panel"
            data-testid="panel-profile"
          >
            <Panel title="Account">
              <dl class="player__facts">
                <dt>Display name</dt>
                <dd data-testid="profile-name">{{ playerTag(profile.data.value) }}</dd>
                <dt>Player id</dt>
                <dd><CopyableId :value="profile.data.value.id" label="player id" /></dd>
                <dt>Status</dt>
                <dd>
                  <StatusBadge :status="presenceKind(profile.data.value.status)" small>
                    {{ presenceLabel(profile.data.value.status) }}
                  </StatusBadge>
                </dd>
                <dt>Last seen</dt>
                <dd>
                  <time
                    v-if="profile.data.value.lastSeenAt !== null"
                    :datetime="profile.data.value.lastSeenAt"
                  >
                    {{ formatTime(profile.data.value.lastSeenAt) }}
                  </time>
                  <span v-else class="player__muted">Not online now</span>
                </dd>
                <dt>Created</dt>
                <dd>
                  <time
                    v-if="profile.data.value.createdAt !== ''"
                    :datetime="profile.data.value.createdAt"
                    data-testid="profile-created"
                  >
                    {{ formatTime(profile.data.value.createdAt) }}
                  </time>
                  <span v-else class="player__muted">Not reported</span>
                </dd>
                <dt>Name changed</dt>
                <dd>
                  <time
                    v-if="profile.data.value.nameChangedAt !== null"
                    :datetime="profile.data.value.nameChangedAt"
                    data-testid="profile-name-changed"
                  >
                    {{ formatTime(profile.data.value.nameChangedAt) }}
                  </time>
                  <span v-else class="player__muted" data-testid="profile-name-changed">
                    Never renamed
                  </span>
                </dd>
                <dt>Session started</dt>
                <dd>
                  <time
                    v-if="profile.data.value.sessionStartedAt !== null"
                    :datetime="profile.data.value.sessionStartedAt"
                  >
                    {{ formatTime(profile.data.value.sessionStartedAt) }}
                  </time>
                  <span v-else class="player__muted">Not reported</span>
                </dd>
              </dl>
            </Panel>

            <Panel title="Linked accounts">
              <p
                v-if="profile.data.value.linkedAccounts === null"
                class="player__muted"
                data-testid="linked-unavailable"
              >
                Linked accounts are unavailable: Session could not ask Auth. The rest of the page is
                current.
              </p>
              <EmptyState
                v-else-if="profile.data.value.linkedAccounts.length === 0"
                title="Nothing linked"
                detail="This player has no sign-in methods on record."
              />
              <ul v-else class="player__members" data-testid="linked-accounts">
                <li
                  v-for="account in profile.data.value.linkedAccounts"
                  :key="account.method"
                  :data-testid="`linked-${account.method}`"
                >
                  <strong>{{ methodLabel(account.method) }}</strong>
                  <code v-if="account.displayHint !== null">{{ account.displayHint }}</code>
                  <span class="player__muted">
                    linked
                    <time :datetime="account.linkedAt">{{ formatTime(account.linkedAt) }}</time>
                    <template v-if="account.lastLoginAt !== null">
                      · last signed in
                      <time :datetime="account.lastLoginAt">{{
                        formatTime(account.lastLoginAt)
                      }}</time>
                    </template>
                  </span>
                </li>
              </ul>
            </Panel>

            <Panel title="Extension fields">
              <p v-if="extText === null" class="player__muted" data-testid="profile-ext-empty">
                No extension fields are set for this player.
              </p>
              <pre v-else class="player__ext" data-testid="profile-ext">{{ extText }}</pre>
            </Panel>

            <Panel title="Party">
              <EmptyState
                v-if="profile.data.value.party === null"
                title="Not in a party"
                detail="This player is not in a party right now."
              />
              <template v-else>
                <p class="player__party">
                  Party <code>{{ profile.data.value.party.id }}</code> ·
                  {{ profile.data.value.party.state }}
                </p>
                <ul class="player__members">
                  <li v-for="member in profile.data.value.party.members" :key="member.id">
                    <RouterLink :to="`/players/${encodeURIComponent(member.id)}`">
                      {{ playerTag(member) }}
                    </RouterLink>
                    <StatusBadge :status="presenceKind(member.status)" small>
                      {{ presenceLabel(member.status) }}
                    </StatusBadge>
                  </li>
                </ul>
                <div class="player__party-actions">
                  <IonButton
                    color="danger"
                    fill="outline"
                    size="small"
                    :disabled="!canGrant"
                    :title="canGrant ? undefined : 'Disbanding a party needs the live_ops role.'"
                    data-testid="disband-open"
                    @click="disbandOpen = true"
                  >
                    Disband party
                  </IonButton>
                  <span v-if="!canGrant" class="player__muted" data-testid="disband-role-note">
                    Disbanding a party needs the live_ops role.
                  </span>
                </div>
              </template>
            </Panel>

            <PlayerDataPanel :player-id="playerId" :label="title" />
          </section>

          <!-- Timeline -->
          <section
            v-else-if="tab === 'timeline'"
            id="player-panel-timeline"
            role="tabpanel"
            aria-labelledby="player-tab-timeline"
            class="player__panel"
            data-testid="panel-timeline"
          >
            <ViewState
              :loading="timeline.loading.value"
              :failure="timeline.failure.value"
              :empty="timeline.data.value !== null && timelineEvents.length === 0"
              loading-label="Loading the timeline..."
              empty-title="Nothing recent"
              empty-detail="The timeline is read from the player's live event stream, which keeps their last 100 events and is empty ten minutes after the last one."
              @retry="timeline.load"
            >
              <DataTable :columns="timelineColumns" :rows="timelineEvents" :row-key="eventKey">
                <template #cell-at="{ row }">
                  <time :datetime="row.at">{{ formatTime(row.at) }}</time>
                </template>
                <template #cell-kind="{ row }">{{ timelineLabel(row.kind) }}</template>
                <template #cell-detail="{ row }">{{ timelineSummary(row.detail) }}</template>
              </DataTable>
              <div v-if="timelineCursor !== null" class="player__more">
                <IonButton fill="outline" :disabled="timelineMore" @click="loadOlderTimeline">
                  {{ timelineMore ? 'Loading...' : 'Load older' }}
                </IonButton>
                <span v-if="timelineMoreFailure" class="player__muted" role="alert">
                  {{ timelineMoreFailure.summary }}
                </span>
              </div>
            </ViewState>
          </section>

          <!-- Economy -->
          <section
            v-else-if="tab === 'economy'"
            id="player-panel-economy"
            role="tabpanel"
            aria-labelledby="player-tab-economy"
            class="player__panel"
            data-testid="panel-economy"
          >
            <ViewState
              :loading="economy.loading.value && economy.data.value === null"
              :failure="economy.failure.value"
              loading-label="Loading the wallet and inventory..."
              @retry="economy.load"
            >
              <template v-if="economy.data.value !== null">
                <Panel title="Wallet">
                  <EmptyState
                    v-if="economy.data.value.balances.length === 0"
                    title="No wallet yet"
                    detail="This player has never held any currency."
                  />
                  <Grid v-else :min="180" :gap="3" data-testid="wallet">
                    <StatTile
                      v-for="balance in economy.data.value.balances"
                      :key="balance.currency"
                      :label="balance.currency"
                      :value="formatAmount(balance.balance)"
                      unit="minor units"
                    />
                  </Grid>
                </Panel>

                <Panel title="Recent ledger entries" :padding="false" data-testid="recent-ledger">
                  <ViewState
                    :loading="ledger.loading.value && ledger.data.value === null"
                    :failure="ledger.failure.value"
                    :empty="ledger.data.value !== null && ledger.data.value.length === 0"
                    loading-label="Loading the ledger..."
                    empty-title="No ledger entries"
                    empty-detail="No money has moved for this player."
                    @retry="ledger.load"
                  >
                    <DataTable
                      v-if="ledger.data.value !== null"
                      :columns="ledgerColumns"
                      :rows="recentLedger"
                      row-key="id"
                    >
                      <template #cell-createdAt="{ row }">
                        <time :datetime="row.createdAt">{{ formatTime(row.createdAt) }}</time>
                      </template>
                      <template #cell-delta="{ row }">
                        <span :class="row.delta < 0 ? 'player__neg' : 'player__pos'">
                          {{ formatDelta(row.delta) }}
                        </span>
                      </template>
                      <template #cell-ref="{ row }">
                        <span v-if="row.ref === ''" class="player__muted">None</span>
                        <span v-else>{{ row.ref }}</span>
                      </template>
                    </DataTable>
                    <div class="player__more">
                      <IonButton
                        fill="outline"
                        size="small"
                        data-testid="recent-ledger-all"
                        @click="selectTab('ledger')"
                      >
                        See the whole ledger
                      </IonButton>
                    </div>
                  </ViewState>
                </Panel>

                <Panel title="Inventory" :padding="false">
                  <DataTable
                    :columns="itemColumns"
                    :rows="economy.data.value.items"
                    :row-key="itemRowKey"
                  >
                    <template #cell-item="{ row }">
                      {{ row.item }}
                      <span v-if="row.uniqueRef" class="player__muted" data-testid="item-ref">
                        copy {{ row.uniqueRef }}
                      </span>
                    </template>
                    <template #cell-qty="{ row }">
                      {{ formatAmount(row.qty) }}
                      <span v-if="!row.stackable" class="player__muted">(single)</span>
                    </template>
                    <template #cell-attrs="{ row }">
                      <ItemAttrs :attrs="row.attrs" :declared="economy.data.value.itemAttrs" />
                    </template>
                    <template #cell-acquiredAt="{ row }">{{ formatTime(row.acquiredAt) }}</template>
                    <template #empty>This player owns no items.</template>
                  </DataTable>
                </Panel>

                <Panel title="Tracks and progress">
                  <EmptyState
                    v-if="economy.data.value.tracks.length === 0"
                    title="No tracks"
                    detail="No task track applies to this player yet."
                  />
                  <ul v-else class="player__tracks">
                    <li
                      v-for="track in economy.data.value.tracks"
                      :key="`${track.id}|${track.period}`"
                      class="player__track"
                    >
                      <div class="player__track-head">
                        <strong>{{ track.id }}</strong>
                        <span class="player__muted">
                          {{ track.period }} · {{ track.mode }}
                          <template v-if="track.repeat">
                            · repeats ({{ track.repetition }} done)
                          </template>
                        </span>
                      </div>
                      <p class="player__track-value">
                        {{ formatAmount(track.value) }}
                        <span class="player__muted">now · best {{ formatAmount(track.best) }}</span>
                      </p>
                      <ol class="player__steps">
                        <li v-for="step in track.steps" :key="step.step">
                          <span>
                            Step {{ step.step }}: {{ formatAmount(step.target) }}
                            <span class="player__muted">→ {{ step.class }}</span>
                          </span>
                          <StatusBadge :status="stepState(step).kind" small>
                            {{ stepState(step).label }}
                          </StatusBadge>
                        </li>
                      </ol>
                    </li>
                  </ul>
                </Panel>
              </template>
            </ViewState>
          </section>

          <!-- Entitlements -->
          <section
            v-else-if="tab === 'entitlements'"
            id="player-panel-entitlements"
            role="tabpanel"
            aria-labelledby="player-tab-entitlements"
            class="player__panel"
            data-testid="panel-entitlements"
          >
            <div class="player__more player__more--top">
              <IonButton
                fill="outline"
                size="small"
                :disabled="entitlements.loading.value"
                :aria-pressed="showClaimed"
                data-testid="entitlements-toggle"
                @click="toggleClaimed"
              >
                {{ showClaimed ? 'Hide claimed' : 'Show claimed' }}
              </IonButton>
              <span class="player__muted">
                {{ showClaimed ? 'Open rows first, then claimed.' : 'Open rows only.' }}
              </span>
            </div>
            <ViewState
              :loading="entitlements.loading.value && entitlements.data.value === null"
              :failure="entitlements.failure.value"
              :empty="entitlements.data.value !== null && entitlements.data.value.length === 0"
              loading-label="Loading the entitlements..."
              :empty-title="showClaimed ? 'No entitlements' : 'Nothing owed'"
              :empty-detail="
                showClaimed
                  ? 'No reward has ever been recorded for this player.'
                  : 'No reward is waiting for this player. Show claimed to see the ones already paid.'
              "
              @retry="entitlements.load"
            >
              <Panel v-if="entitlements.data.value !== null" title="Entitlements">
                <EntitlementList :rows="entitlements.data.value" />
              </Panel>
            </ViewState>
          </section>

          <!-- Purchases -->
          <section
            v-else-if="tab === 'purchases'"
            id="player-panel-purchases"
            role="tabpanel"
            aria-labelledby="player-tab-purchases"
            class="player__panel"
            data-testid="panel-purchases"
          >
            <p v-if="!canGrant" class="player__muted" data-testid="purchase-role-note">
              Refunding or regranting a purchase needs the <code>live_ops</code> role.
            </p>
            <ViewState
              :loading="purchases.loading.value && purchases.data.value === null"
              :failure="purchases.failure.value"
              :empty="
                purchases.data.value !== null &&
                purchases.data.value.purchases.length === 0 &&
                purchases.data.value.debts.length === 0
              "
              loading-label="Loading the purchases..."
              empty-title="No purchases"
              empty-detail="This player has not bought anything at a store."
              @retry="purchases.load"
            >
              <template v-if="purchases.data.value !== null">
                <Panel
                  v-if="purchases.data.value.debts.length > 0"
                  title="Owed"
                  data-testid="purchase-debts"
                >
                  <p class="player__muted">
                    What reversed purchases could not take back and the policy recorded as a debt.
                  </p>
                  <p class="player__track-value">{{ amountsText(purchases.data.value.debts) }}</p>
                </Panel>
                <Panel title="Purchases">
                  <EmptyState
                    v-if="purchases.data.value.purchases.length === 0"
                    title="No purchases"
                    detail="This player has not bought anything at a store."
                  />
                  <PurchaseList
                    v-else
                    :rows="purchases.data.value.purchases"
                    :can-act="canGrant"
                    @act="openPurchaseAction"
                  />
                </Panel>
              </template>
            </ViewState>
          </section>
          <!-- Ledger -->
          <section
            v-else-if="tab === 'ledger'"
            id="player-panel-ledger"
            role="tabpanel"
            aria-labelledby="player-tab-ledger"
            class="player__panel"
            data-testid="panel-ledger"
          >
            <ViewState
              :loading="ledger.loading.value && ledger.data.value === null"
              :failure="ledger.failure.value"
              :empty="ledger.data.value !== null && ledger.data.value.length === 0"
              loading-label="Loading the ledger..."
              empty-title="No ledger entries"
              empty-detail="No money has moved for this player."
              @retry="ledger.load"
            >
              <DataTable
                v-if="ledger.data.value !== null"
                :columns="ledgerColumns"
                :rows="ledger.data.value"
                row-key="id"
                :loading="ledger.loading.value"
              >
                <template #cell-createdAt="{ row }">
                  <time :datetime="row.createdAt">{{ formatTime(row.createdAt) }}</time>
                </template>
                <template #cell-delta="{ row }">
                  <span :class="row.delta < 0 ? 'player__neg' : 'player__pos'">
                    {{ formatDelta(row.delta) }}
                  </span>
                </template>
                <template #cell-ref="{ row }">
                  <span v-if="row.ref === ''" class="player__muted">None</span>
                  <span v-else>{{ row.ref }}</span>
                </template>
              </DataTable>
              <div class="player__more">
                <IonButton
                  v-if="ledgerHasMore"
                  fill="outline"
                  :disabled="ledger.loading.value"
                  data-testid="ledger-more"
                  @click="loadOlderLedger"
                >
                  Load older entries
                </IonButton>
                <span class="player__muted" data-testid="ledger-count">
                  Showing the newest {{ ledger.data.value?.length ?? 0 }} entries.
                </span>
                <span v-if="ledgerAtCeiling" class="player__muted">
                  That is the most the ledger route returns.
                </span>
              </div>
            </ViewState>
          </section>
        </ViewState>

        <GrantDialog
          :open="grantOpen"
          :player-id="playerId"
          :player-label="title"
          :classes="classes"
          :balances="economy.data.value?.balances ?? null"
          @close="grantOpen = false"
          @granted="onGranted"
          @ledger="showLedger"
        />

        <PurchaseActionDialog
          v-if="canGrant"
          :open="purchaseOpen"
          :action="purchaseAction"
          :purchase="purchaseTarget"
          :player-label="title"
          @close="purchaseOpen = false"
          @done="onPurchaseDone"
        />
        <DisbandPartyDialog
          v-if="canGrant"
          :open="disbandOpen"
          :player-id="playerId"
          @close="disbandOpen = false"
          @disbanded="onDisbanded"
        />
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.player__note {
  color: var(--ds-text-muted);
  margin: 0 0 var(--ds-space-4);
}

.player__tabs {
  border-bottom: 1px solid var(--ds-border);
  display: flex;
  gap: var(--ds-space-1);
  margin-bottom: var(--ds-space-4);
  overflow-x: auto;
}

.player__tab {
  background: none;
  border: 0;
  border-bottom: 2px solid transparent;
  color: var(--ds-text-muted);
  cursor: pointer;
  font: inherit;
  font-weight: 600;
  margin-bottom: -1px;
  padding: var(--ds-space-2) var(--ds-space-4);
}

.player__tab:hover {
  color: var(--ds-text);
}

.player__tab--active {
  border-bottom-color: var(--ds-accent);
  color: var(--ds-text);
}

.player__tab:focus-visible {
  box-shadow: var(--ds-focus-ring);
  outline: none;
}

.player__panel {
  display: grid;
  gap: var(--ds-space-4);
}

.player__facts {
  display: grid;
  gap: var(--ds-space-2) var(--ds-space-5);
  grid-template-columns: max-content 1fr;
  margin: 0 0 var(--ds-space-3);
}

.player__facts dt {
  color: var(--ds-text-muted);
}

.player__facts dd {
  margin: 0;
}

.player__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.player__ext {
  font-family: var(--ds-font-mono, monospace);
  font-size: var(--ds-font-size-sm);
  margin: 0;
  overflow-x: auto;
  white-space: pre-wrap;
  word-break: break-word;
}

.player__party-actions {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3);
  margin-top: var(--ds-space-3);
}

.player__party {
  margin: 0 0 var(--ds-space-2);
}

.player__members,
.player__tracks,
.player__steps {
  list-style: none;
  margin: 0;
  padding: 0;
}

.player__members li {
  align-items: center;
  display: flex;
  gap: var(--ds-space-3);
  padding: var(--ds-space-1) 0;
}

.player__track {
  border-top: 1px solid var(--ds-border);
  padding: var(--ds-space-3) 0;
}

.player__track:first-child {
  border-top: 0;
  padding-top: 0;
}

.player__track-head {
  align-items: baseline;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3);
}

.player__track-value {
  font-size: var(--ds-font-size-lg);
  font-variant-numeric: tabular-nums;
  font-weight: 600;
  margin: var(--ds-space-1) 0;
}

.player__steps li {
  align-items: center;
  display: flex;
  gap: var(--ds-space-3);
  justify-content: space-between;
  padding: var(--ds-space-1) 0;
}

.player__more {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3);
  margin-top: var(--ds-space-3);
}

.player__more--top {
  margin-top: 0;
}

.player__pos {
  color: var(--ds-ok);
  font-variant-numeric: tabular-nums;
}

.player__neg {
  color: var(--ds-danger);
  font-variant-numeric: tabular-nums;
}
</style>
