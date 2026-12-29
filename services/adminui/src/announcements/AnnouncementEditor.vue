<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, ref, watch } from 'vue'

import AnnouncementCard from '@/announcements/AnnouncementCard.vue'
import { bodyNotes, parseBody } from '@/announcements/html'
import {
  BODY_MAX,
  ORDER_MAX,
  TITLE_MAX,
  blankAnnouncement,
  feedAt,
  hiddenReason,
  rowErrors,
  standing,
  type WireAnnouncement,
} from '@/announcements/model'
import { Dialog, FormField, SelectInput, StatusBadge, TextArea, TextInput } from '@/components/ui'
import type { StatusKind } from '@/components/ui'
import {
  browserZone,
  toIsoIn,
  toLocalIn,
  utcLabel,
  withZone,
  zoneChoices,
  type MaintenanceForm,
} from '@/liveops/maintenanceForm'

/**
 * Add or edit one row: one language of one announcement.
 *
 * Nothing here saves anything. "Done" hands the row back to the page, which stages it in the
 * draft; the draft is saved, versioned and published through the Config flow. What the
 * dialog adds is the preview: the card a player would read, and whether they would read it
 * at all at the moment chosen, so a window mistyped by a day is seen before it is a release.
 *
 * The times are typed in the zone the operator picks and saved as the UTC instant, with the
 * UTC value shown under each, like the maintenance window.
 */

const props = defineProps<{
  open: boolean
  /** The row being edited, or null for a new one. */
  row: WireAnnouncement | null
  /** The document's other rows: the ids to reuse and the (id, language) pairs already taken. */
  others: WireAnnouncement[]
  readOnly?: boolean
}>()

const emit = defineEmits<{ close: []; done: [row: WireAnnouncement] }>()

const draft = ref<WireAnnouncement>(blankAnnouncement())
/** What the game will not show as written (dropped or ignored tags, links it will not open). */
const notes = computed(() => bodyNotes(parseBody(draft.value.body)))
const zone = ref(browserZone())
const startsLocal = ref('')
const endsLocal = ref('')
const orderText = ref('100')
const shown = ref(false)
/** `now`, or `start`, `end`: the moment the preview is read at. */
const moment = ref('now')

function reset(): void {
  draft.value = props.row === null ? blankAnnouncement() : { ...props.row }
  startsLocal.value = toLocalIn(draft.value.starts_at, zone.value)
  endsLocal.value = toLocalIn(draft.value.ends_at, zone.value)
  orderText.value = String(draft.value.order)
  shown.value = false
  moment.value = 'now'
}

watch(
  () => props.open,
  (open) => {
    if (open) reset()
  },
  { immediate: true },
)

/**
 * A typed time as the instant it names. When that is the instant the row already had, the
 * row's own text is kept: converting always writes `.000Z`, so a row opened and closed
 * without a change would otherwise come back with its times rewritten, and the draft would
 * show two changes nobody made.
 */
function instantFor(typed: string, original: string | null): string | null {
  if (typed.trim() === '') return null
  const iso = toIsoIn(typed, zone.value)
  if (iso !== null && original !== null && Date.parse(original) === Date.parse(iso)) return original
  return iso
}

/** The row as the form currently describes it: times converted, the order read as a number. */
const current = computed<WireAnnouncement>(() => ({
  ...draft.value,
  id: draft.value.id.trim(),
  locale: draft.value.locale.trim(),
  starts_at: instantFor(startsLocal.value, props.row?.starts_at ?? null),
  ends_at: instantFor(endsLocal.value, props.row?.ends_at ?? null),
  order: orderText.value.trim() === '' ? Number.NaN : Number(orderText.value),
}))

/** Rows other than this one, so a row never collides with itself. */
const others = computed(() => props.others)

/**
 * The id and language of a saved row are not changed: players have seen them, and other
 * languages hang off the id. The exception is a value the rules refuse (a row written by hand
 * in the namespace editor with a capital letter, say): locked, it could never be corrected
 * here, and the page would refuse to save until the row was deleted.
 */
const originalProblems = computed(() =>
  props.row === null ? {} : rowErrors(props.row, props.others),
)
const idLocked = computed(() => props.row !== null && originalProblems.value.id === undefined)
const localeLocked = computed(
  () => props.row !== null && originalProblems.value.locale === undefined,
)

const errors = computed(() => {
  const found = rowErrors(current.value, others.value)
  // A time that did not parse is the time field's own problem.
  if (startsLocal.value.trim() !== '' && current.value.starts_at === null) {
    found.starts_at = 'Enter a date and a time.'
  }
  if (endsLocal.value.trim() !== '' && current.value.ends_at === null) {
    found.ends_at = 'Enter a date and a time.'
  }
  return found
})
const valid = computed(() => Object.keys(errors.value).length === 0)

function problem(field: keyof typeof errors.value): string | null {
  return shown.value ? (errors.value[field] ?? null) : null
}

