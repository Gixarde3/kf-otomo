<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onMounted, ref } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'

import {
  cancelCampaign,
  describeContents,
  getCampaign,
  getGiftOptions,
  listCampaigns,
  openedShare,
  type CampaignStatus,
  type GiftCampaign,
  type GiftKindOption,
} from '@/api/gifts'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { hasRoleAtLeast } from '@/auth/roles'
import {
  Breadcrumbs,
  CopyableId,
  DataTable,
  Dialog,
  EmptyState,
  FormField,
  PageHeader,
  Panel,
  StatusBadge,
  TextInput,
  ViewState,
} from '@/components/ui'
import type { DataTableColumn, StatusKind } from '@/components/ui'
import { useToast } from '@/composables/useToast'
import { formatRelative, formatTime } from '@/players/format'
import { preapproveNextChange } from '@/shell/mutationGate'
import { useLiveConfirm } from '@/shell/liveConfirm'
import { useSessionStore } from '@/stores/session'
import GiftCampaignDialog from '@/views/economy/GiftCampaignDialog.vue'
import GiftCard from '@/views/economy/GiftCard.vue'

/**
 * Gifts: rewards sent to players' in-game gift box (Economy's gift campaigns).
 *
 * One page for the whole job: what is being sent now and how far it has got (delivered, opened),
 * sending a new one to a list of players or to everyone, and cancelling one sent by mistake. A
 * viewer reads; the send and cancel buttons are shown to `live_ops` and up, and the gateway and
 * Economy refuse a lower role on their own.
 *
 * `?players=<id>,<id>` (from a player page's "Send a gift") opens the send dialog with those
 * players filled in.
 */

const session = useSessionStore()
const route = useRoute()
const router = useRouter()
const toast = useToast()
const { isLive, word: LIVE_WORD } = useLiveConfirm()

const canSend = computed(() => hasRoleAtLeast(session.roles, 'live_ops'))

const campaigns = ref<GiftCampaign[]>([])
const options = ref<GiftKindOption[]>([])
const includeEnded = ref(false)
const loading = ref(true)
const failure = ref<FailureMessage | null>(null)
const updatedAt = ref<number | null>(null)

const sendOpen = ref(false)
const initialPlayers = ref<string[]>([])

const detail = ref<GiftCampaign | null>(null)
const detailPlayers = ref<string[]>([])
const cancelReason = ref('')
const cancelTyped = ref('')
const cancelBusy = ref(false)
const cancelFailure = ref<FailureMessage | null>(null)

const columns: DataTableColumn[] = [
  { key: 'title', label: 'Gift' },
  { key: 'contents', label: 'Contents' },
  { key: 'audience', label: 'Who' },
  { key: 'window', label: 'Available' },
  { key: 'status', label: 'Status' },
  { key: 'progress', label: 'Delivered / opened', align: 'end' },
  { key: 'actions', label: '' },
]

