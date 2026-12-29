<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, ref, watch } from 'vue'

import {
  MESSAGE_MAX,
  TITLE_MAX,
  campaignProblems,
  createCampaign,
  describeContents,
  hasProblems,
  newCampaignKey,
  parsePlayerIds,
  type CampaignProblems,
  type GiftAudience,
  type GiftCampaign,
  type GiftKindOption,
} from '@/api/gifts'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { Dialog, FormField, SelectInput, TextArea, TextInput } from '@/components/ui'
import { useToast } from '@/composables/useToast'
import { preapproveNextChange } from '@/shell/mutationGate'
import { useLiveConfirm } from '@/shell/liveConfirm'
import GiftCard from '@/views/economy/GiftCard.vue'

/**
 * Send a gift campaign (`POST /api/admin/economy/gift-campaigns`, `live_ops`): a reward class
 * delivered to players' in-game gift box, to a pasted list of players or to everyone who plays
 * while it is open (the maintenance compensation).
 *
 * The form says what the player will see (a preview card with the title, the note and the
 * contents) and who gets it, in words, before anything is sent. There is no amount: the class pays
 * what the configuration says. The review restates it as one sentence and holds the confirmation;
 * on LIVE that is the environment word typed once (the mutation gate is pre-approved after it, so it
 * is not asked twice).
 *
 * The idempotency key is made when the dialog opens and kept for every retry of that attempt, so a
 * double click or a retry after a lost reply is one campaign.
 */

const props = defineProps<{
  open: boolean
  options: readonly GiftKindOption[]
  /** Player ids to start the list with (from a player page); switches the audience to a list. */
  initialPlayers?: readonly string[]
}>()

const emit = defineEmits<{ close: []; sent: [campaign: GiftCampaign] }>()

const toast = useToast()
const { isLive, word: LIVE_WORD } = useLiveConfirm()

type Step = 'form' | 'review'
const step = ref<Step>('form')
const audience = ref<GiftAudience>('all')
const existingOnly = ref(true)
const playersText = ref('')
const choice = ref('') // "<kind>|<class>"
const title = ref('')
const message = ref('')
const startMode = ref<'now' | 'later'>('now')
const startLocal = ref('')
const duration = ref('72') // hours, or 'custom'
const endLocal = ref('')
const reason = ref('')
const typed = ref('')
const attempted = ref(false)
const busy = ref(false)
const failure = ref<FailureMessage | null>(null)
const key = ref('')

const DURATIONS = [
  { hours: '24', label: '1 day' },
  { hours: '72', label: '3 days' },
  { hours: '168', label: '7 days' },
  { hours: '336', label: '14 days' },
  { hours: '720', label: '30 days' },
]

interface Choice {
  value: string
  kind: string
  class: string
  label: string
}

const choices = computed<Choice[]>(() =>
  props.options.flatMap((k) =>
    k.classes.map((c) => ({
      value: `${k.kind}|${c.class}`,
      kind: k.kind,
      class: c.class,
      label: props.options.length > 1 ? `${c.class} (${k.kind})` : c.class,
    })),
  ),
)

const selected = computed(() => {
  const [kind, cls] = choice.value.split('|')
  const k = props.options.find((o) => o.kind === kind)
  const c = k?.classes.find((o) => o.class === cls)
  return { kind: kind ?? '', class: cls ?? '', contents: c?.contents ?? [] }
})

watch(
  () => props.open,
  (open) => {
    if (!open) return
    step.value = 'form'
    const initial = props.initialPlayers ?? []
    audience.value = initial.length > 0 ? 'players' : 'all'
    existingOnly.value = true
    playersText.value = initial.join('\n')
    choice.value = choices.value[0]?.value ?? ''
    title.value = ''
    message.value = ''
    startMode.value = 'now'
    startLocal.value = ''
    duration.value = '72'
    endLocal.value = ''
    reason.value = ''
    typed.value = ''
    attempted.value = false
    busy.value = false
    failure.value = null
    key.value = newCampaignKey()
  },
  { immediate: true },
)

const parsed = computed(() => parsePlayerIds(playersText.value))

/** A `datetime-local` value (the browser's zone) as an ISO instant, '' when empty or invalid. */
function localToIso(value: string): string {
  if (value === '') return ''
  const at = new Date(value)
  return Number.isNaN(at.getTime()) ? '' : at.toISOString()
}