/** Moving the zone rewrites the two times as the same instants, so the window does not move. */
function setZone(next: string): void {
  const moved = withZone(
    {
      timeZone: zone.value,
      startsAt: startsLocal.value,
      endsAt: endsLocal.value,
    } as MaintenanceForm,
    next,
  )
  zone.value = next
  startsLocal.value = moved.startsAt
  endsLocal.value = moved.endsAt
}

const zones = computed(() => zoneChoices(zone.value))
const startUtc = computed(() => utcLabel(startsLocal.value, zone.value))
const endUtc = computed(() => utcLabel(endsLocal.value, zone.value))

/** The ids already in the document, offered when adding another language of one. */
const knownIds = computed(() => [...new Set(props.others.map((other) => other.id))].sort())

// ---------------------------------------------------------------------------
// The preview
// ---------------------------------------------------------------------------

interface MomentOption {
  value: string
  label: string
}

const moments = computed<MomentOption[]>(() => {
  const list: MomentOption[] = [{ value: 'now', label: 'Right now' }]
  if (current.value.starts_at !== null) list.push({ value: 'start', label: 'When it starts' })
  if (current.value.ends_at !== null) list.push({ value: 'end', label: 'When it ends' })
  return list
})

watch(moments, (list) => {
  if (!list.some((option) => option.value === moment.value)) moment.value = 'now'
})

const previewAt = computed(() => {
  const row = current.value
  if (moment.value === 'start' && row.starts_at !== null) return new Date(row.starts_at)
  if (moment.value === 'end' && row.ends_at !== null) return new Date(row.ends_at)
  return new Date()
})

/** What the preview says about this row at that moment. */
const outcome = computed<{ shown: boolean; status: StatusKind; text: string }>(() => {
  const row = { ...current.value, published: draft.value.published }
  const at = previewAt.value
  const reason = hiddenReason(row, at)
  // The same rule the game applies, so "shown" here means the player's feed holds it.
  const inFeed = feedAt([row], at, row.locale).length > 0
  if (inFeed) return { shown: true, status: 'ok', text: 'Players see this.' }
  return {
    shown: false,
    status: standing(row, at) === 'expired' ? 'danger' : 'warn',
    text: `Players do not see this at that moment. ${reason ?? ''}`.trim(),
  }
})

// ---------------------------------------------------------------------------

const title = computed(() => {
  if (props.readOnly === true) return 'Announcement'
  return props.row === null ? 'Add an announcement' : 'Edit announcement'
})

function done(): void {
  shown.value = true
  if (!valid.value) return
  emit('done', {
    ...current.value,
    title: draft.value.title.trim(),
    body: draft.value.body.trim(),
  })
}
</script>

