<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, ref, watch } from 'vue'
import { RouterLink } from 'vue-router'

import { describeFailure, type FailureMessage } from '@/api/messages'
import {
  currentMemberCount,
  DISBAND_REASON_MAX,
  disbandParty,
  disbandReasonProblem,
  getPlayer,
  isPartyGone,
  isStaleParty,
  playerTag,
  type DisbandResult,
  type PlayerParty,
} from '@/api/players'
import { CopyableId, Dialog, FormField, StatusBadge, TextArea, TextInput } from '@/components/ui'
import { preapproveNextChange } from '@/shell/mutationGate'
import { useLiveConfirm } from '@/shell/liveConfirm'
import { useToast } from '@/composables/useToast'
import { formatTime, presenceKind, presenceLabel } from '@/players/format'

/**
 * Force-disband a party (`POST /api/admin/session/parties/{id}/disband`, `live_ops`).
 *
 * It acts on the party a player is in, and works from the player: the dialog reads that
 * player fresh when it opens, so the members shown and the count sent are what the
 * operator is looking at. Session refuses with `stale_party` if the party has changed since,
 * and the dialog then shows the party as it now stands and asks again rather than disbanding
 * one nobody reviewed.
 *
 * What it asks for is what the action costs. Every member loses the party at once and is told
 * (a match already running is not cancelled), so the reason is required, at least eight
 * characters, because it is the audit record; the button names the action and the number of
 * players it affects; and on LIVE the word `live` is typed, the same gate the release and
 * grant dialogs use. After it lands the dialog shows the audit entry the action wrote and
 * where to read it, because "was that recorded?" should have an answer on screen.
 *
 * A player who is offline is still in their party until it is disbanded or they are removed,
 * so an offline leader is a normal reason to be here. A player in no party has nothing to
 * disband, and the dialog says that instead of offering a button.
 *
 * This dialog is shown only to `live_ops`; the page decides that. It is presentation: the
 * gateway and Session refuse a lower role on their own.
 */

const props = defineProps<{
  open: boolean
  playerId: string
}>()

const emit = defineEmits<{ close: []; disbanded: [result: DisbandResult] }>()

const toast = useToast()

type Phase = 'loading' | 'failed' | 'none' | 'ready' | 'done'

const phase = ref<Phase>('loading')
const loadFailure = ref<FailureMessage | null>(null)
const label = ref('this player')
const playerStatus = ref('offline')
const party = ref<PlayerParty | null>(null)
const reason = ref('')
const typed = ref('')
const attempted = ref(false)
const busy = ref(false)
const failure = ref<FailureMessage | null>(null)
/** Set when Session says the party changed or is gone: what to tell the person. */
const notice = ref<string | null>(null)
const result = ref<DisbandResult | null>(null)

// The word follows the environment the server reported (src/shell/liveConfirm.ts).
const { isLive, word: LIVE_WORD } = useLiveConfirm()
const liveReady = computed(() => !isLive.value || typed.value.trim() === LIVE_WORD.value)
const reasonProblem = computed(() => (attempted.value ? disbandReasonProblem(reason.value) : null))
const count = computed(() => party.value?.members.length ?? 0)

const actionLabel = computed(() =>
  count.value === 1 ? 'Disband party (1 player)' : `Disband party (${count.value} players)`,
)

async function loadParty(): Promise<void> {
  phase.value = 'loading'
  loadFailure.value = null
  try {
    const player = await getPlayer(props.playerId)
    label.value = playerTag(player)
    playerStatus.value = player.status
    party.value = player.party
    phase.value = player.party === null || player.party.members.length === 0 ? 'none' : 'ready'
  } catch (error) {
    loadFailure.value = describeFailure(error)
    phase.value = 'failed'
  }
}

watch(
  () => props.open,
  (open) => {
    if (!open) return
    reason.value = ''
    typed.value = ''
    attempted.value = false
    busy.value = false
    failure.value = null
    notice.value = null
    result.value = null
    party.value = null
    void loadParty()
  },
  { immediate: true },
)

