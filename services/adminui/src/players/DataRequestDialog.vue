<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, ref, watch } from 'vue'
import { RouterLink } from 'vue-router'

import {
  createDataRequest,
  REQUEST_REASON_MAX,
  requestReasonProblem,
  type DataRequest,
  type RequestKind,
} from '@/api/dataRequests'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { Dialog, FormField, TextArea, TextInput } from '@/components/ui'
import { useToast } from '@/composables/useToast'
import { preapproveNextChange } from '@/shell/mutationGate'
import { useLiveConfirm } from '@/shell/liveConfirm'

/**
 * Ask Session to export or erase one player (`POST /api/admin/session/players/{id}/data-requests`,
 * admin). Session then asks every service that holds the player's data in turn and records what
 * each did; this dialog only records the request, and links to it.
 *
 * Both need a reason, because it is the audit record. An erasure cannot be undone, so it is
 * the destructive form: it says so, names the player, and asks for the player's tag to be typed
 * before the button is enabled, and on LIVE the environment word as well, the same gate the
 * disband and grant dialogs use. The role check is presentation; Session and gateway_dev refuse
 * a lower role on their own.
 */

const props = defineProps<{
  open: boolean
  kind: RequestKind
  playerId: string
  /** The player's Name#tag, typed to confirm an erasure. */
  label: string
}>()

const emit = defineEmits<{ close: []; requested: [request: DataRequest] }>()

const toast = useToast()

const reason = ref('')
const typedTag = ref('')
const typed = ref('')
const attempted = ref(false)
const busy = ref(false)
const failure = ref<FailureMessage | null>(null)
const result = ref<DataRequest | null>(null)

const { isLive, word: LIVE_WORD } = useLiveConfirm()
const erase = computed(() => props.kind === 'erase')
const liveReady = computed(() => !isLive.value || typed.value.trim() === LIVE_WORD.value)
const tagReady = computed(() => !erase.value || typedTag.value.trim() === props.label)
const reasonProblem = computed(() => (attempted.value ? requestReasonProblem(reason.value) : null))

watch(
  () => props.open,
  (open) => {
    if (!open) return
    reason.value = ''
    typedTag.value = ''
    typed.value = ''
    attempted.value = false
    busy.value = false
    failure.value = null
    result.value = null
  },
  { immediate: true },
)

async function submit(): Promise<void> {
  if (busy.value || result.value !== null) return
  attempted.value = true
  if (requestReasonProblem(reason.value) !== null || !liveReady.value || !tagReady.value) return
  busy.value = true
  failure.value = null
  try {
    if (isLive.value) preapproveNextChange()
    const done = await createDataRequest(props.playerId, { kind: props.kind, reason: reason.value })
    result.value = done
    toast.success(
      erase.value ? `Erasure of ${props.label} requested.` : `Export of ${props.label} requested.`,
    )
    emit('requested', done)
  } catch (error) {
    failure.value = describeFailure(error)
  } finally {
    busy.value = false
  }
}

function close(): void {
  if (!busy.value) emit('close')
}

const title = computed(() =>
  erase.value ? `Erase ${props.label} from every service` : `Export the data of ${props.label}`,
)
</script>

<template>
  <Dialog :open="open" :title="title" :busy="busy" data-testid="data-request-dialog" @close="close">
    <template v-if="result !== null">
      <p class="dr__lead" role="status" data-testid="data-request-result">
        Request <code>{{ result.id }}</code> is {{ result.state }}. Session asks each service in
        turn; follow it on the request page.
      </p>
      <RouterLink
        :to="`/players/data-requests/${encodeURIComponent(result.id)}`"
        data-testid="data-request-link"
        @click="close"
      >
        Open the request
      </RouterLink>
    </template>

    <form v-else class="dr__form" novalidate @submit.prevent="submit">
      <template v-if="erase">
        <p class="dr__danger" data-testid="erase-warning">
          This cannot be undone. Session asks every service that holds this player's data to delete
          it (chat, matchmaking, recordings, telemetry, the economy, Session and, last, the
          account). Ledger amounts are kept under an id that leads nowhere, so totals still add up.
          The player is signed out and cannot sign in to this account again.
        </p>
      </template>
      <p v-else class="dr__lead">
        Session asks every service that holds this player's data for its part and puts them in one
        JSON file. The file holds everything about the player: keep it as you would the database.
      </p>

      <FormField
        v-slot="{ id, describedBy, invalid }"
        label="Reason"
        :hint="`At least 8 characters. It is the audit record. ${reason.length} of ${REQUEST_REASON_MAX}.`"
        :error="reasonProblem"
        required
      >
        <TextArea
          :id="id"
          v-model="reason"
          rows="3"
          :maxlength="REQUEST_REASON_MAX"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="data-request-reason"
        />
      </FormField>

      <FormField v-if="erase" v-slot="{ id }" :label="`Type ${label} to confirm`">
        <TextInput
          :id="id"
          v-model="typedTag"
          autocomplete="off"
          :placeholder="label"
          data-testid="erase-confirm-tag"
        />
      </FormField>

      <div v-if="isLive" class="dr__live" data-testid="data-request-live-gate">
        <FormField v-slot="{ id }" :label="`Type ${LIVE_WORD} to confirm`">
          <TextInput
            :id="id"
            v-model="typed"
            autocomplete="off"
            data-testid="data-request-live-confirm"
          />
        </FormField>
      </div>

      <div
        v-if="failure !== null"
        class="dr__failure"
        role="alert"
        data-testid="data-request-failure"
      >
        <p class="dr__failure-title">{{ failure.summary }}</p>
        <p v-if="failure.detail !== '' && failure.forbidden !== true">{{ failure.detail }}</p>
        <p v-if="failure.reference" class="dr__muted">Request {{ failure.reference }}</p>
      </div>
    </form>

    <template #actions>
      <IonButton v-if="result !== null" data-testid="data-request-done" @click="close"
        >Done</IonButton
      >
      <template v-else>
        <IonButton fill="clear" color="medium" :disabled="busy" @click="close">Cancel</IonButton>
        <IonButton
          :color="erase ? 'danger' : 'primary'"
          :disabled="busy || !liveReady || !tagReady"
          data-testid="data-request-submit"
          @click="submit"
        >
          {{ busy ? 'Sending...' : erase ? 'Erase player' : 'Export data' }}
        </IonButton>
      </template>
    </template>
  </Dialog>
</template>

<style scoped>
.dr__form {
  display: grid;
  gap: var(--ds-space-3);
}

.dr__lead {
  margin: 0;
}

.dr__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.dr__danger,
.dr__live,
.dr__failure {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-md);
  margin: 0;
  padding: var(--ds-space-3);
}

.dr__failure p {
  margin: 0 0 var(--ds-space-1);
}

.dr__failure-title {
  font-weight: 600;
}
</style>