<template>
  <Dialog :open="open" :title="title" size="lg" @close="emit('close')">
    <div class="editor" data-testid="announcement-editor">
      <section class="editor__form">
        <div class="editor__pair">
          <FormField
            v-slot="{ id, describedBy, invalid }"
            label="Id"
            hint="Shared by the translations of one announcement."
            :error="problem('id')"
            required
          >
            <TextInput
              :id="id"
              v-model="draft.id"
              :disabled="readOnly || idLocked"
              :aria-describedby="describedBy"
              :aria-invalid="invalid"
              list="announcement-ids"
              data-testid="ann-id"
            />
            <datalist id="announcement-ids">
              <option v-for="known in knownIds" :key="known" :value="known" />
            </datalist>
          </FormField>
          <FormField
            v-slot="{ id, describedBy, invalid }"
            label="Language"
            hint="en, ja, pt-BR"
            :error="problem('locale')"
            required
          >
            <TextInput
              :id="id"
              v-model="draft.locale"
              :disabled="readOnly || localeLocked"
              :aria-describedby="describedBy"
              :aria-invalid="invalid"
              data-testid="ann-locale"
            />
          </FormField>
        </div>

        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="Title"
          :hint="`${draft.title.length} of ${TITLE_MAX} characters.`"
          :error="problem('title')"
          required
        >
          <TextInput
            :id="id"
            v-model="draft.title"
            :maxlength="TITLE_MAX"
            :disabled="readOnly"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
            data-testid="ann-title"
          />
        </FormField>

        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="Body"
          :hint="`${draft.body.length} of ${BODY_MAX} characters. Plain text, or simple HTML: p, br, b, i, u, s, a href, ul/ol/li, h1-h4, blockquote, code, hr. A line “Tags: patch, event” becomes the chips. The preview updates as you type.`"
          :error="problem('body')"
          required
        >
          <TextArea
            :id="id"
            v-model="draft.body"
            rows="5"
            :maxlength="BODY_MAX"
            :disabled="readOnly"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
            data-testid="ann-body"
          />
        </FormField>
        <ul v-if="notes.length > 0" class="editor__notes" data-testid="ann-body-notes">
          <li v-for="note in notes" :key="note">{{ note }}</li>
        </ul>

        <FormField
          v-slot="{ id, describedBy }"
          label="State"
          hint="A draft stays in the document and out of the feed."
        >
          <SelectInput
            :id="id"
            :model-value="draft.published ? 'published' : 'draft'"
            :disabled="readOnly"
            :aria-describedby="describedBy"
            data-testid="ann-state"
            @update:model-value="draft.published = $event === 'published'"
          >
            <option value="draft">Draft</option>
            <option value="published">Published</option>
          </SelectInput>
        </FormField>

        <FormField
          v-slot="{ id, describedBy }"
          label="Time zone"
          hint="The zone you type the times in. They are saved in UTC."
        >
          <SelectInput
            :id="id"
            :model-value="zone"
            :disabled="readOnly"
            :aria-describedby="describedBy"
            data-testid="ann-zone"
            @update:model-value="setZone"
          >
            <option v-for="name in zones" :key="name" :value="name">{{ name }}</option>
          </SelectInput>
        </FormField>

        <div class="editor__times">
          <FormField
            v-slot="{ id, describedBy, invalid }"
            label="Starts"
            hint="Leave empty to show it straight away."
            :error="problem('starts_at') ?? problem('window')"
          >
            <TextInput
              :id="id"
              v-model="startsLocal"
              type="datetime-local"
              :disabled="readOnly"
              :aria-describedby="describedBy"
              :aria-invalid="invalid"
              data-testid="ann-starts"
            />
          </FormField>
          <FormField
            v-slot="{ id, describedBy, invalid }"
            label="Ends"
            hint="Leave empty to never expire."
            :error="problem('ends_at') ?? problem('window')"
          >
            <TextInput
              :id="id"
              v-model="endsLocal"
              type="datetime-local"
              :disabled="readOnly"
              :aria-describedby="describedBy"
              :aria-invalid="invalid"
              data-testid="ann-ends"
            />
          </FormField>
        </div>
        <p v-if="startUtc !== '' || endUtc !== ''" class="editor__utc" data-testid="ann-utc">
          Saved as
          <code v-if="startUtc !== ''">{{ startUtc }}</code>
          <template v-if="startUtc !== '' && endUtc !== ''"> to </template>
          <code v-if="endUtc !== ''">{{ endUtc }}</code>
        </p>

        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="Order"
          :hint="`Lower sorts first, 0 to ${ORDER_MAX}.`"
          :error="problem('order')"
        >
          <TextInput
            :id="id"
            v-model="orderText"
            type="number"
            min="0"
            :max="ORDER_MAX"
            :disabled="readOnly"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
            data-testid="ann-order"
          />
        </FormField>
      </section>

      <section class="editor__preview" aria-label="Preview">
        <FormField v-slot="{ id }" label="Preview at">
          <SelectInput
            :id="id"
            v-model="moment"
            :disabled="moments.length < 2"
            data-testid="ann-moment"
          >
            <option v-for="option in moments" :key="option.value" :value="option.value">
              {{ option.label }}
            </option>
          </SelectInput>
        </FormField>
        <AnnouncementCard
          :title="current.title"
          :body="current.body"
          :locale="current.locale"
          :starts-at="current.starts_at"
        />
        <p class="editor__outcome" role="status" data-testid="ann-outcome">
          <StatusBadge :status="outcome.status" small>
            {{ outcome.shown ? 'Shown' : 'Not shown' }}
          </StatusBadge>
          {{ outcome.text }}
        </p>
      </section>
    </div>

    <template #actions>
      <IonButton fill="clear" data-testid="ann-cancel" @click="emit('close')">
        {{ readOnly ? 'Close' : 'Cancel' }}
      </IonButton>
      <IonButton v-if="!readOnly" data-testid="ann-done" @click="done">Done</IonButton>
    </template>
  </Dialog>
</template>

<style scoped>
.editor {
  display: grid;
  gap: var(--ds-space-4);
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 18rem), 1fr));
}

.editor__form {
  display: grid;
  gap: var(--ds-space-3);
}

.editor__pair {
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: repeat(auto-fit, minmax(9rem, 1fr));
}

.editor__times {
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: repeat(auto-fit, minmax(13rem, 1fr));
}

.editor__preview {
  align-content: start;
  display: grid;
  gap: var(--ds-space-3);
}

.editor__outcome {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  font-size: var(--ds-font-size-sm);
  gap: var(--ds-space-2);
  margin: 0;
}

.editor__utc {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.editor__utc code {
  background: var(--ds-neutral-soft);
  border-radius: var(--ds-radius-sm);
  font-family: var(--ds-font-mono);
  padding: 0 var(--ds-space-1);
}
.editor__notes {
  color: var(--ds-warn);
  font-size: var(--ds-font-size-sm);
  margin: calc(-1 * var(--ds-space-2)) 0 0;
  padding-left: var(--ds-space-4);
}
</style>