const startsAtIso = computed(() => (startMode.value === 'now' ? '' : localToIso(startLocal.value)))
const endsAtIso = computed(() => {
  if (duration.value === 'custom') return localToIso(endLocal.value)
  const base = startsAtIso.value === '' ? Date.now() : Date.parse(startsAtIso.value)
  if (Number.isNaN(base)) return ''
  return new Date(base + Number(duration.value) * 3_600_000).toISOString()
})

function input() {
  return {
    title: title.value,
    message: message.value,
    kind: selected.value.kind,
    class: selected.value.class,
    audience: audience.value,
    playerIds: parsed.value.ids,
    existingOnly: existingOnly.value,
    startsAt: startsAtIso.value,
    endsAt: endsAtIso.value,
    reason: reason.value,
  }
}

const problems = computed<CampaignProblems>(() =>
  attempted.value ? campaignProblems(input(), parsed.value) : {},
)

function when(iso: string): string {
  if (iso === '') return 'now'
  const at = new Date(iso)
  return `${at.toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' })}`
}

function utc(iso: string): string {
  const value = iso === '' ? new Date().toISOString() : iso
  return `${value.slice(0, 16).replace('T', ' ')} UTC`
}

const who = computed(() =>
  audience.value === 'all'
    ? existingOnly.value
      ? 'Every player who already had an account when it starts'
      : 'Every player who opens the game while it is available, new accounts included'
    : `${parsed.value.ids.length.toLocaleString()} ${parsed.value.ids.length === 1 ? 'player' : 'players'} you listed`,
)

const summary = computed(
  () =>
    `${who.value} gets "${title.value.trim()}" in their gift box: ${describeContents(selected.value.contents)}. ` +
    `Available from ${when(startsAtIso.value)} until ${when(endsAtIso.value)}.`,
)

const liveReady = computed(() => !isLive.value || typed.value.trim() === LIVE_WORD.value)

function review(): void {
  attempted.value = true
  if (hasProblems(campaignProblems(input(), parsed.value))) return
  failure.value = null
  step.value = 'review'
}

function back(): void {
  if (busy.value) return
  failure.value = null
  typed.value = ''
  // Going back is editing: a changed gift is a new campaign, so it gets a new key. A retry from the
  // review keeps the key, so a lost reply is never sent twice.
  key.value = newCampaignKey()
  step.value = 'form'
}

async function submit(): Promise<void> {
  if (busy.value || !liveReady.value) return
  if (hasProblems(campaignProblems(input(), parsed.value))) {
    step.value = 'form'
    return
  }
  busy.value = true
  failure.value = null
  try {
    if (isLive.value) preapproveNextChange()
    const created = await createCampaign({ ...input(), idempotencyKey: key.value })
    toast.success(
      created.replayed
        ? 'That gift had already been sent; nothing new was created.'
        : audience.value === 'all'
          ? `Gift "${created.campaign.title}" is on its way to every player.`
          : `Gift "${created.campaign.title}" sent to ${created.campaign.recipients} players.`,
    )
    emit('sent', created.campaign)
  } catch (error) {
    // The fields and the key are kept: a retry after a lost reply must not send a second campaign.
    failure.value = describeFailure(error)
  } finally {
    busy.value = false
  }
}

function close(): void {
  if (!busy.value) emit('close')
}

const dialogTitle = computed(() =>
  step.value === 'review' ? 'Check and send the gift' : 'Send a gift',
)
</script>