async function submit(): Promise<void> {
  if (busy.value || phase.value !== 'ready' || party.value === null) return
  attempted.value = true
  if (disbandReasonProblem(reason.value) !== null || !liveReady.value) return

  busy.value = true
  failure.value = null
  notice.value = null
  try {
    if (isLive.value) preapproveNextChange()
    const done = await disbandParty(party.value.id, {
      reason: reason.value,
      expectedMemberCount: count.value,
    })
    result.value = done
    phase.value = 'done'
    toast.success(
      `Disbanded the party. ${done.members.length} ${done.members.length === 1 ? 'player was' : 'players were'} told.`,
    )
    emit('disbanded', done)
  } catch (error) {
    if (isStaleParty(error)) {
      // The party is not the one the person reviewed: show it as it now stands, and ask again.
      const now = currentMemberCount(error)
      notice.value =
        now === null
          ? 'The party changed while you were reviewing it. It has been reloaded: check it, then try again.'
          : `The party changed while you were reviewing it: it now has ${now} ${now === 1 ? 'member' : 'members'}. It has been reloaded: check it, then try again.`
      typed.value = ''
      await loadParty()
    } else if (isPartyGone(error)) {
      // Already disbanded, by someone else or by the party emptying: nothing is left to do.
      notice.value = null
      party.value = null
      phase.value = 'none'
      toast.info('That party no longer exists, so there was nothing to disband.')
      emit('disbanded', { partyId: '', disbandedAt: '', auditId: '', members: [] })
    } else {
      failure.value = describeFailure(error)
    }
  } finally {
    busy.value = false
  }
}

function close(): void {
  if (!busy.value) emit('close')
}

const title = computed(() =>
  phase.value === 'done' ? 'Party disbanded' : `Disband the party of ${label.value}`,
)
</script>

<template>
  <Dialog :open="open" :title="title" :busy="busy" data-testid="disband-dialog" @close="close">
    <p v-if="phase === 'loading'" class="disband__muted" aria-live="polite">Reading the party...</p>

    <div v-else-if="phase === 'failed'" class="disband__failure" role="alert">
      <p class="disband__failure-title">{{ loadFailure?.summary }}</p>
      <IonButton size="small" fill="outline" data-testid="disband-retry" @click="loadParty">
        Try again
      </IonButton>
    </div>

    <template v-else-if="phase === 'none'">
      <p class="disband__lead" data-testid="disband-none">
        {{ label }} is not in a party, so there is nothing to disband.
      </p>
      <p v-if="playerStatus === 'offline'" class="disband__muted">
        They are offline. An offline player stays in their party until it is disbanded, so if this
        is unexpected the party may already have been disbanded.
      </p>
    </template>

    <template v-else-if="phase === 'done' && result !== null">
      <p class="disband__lead" role="status" data-testid="disband-result">
        Disbanded party <code>{{ result.partyId }}</code
        >. {{ result.members.length }}
        {{ result.members.length === 1 ? 'player was' : 'players were' }} told.
      </p>
      <ul class="disband__members" data-testid="disband-result-members">
        <li v-for="member in result.members" :key="member.id">
          {{ playerTag(member) }}
        </li>
      </ul>
      <section class="disband__audit" data-testid="disband-audit">
        <h3 class="disband__heading">Recorded</h3>
        <dl class="disband__facts">
          <div>
            <dt>Audit entry</dt>
            <dd><CopyableId :value="result.auditId" label="audit id" /></dd>
          </div>
          <div>
            <dt>When</dt>
            <dd>{{ formatTime(result.disbandedAt) }}</dd>
          </div>
          <div>
            <dt>Reason</dt>
            <dd data-testid="disband-audit-reason">{{ reason.trim() }}</dd>
          </div>
        </dl>
        <RouterLink
          :to="{ path: '/dashboard/audit', query: { source: 'session' } }"
          data-testid="disband-audit-link"
          @click="close"
        >
          See it in the audit log
        </RouterLink>
      </section>
    </template>

    <form v-else class="disband__form" novalidate @submit.prevent="submit">
      <p v-if="notice !== null" class="disband__notice" role="alert" data-testid="disband-notice">
        {{ notice }}
      </p>

      <p class="disband__lead">
        Every member leaves the party at once and is told. A match that is already running is not
        cancelled.
      </p>
      <p v-if="playerStatus === 'offline'" class="disband__muted" data-testid="disband-offline">
        {{ label }} is offline. Their party still exists until it is disbanded.
      </p>

      <h3 class="disband__heading">
        Party <code>{{ party?.id }}</code> · {{ party?.state }}
      </h3>
      <ul class="disband__members" data-testid="disband-members">
        <li v-for="member in party?.members ?? []" :key="member.id">
          <span>{{ playerTag(member) }}</span>
          <StatusBadge :status="presenceKind(member.status)" small>
            {{ presenceLabel(member.status) }}
          </StatusBadge>
        </li>
      </ul>

      <FormField
        v-slot="{ id, describedBy, invalid }"
        label="Reason"
        :hint="`At least 8 characters. It is the audit record. ${reason.length} of ${DISBAND_REASON_MAX}.`"
        :error="reasonProblem"
        required
      >
        <TextArea
          :id="id"
          v-model="reason"
          rows="3"
          :maxlength="DISBAND_REASON_MAX"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="disband-reason"
        />
      </FormField>

      <div v-if="isLive" class="disband__live" data-testid="disband-live-gate">
        <p class="disband__live-title">This affects players who are online</p>
        <FormField v-slot="{ id }" :label="`Type ${LIVE_WORD} to confirm`">
          <TextInput
            :id="id"
            v-model="typed"
            autocomplete="off"
            :placeholder="`Type ${LIVE_WORD} to disband`"
            data-testid="disband-live-confirm"
          />
        </FormField>
      </div>

      <div
        v-if="failure !== null"
        class="disband__failure"
        role="alert"
        data-testid="disband-failure"
      >
        <p class="disband__failure-title">{{ failure.summary }}</p>
        <p v-if="failure.detail !== '' && failure.forbidden !== true">{{ failure.detail }}</p>
        <p v-if="failure.reference" class="disband__muted">Request {{ failure.reference }}</p>
        <p class="disband__muted">Nothing was changed unless a success is shown.</p>
      </div>
    </form>

    <template #actions>
      <IonButton v-if="phase === 'done'" data-testid="disband-done" @click="close">Done</IonButton>
      <template v-else-if="phase === 'ready'">
        <IonButton fill="clear" color="medium" :disabled="busy" @click="close">Cancel</IonButton>
        <IonButton
          color="danger"
          :disabled="busy || !liveReady"
          data-testid="disband-submit"
          @click="submit"
        >
          {{ busy ? 'Disbanding...' : actionLabel }}
        </IonButton>
      </template>
      <IonButton v-else fill="clear" data-testid="disband-close" @click="close">Close</IonButton>
    </template>
  </Dialog>