async function load(): Promise<void> {
  loading.value = true
  failure.value = null
  try {
    const [rows, opts] = await Promise.all([
      listCampaigns({ includeEnded: includeEnded.value }),
      getGiftOptions(),
    ])
    campaigns.value = rows
    options.value = opts
    updatedAt.value = Date.now()
  } catch (error) {
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
}

const STATUS: Record<CampaignStatus, { label: string; kind: StatusKind }> = {
  scheduled: { label: 'Scheduled', kind: 'info' },
  open: { label: 'Sending', kind: 'ok' },
  ended: { label: 'Ended', kind: 'neutral' },
  cancelled: { label: 'Cancelled', kind: 'warn' },
}

function audienceLabel(c: GiftCampaign): string {
  return c.audience === 'all'
    ? c.eligibleBefore !== null
      ? 'Everyone already playing'
      : 'Everyone'
    : `${c.recipients.toLocaleString()} ${c.recipients === 1 ? 'player' : 'players'}`
}

function progress(c: GiftCampaign): string {
  const share = openedShare(c)
  const base = `${c.delivered.toLocaleString()} / ${c.opened.toLocaleString()}`
  return share === null ? base : `${base} (${share}%)`
}

function openSend(players: string[] = []): void {
  initialPlayers.value = players
  sendOpen.value = true
}

function onSent(c: GiftCampaign): void {
  sendOpen.value = false
  if (route.query.players !== undefined) void router.replace({ query: {} })
  campaigns.value = [c, ...campaigns.value.filter((row) => row.id !== c.id)]
  void showDetail(c)
}

async function showDetail(c: GiftCampaign): Promise<void> {
  detail.value = c
  detailPlayers.value = []
  cancelReason.value = ''
  cancelTyped.value = ''
  cancelFailure.value = null
  try {
    const read = await getCampaign(c.id)
    if (detail.value?.id === c.id) {
      detail.value = read.campaign
      detailPlayers.value = read.playerIds
    }
  } catch {
    // The row already shows the campaign; the recipients list is the only thing missing.
  }
}

const cancellable = computed(
  () =>
    detail.value !== null &&
    (detail.value.status === 'open' || detail.value.status === 'scheduled'),
)
const cancelReady = computed(
  () =>
    cancelReason.value.trim() !== '' &&
    (!isLive.value || cancelTyped.value.trim() === LIVE_WORD.value),
)

async function cancelSelected(): Promise<void> {
  const c = detail.value
  if (c === null || !cancelReady.value || cancelBusy.value) return
  cancelBusy.value = true
  cancelFailure.value = null
  try {
    if (isLive.value) preapproveNextChange()
    const updated = await cancelCampaign(c.id, cancelReason.value)
    detail.value = updated
    campaigns.value = campaigns.value.map((row) => (row.id === updated.id ? updated : row))
    toast.success(
      `Cancelled "${updated.title}". ${updated.withdrawn.toLocaleString()} unopened gifts were taken back.`,
    )
  } catch (error) {
    cancelFailure.value = describeFailure(error)
  } finally {
    cancelBusy.value = false
  }
}

async function toggleEnded(): Promise<void> {
  includeEnded.value = !includeEnded.value
  await load()
}

onMounted(async () => {
  await load()
  const raw = route.query.players
  const fromQuery = (Array.isArray(raw) ? raw.join(',') : (raw ?? ''))
    .split(',')
    .map((p) => p.trim())
    .filter((p) => p !== '')
  if (fromQuery.length > 0 && canSend.value) openSend(fromQuery)
})
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <IonMenuButton slot="start" />
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page" data-testid="gifts-page">
        <PageHeader
          title="Gifts"
          subtitle="Rewards in players' in-game gift box: for a list of players, or everyone (maintenance compensation)."
          :updated-at="updatedAt"
        >
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <IonButton
              fill="clear"
              :disabled="loading"
              data-testid="gifts-ended"
              @click="toggleEnded"
            >
              {{ includeEnded ? 'Hide ended' : 'Show ended' }}
            </IonButton>
            <IonButton fill="clear" :disabled="loading" @click="load">Refresh</IonButton>
            <IonButton
              v-if="canSend"
              :disabled="loading || options.length === 0"
              data-testid="gifts-send"
              @click="openSend()"
            >
              Send a gift
            </IonButton>
          </template>
        </PageHeader>

        <ViewState
          :loading="loading"
          :failure="failure"
          loading-label="Reading gift campaigns..."
          @retry="load"
        >
          <Panel v-if="options.length === 0" data-testid="gifts-no-kind">
            <p class="gifts__muted">
              No gift kind is configured. Declare an entitlement kind with
              <code>"player_claim": true</code> and its reward classes in
              <code>economy.rules</code>, publish it, and the send button appears here.
            </p>
          </Panel>

          <EmptyState
            v-if="campaigns.length === 0"
            title="No gifts are being sent"
            :detail="
              includeEnded
                ? 'No gift has been sent yet.'
                : 'Nothing is scheduled or open. Show ended to see past gifts.'
            "
            data-testid="gifts-empty"
          />

          <DataTable v-else :columns="columns" :rows="campaigns" row-key="id">
            <template #cell-title="{ row }">
              <button
                class="gifts__link"
                type="button"
                data-testid="gifts-row"
                @click="showDetail(row)"
              >
                {{ row.title }}
              </button>
              <div class="gifts__muted">
                by {{ row.createdBy }}, {{ formatRelative(row.createdAt) }}
              </div>
            </template>
            <template #cell-contents="{ row }">
              <span class="gifts__contents">{{ describeContents(row.contents) }}</span>
            </template>
            <template #cell-audience="{ row }">{{ audienceLabel(row) }}</template>
            <template #cell-window="{ row }">
              <div>{{ formatTime(row.startsAt) }}</div>
              <div class="gifts__muted">to {{ formatTime(row.endsAt) }}</div>
            </template>
            <template #cell-status="{ row }">
              <StatusBadge :status="STATUS[row.status as CampaignStatus].kind" small>
                {{ STATUS[row.status as CampaignStatus].label }}
              </StatusBadge>
            </template>
            <template #cell-progress="{ row }">
              <span class="gifts__num">{{ progress(row) }}</span>
            </template>
            <template #cell-actions="{ row }">
              <IonButton fill="clear" size="small" @click="showDetail(row)">Details</IonButton>
            </template>
          </DataTable>
        </ViewState>
      </div>

      <GiftCampaignDialog
        :open="sendOpen"
        :options="options"
        :initial-players="initialPlayers"
        @close="sendOpen = false"
        @sent="onSent"
      />

      <Dialog
        :open="detail !== null"
        :title="detail?.title ?? ''"
        :busy="cancelBusy"
        data-testid="gift-detail"
        @close="detail = null"
      >
        <template v-if="detail !== null">
          <GiftCard
            class="gifts__card"
            :title="detail.title"
            :message="detail.message"
            :contents="detail.contents"
            :expires-at="detail.status === 'cancelled' ? '' : detail.endsAt"
          />
          <dl class="gifts__facts">
            <div>
              <dt>Status</dt>
              <dd>
                <StatusBadge :status="STATUS[detail.status].kind" small>{{
                  STATUS[detail.status].label
                }}</StatusBadge>
              </dd>
            </div>
            <div>
              <dt>Contents</dt>
              <dd>
                <span class="gifts__mono">{{ detail.class }}</span
                >:
                {{ describeContents(detail.contents) }}
              </dd>
            </div>
            <div>
              <dt>Who</dt>
              <dd>{{ audienceLabel(detail) }}</dd>
            </div>
            <div>
              <dt>Available</dt>
              <dd>{{ formatTime(detail.startsAt) }} to {{ formatTime(detail.endsAt) }}</dd>
            </div>
            <div>
              <dt>Delivered</dt>
              <dd data-testid="gift-detail-delivered">
                {{ detail.delivered.toLocaleString() }} players,
                {{ detail.opened.toLocaleString() }} opened
                <template v-if="detail.withdrawn > 0"
                  >, {{ detail.withdrawn.toLocaleString() }} taken back</template
                >
              </dd>
            </div>
            <div>
              <dt>Sent by</dt>
              <dd>{{ detail.createdBy }}, {{ formatTime(detail.createdAt) }}</dd>
            </div>
            <div>
              <dt>Reason</dt>
              <dd>{{ detail.reason }}</dd>
            </div>
            <div v-if="detail.cancelledAt !== null">
              <dt>Cancelled</dt>
              <dd>
                {{ detail.cancelledBy }}, {{ formatTime(detail.cancelledAt) }}:
                {{ detail.cancelReason }}
              </dd>
            </div>
            <div>
              <dt>Campaign</dt>
              <dd><CopyableId :value="detail.id" label="campaign id" /></dd>
            </div>
          </dl>
          <details v-if="detailPlayers.length > 0" class="gifts__players">
            <summary>{{ detailPlayers.length.toLocaleString() }} players</summary>
            <ul>
              <li v-for="id in detailPlayers" :key="id">
                <RouterLink :to="`/players/${encodeURIComponent(id)}`">{{ id }}</RouterLink>
              </li>
            </ul>
          </details>

          <section v-if="canSend && cancellable" class="gifts__cancel" data-testid="gift-cancel">
            <h3 class="gifts__heading">Cancel this gift</h3>
            <p class="gifts__muted">
              Nobody else receives it, and the
              {{ (detail.delivered - detail.opened).toLocaleString() }}
              gifts not opened yet leave their gift boxes. Opened gifts stay with the players.
            </p>
            <FormField v-slot="{ id }" label="Why" required>
              <TextInput :id="id" v-model="cancelReason" data-testid="gift-cancel-reason" />
            </FormField>
            <FormField v-if="isLive" v-slot="{ id }" :label="`Type ${LIVE_WORD} to cancel`">
              <TextInput
                :id="id"
                v-model="cancelTyped"
                autocomplete="off"
                data-testid="gift-cancel-confirm"
              />
            </FormField>
            <div v-if="cancelFailure !== null" class="gifts__failure" role="alert">
              <p>{{ cancelFailure.summary }}</p>
              <p v-if="cancelFailure.detail !== ''" class="gifts__muted">
                {{ cancelFailure.detail }}
              </p>
            </div>
          </section>
        </template>
        <template #actions>
          <IonButton fill="clear" color="medium" :disabled="cancelBusy" @click="detail = null"
            >Close</IonButton
          >
          <IonButton
            v-if="canSend && cancellable"
            color="danger"
            :disabled="cancelBusy || !cancelReady"
            data-testid="gift-cancel-submit"
            @click="cancelSelected"
          >
            {{ cancelBusy ? 'Cancelling...' : 'Cancel gift' }}
          </IonButton>
        </template>
      </Dialog>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.gifts__link {
  background: none;
  border: 0;
  color: var(--ds-link, var(--ion-color-primary));
  cursor: pointer;
  font: inherit;
  font-weight: 600;
  padding: 0;
  text-align: left;
}

.gifts__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.gifts__contents {
  font-size: var(--ds-font-size-sm);
}

.gifts__num {
  font-variant-numeric: tabular-nums;
}

.gifts__mono {
  font-family: var(--ds-font-mono);
}

.gifts__card {
  margin-bottom: var(--ds-space-3);
}

.gifts__message {
  margin: 0 0 var(--ds-space-2);
  white-space: pre-line;
}

.gifts__facts {
  display: grid;
  gap: var(--ds-space-2);
  margin: var(--ds-space-2) 0;
}

.gifts__facts div {
  display: grid;
  gap: var(--ds-space-1);
  grid-template-columns: 7rem minmax(0, 1fr);
}

.gifts__facts dt {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.gifts__facts dd {
  margin: 0;
  overflow-wrap: anywhere;
}

.gifts__players ul {
  max-height: 12rem;
  overflow: auto;
  padding-left: var(--ds-space-4);
}

.gifts__heading {
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-1);
}

.gifts__cancel {
  border-top: 1px solid var(--ds-border);
  display: grid;
  gap: var(--ds-space-2);
  margin-top: var(--ds-space-3);
  padding-top: var(--ds-space-3);
}

.gifts__failure {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-md);
  padding: var(--ds-space-2);
}

.gifts__failure p {
  margin: 0;
}
</style>