<template>
  <Dialog :open="open" :title="dialogTitle" :busy="busy" data-testid="gift-dialog" @close="close">
    <template v-if="step === 'review'">
      <p class="gift__sentence" data-testid="gift-review-summary">{{ summary }}</p>
      <dl class="gift__facts" data-testid="gift-review">
        <div>
          <dt>Who</dt>
          <dd>{{ who }}</dd>
        </div>
        <div>
          <dt>Contents</dt>
          <dd>
            <span class="gift__mono">{{ selected.class }}</span
            >:
            {{ describeContents(selected.contents) }}
          </dd>
        </div>
        <div>
          <dt>Available</dt>
          <dd>
            {{ when(startsAtIso) }} to {{ when(endsAtIso) }}
            <span class="gift__muted">({{ utc(startsAtIso) }} to {{ utc(endsAtIso) }})</span>
          </dd>
        </div>
        <div>
          <dt>Reason</dt>
          <dd>{{ reason.trim() }}</dd>
        </div>
      </dl>
      <p class="gift__muted">
        Players receive it the next time they open their gift box. You can cancel it later: unopened
        gifts are then taken back, opened ones stay with the player.
      </p>
      <div v-if="isLive" class="gift__live" data-testid="gift-live-gate">
        <p class="gift__live-title">
          {{
            audience === 'all'
              ? 'This reaches every player on live'
              : 'This gives players real value'
          }}
        </p>
        <FormField v-slot="{ id }" :label="`Type ${LIVE_WORD} to send`">
          <TextInput
            :id="id"
            v-model="typed"
            autocomplete="off"
            :placeholder="LIVE_WORD"
            data-testid="gift-live-confirm"
          />
        </FormField>
      </div>
      <div v-if="failure !== null" class="gift__failure" role="alert" data-testid="gift-failure">
        <p class="gift__failure-title">{{ failure.summary }}</p>
        <p v-if="failure.detail !== '' && failure.forbidden !== true">{{ failure.detail }}</p>
        <p v-if="failure.reference" class="gift__muted">Request {{ failure.reference }}</p>
        <p class="gift__muted">Nothing was sent unless a success is shown. Retrying is safe.</p>
      </div>
    </template>

    <form v-else class="gift__form" novalidate @submit.prevent="review">
      <fieldset class="gift__audience">
        <legend>Who gets it</legend>
        <label class="gift__radio">
          <input v-model="audience" type="radio" value="all" data-testid="gift-audience-all" />
          <span>
            <strong>Everyone</strong>
            <span class="gift__muted">
              Every player who opens the game while it is available. Use this for maintenance
              compensation.
            </span>
          </span>
        </label>
        <label v-if="audience === 'all'" class="gift__check">
          <input v-model="existingOnly" type="checkbox" data-testid="gift-existing-only" />
          <span>
            Only players who already had an account when it starts
            <span class="gift__muted">(recommended: new accounts cannot collect it)</span>
          </span>
        </label>
        <label class="gift__radio">
          <input
            v-model="audience"
            type="radio"
            value="players"
            data-testid="gift-audience-players"
          />
          <span>
            <strong>Specific players</strong>
            <span class="gift__muted">Paste player ids, one per line or separated by commas.</span>
          </span>
        </label>
      </fieldset>

      <FormField
        v-if="audience === 'players'"
        v-slot="{ id, describedBy, invalid }"
        label="Player ids"
        :hint="`${parsed.ids.length.toLocaleString()} players${parsed.duplicates > 0 ? `, ${parsed.duplicates} duplicates ignored` : ''}`"
        :error="problems.players ?? null"
        required
      >
        <TextArea
          :id="id"
          v-model="playersText"
          rows="4"
          spellcheck="false"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="gift-players"
        />
      </FormField>

      <FormField
        v-slot="{ id, describedBy, invalid }"
        label="What's inside"
        hint="A reward class of a gift kind in economy.rules. It pays what the configuration says."
        :error="problems.class ?? null"
        required
      >
        <SelectInput
          :id="id"
          v-model="choice"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="gift-class"
        >
          <option v-if="choices.length === 0" value="" disabled>
            No gift kind is configured (declare one with player_claim in economy.rules)
          </option>
          <option v-for="c in choices" :key="c.value" :value="c.value">{{ c.label }}</option>
        </SelectInput>
      </FormField>

      <FormField
        v-slot="{ id, describedBy, invalid }"
        label="Title"
        :hint="`${[...title].length}/${TITLE_MAX}. The player reads this on the gift.`"
        :error="problems.title ?? null"
        required
      >
        <TextInput
          :id="id"
          v-model="title"
          :maxlength="TITLE_MAX"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="gift-title"
        />
      </FormField>

      <FormField
        v-slot="{ id, describedBy, invalid }"
        label="Message (optional)"
        :hint="`${[...message].length}/${MESSAGE_MAX}. Shown when the player opens it.`"
        :error="problems.message ?? null"
      >
        <TextArea
          :id="id"
          v-model="message"
          rows="3"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="gift-message"
        />
      </FormField>

      <div class="gift__preview" aria-label="What the player sees" data-testid="gift-preview">
        <p class="gift__preview-label">In the game, as you type</p>
        <GiftCard
          :title="title"
          :message="message"
          :contents="selected.contents"
          :expires-at="endsAtIso"
        />
      </div>

      <fieldset class="gift__window">
        <legend>When</legend>
        <div class="gift__row">
          <FormField v-slot="{ id }" label="Starts">
            <SelectInput :id="id" v-model="startMode" data-testid="gift-start-mode">
              <option value="now">Now</option>
              <option value="later">At a time</option>
            </SelectInput>
          </FormField>
          <FormField
            v-if="startMode === 'later'"
            v-slot="{ id }"
            label="Start time (your time zone)"
          >
            <TextInput
              :id="id"
              v-model="startLocal"
              type="datetime-local"
              data-testid="gift-start"
            />
          </FormField>
        </div>
        <div class="gift__row">
          <FormField v-slot="{ id }" label="Available for">
            <SelectInput :id="id" v-model="duration" data-testid="gift-duration">
              <option v-for="d in DURATIONS" :key="d.hours" :value="d.hours">{{ d.label }}</option>
              <option value="custom">Until a time</option>
            </SelectInput>
          </FormField>
          <FormField v-if="duration === 'custom'" v-slot="{ id }" label="End time (your time zone)">
            <TextInput :id="id" v-model="endLocal" type="datetime-local" data-testid="gift-end" />
          </FormField>
        </div>
        <p v-if="problems.window" class="gift__error" role="alert">{{ problems.window }}</p>
        <p v-else-if="endsAtIso !== ''" class="gift__muted">
          Until {{ when(endsAtIso) }} ({{ utc(endsAtIso) }}). Unopened gifts disappear then.
        </p>
      </fieldset>

      <FormField
        v-slot="{ id, describedBy, invalid }"
        label="Reason"
        hint="Kept with the campaign and in the log. Players never see it."
        :error="problems.reason ?? null"
        required
      >
        <TextInput
          :id="id"
          v-model="reason"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="gift-reason"
        />
      </FormField>
    </form>

    <template #actions>
      <template v-if="step === 'review'">
        <IonButton
          fill="clear"
          color="medium"
          :disabled="busy"
          data-testid="gift-back"
          @click="back"
        >
          Back
        </IonButton>
        <IonButton
          :color="isLive ? 'danger' : 'primary'"
          :disabled="busy || !liveReady"
          data-testid="gift-send"
          @click="submit"
        >
          {{ busy ? 'Sending...' : audience === 'all' ? 'Send to everyone' : 'Send gift' }}
        </IonButton>
      </template>
      <template v-else>
        <IonButton fill="clear" color="medium" :disabled="busy" @click="close">Cancel</IonButton>
        <IonButton :disabled="choices.length === 0" data-testid="gift-review-open" @click="review">
          Review
        </IonButton>
      </template>
    </template>
  </Dialog>