</template>

<style scoped>
.disband__form {
  display: grid;
  gap: var(--ds-space-3);
}

.disband__lead {
  margin: 0;
}

.disband__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.disband__heading {
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-2) 0 var(--ds-space-1);
}

.disband__members {
  display: grid;
  gap: var(--ds-space-1);
  list-style: none;
  margin: 0;
  padding: 0;
}

.disband__members li {
  align-items: center;
  display: flex;
  gap: var(--ds-space-3);
  justify-content: space-between;
}

.disband__audit {
  border-top: 1px solid var(--ds-border);
  margin-top: var(--ds-space-3);
  padding-top: var(--ds-space-2);
}

.disband__facts {
  display: grid;
  gap: var(--ds-space-2);
  margin: var(--ds-space-2) 0;
}

.disband__facts div {
  display: grid;
  gap: var(--ds-space-1);
  grid-template-columns: 8rem minmax(0, 1fr);
}

.disband__facts dt {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.disband__facts dd {
  margin: 0;
  overflow-wrap: anywhere;
}

.disband__notice {
  background: var(--ds-warn-soft);
  border: 1px solid var(--ds-warn);
  border-radius: var(--ds-radius-md);
  margin: 0;
  padding: var(--ds-space-2) var(--ds-space-3);
}

.disband__live {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-md);
  padding: var(--ds-space-3);
}

.disband__live-title {
  color: var(--ds-danger);
  font-weight: 600;
  margin: 0 0 var(--ds-space-2);
}

.disband__failure {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-md);
  padding: var(--ds-space-3);
}

.disband__failure p {
  margin: 0 0 var(--ds-space-1);
}

.disband__failure-title {
  font-weight: 600;
}
</style>