</template>

<style scoped>
.gift__form {
  display: grid;
  gap: var(--ds-space-3);
}

.gift__audience,
.gift__window {
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-md);
  display: grid;
  gap: var(--ds-space-2);
  margin: 0;
  padding: var(--ds-space-3);
}

.gift__audience legend,
.gift__window legend {
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
  padding: 0 var(--ds-space-1);
}

.gift__radio {
  align-items: start;
  cursor: pointer;
  display: grid;
  gap: var(--ds-space-2);
  grid-template-columns: auto minmax(0, 1fr);
}

.gift__radio > span {
  display: grid;
  gap: 2px;
}

.gift__check {
  align-items: center;
  display: flex;
  gap: var(--ds-space-2);
  margin-left: var(--ds-space-5, 1.5rem);
}

.gift__row {
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: repeat(auto-fit, minmax(12rem, 1fr));
}

.gift__preview {
  display: grid;
  gap: var(--ds-space-1);
}

.gift__preview-label {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  font-weight: 600;
  margin: 0;
  text-transform: uppercase;
}

.gift__sentence {
  font-size: var(--ds-font-size-md, 1rem);
  margin: 0 0 var(--ds-space-2);
}

.gift__facts {
  display: grid;
  gap: var(--ds-space-2);
  margin: var(--ds-space-2) 0;
}

.gift__facts div {
  display: grid;
  gap: var(--ds-space-1);
  grid-template-columns: 7rem minmax(0, 1fr);
}

.gift__facts dt {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.gift__facts dd {
  margin: 0;
  overflow-wrap: anywhere;
}

.gift__mono {
  font-family: var(--ds-font-mono);
}

.gift__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.gift__error {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.gift__live,
.gift__failure {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-md);
  margin-top: var(--ds-space-3);
  padding: var(--ds-space-3);
}

.gift__live-title,
.gift__failure-title {
  color: var(--ds-danger);
  font-weight: 600;
  margin: 0 0 var(--ds-space-2);
}

.gift__failure p {
  margin: 0 0 var(--ds-space-1);
}
</style>
