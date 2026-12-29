<script setup lang="ts">
import {
  IonButton,
  IonButtons,
  IonContent,
  IonHeader,
  IonModal,
  IonNote,
  IonSpinner,
  IonTitle,
  IonToolbar,
} from '@ionic/vue'
import { computed, ref, watch } from 'vue'

import type { DraftConflict, SaveSummary } from '@/config/changeSet'
import { isPlainObject, pathLabel } from '@/config/changeSet'

/**
 * The merge editor for a refused change-set save: design/18-concurrent-editing.md §2.5.
 *
 * It opens only on `409 conflicts`, so everything in it is a real conflict — elements
 * someone else changed since this editor loaded them. Everything else in the save
 * holds and will go in untouched, which the footer says in as many words, because the
 * difference between "one value of yours was refused" and "your whole save was
 * refused" is the whole point of saving changes instead of documents.
 *
 * Each conflict offers the three values a person needs to decide: what this editor
 * loaded, what the store holds now (and who put it there), and what this editor wants.
 * The result starts as ours and any value can be typed. Save is enabled once every
 * result is valid, and what gets sent is the change set with each resolved change
 * rebased onto the store's value (`resolveChangeSet`).
 *
 * A whole-array conflict — someone added a row while I edited one, or we both added
 * rows — shows the arrays as JSON, because that is the only honest way to compare two
 * lists of objects.
 */

const props = withDefaults(
  defineProps<{
    isOpen: boolean
    conflicts: DraftConflict[]
    /** The saves that landed since this editor's base, oldest first. */
    saves: SaveSummary[]
    /** The value this editor wants at each conflict, by change index. */
    mine: Record<number, unknown>
    /** How many of this editor's changes did NOT conflict. */
    otherChanges: number
    /** A save is in flight, so both buttons are unavailable. */
    pending: boolean
    /** "draft" or "schema": the noun the dialog says it is about. */
    subject?: string
  }>(),
  { subject: 'draft' },
)

const emit = defineEmits<{
  dismiss: []
  submit: [results: Map<number, unknown>]
  discard: []
}>()

interface ResultDraft {
  text: string
  value: unknown
  error: string | null
}

const drafts = ref<Record<number, ResultDraft>>({})

/** The value's kind decides how it is edited: JSON for containers, an input for scalars. */
type Kind = 'json' | 'text' | 'number' | 'boolean'

function kindOf(value: unknown): Kind {
  if (Array.isArray(value) || isPlainObject(value)) return 'json'
  if (typeof value === 'number') return 'number'
  if (typeof value === 'boolean') return 'boolean'
  return 'text'
}

function initialText(value: unknown, kind: Kind): string {
  if (kind === 'text') return value === null || value === undefined ? '' : String(value)
  if (kind === 'boolean') return value === true ? 'true' : 'false'
  if (kind === 'number') return value === null || value === undefined ? '' : String(value)
  return JSON.stringify(value ?? null, null, 2)
}

function draftFor(conflict: DraftConflict): ResultDraft {
  return (
    drafts.value[conflict.change] ?? {
      text: '',
      value: null,
      error: 'no result yet',
    }
  )
}

// A new conflict set (a second save during resolution reopens the dialog with only the
// new conflicts) starts every result at "use mine".
watch(
  () => [props.isOpen, props.conflicts] as const,
  () => {
    if (!props.isOpen) return
    const next: Record<number, ResultDraft> = {}
    for (const conflict of props.conflicts) {
      const mine = props.mine[conflict.change]
      const kind = kindOf(mine)
      next[conflict.change] = { text: initialText(mine, kind), value: mine, error: null }
    }
    drafts.value = next
  },
  { immediate: true },
)

function kindFor(conflict: DraftConflict): Kind {
  return kindOf(props.mine[conflict.change])
}

function onResultInput(conflict: DraftConflict, text: string): void {
  drafts.value = {
    ...drafts.value,
    [conflict.change]: parseResult(conflict, text),
  }
}

/** Parse one conflict's result, keeping the error so Save can stay disabled. */
function parseResult(conflict: DraftConflict, text: string): ResultDraft {
  const kind = kindFor(conflict)
  const mine = props.mine[conflict.change]

  if (kind === 'text') return { text, value: text, error: null }

  if (kind === 'number') {
    const trimmed = text.trim()
    const value = Number(trimmed)
    if (trimmed === '' || !Number.isFinite(value)) {
      return { text, value: null, error: 'Enter a number.' }
    }
    return { text, value, error: null }
  }

  if (kind === 'boolean') {
    return { text, value: text === 'true', error: null }
  }

  try {
    const value: unknown = JSON.parse(text)
    if (Array.isArray(mine) && !Array.isArray(value)) {
      return {
        text,
        value: null,
        error: 'This conflict is about a list, so the result must be a list.',
      }
    }
    if (isPlainObject(mine) && !isPlainObject(value)) {
      return {
        text,
        value: null,
        error: 'This conflict is about an object, so the result must be an object.',
      }
    }
    return { text, value, error: null }
  } catch (error) {
    return {
      text,
      value: null,
      error: error instanceof Error ? error.message : 'not valid JSON',
    }
  }
}

function useTheirs(conflict: DraftConflict): void {
  const kind = kindOf(conflict.current)
  drafts.value = {
    ...drafts.value,
    [conflict.change]: {
      text: initialText(conflict.current, kind),
      value: conflict.current,
      error: null,
    },
  }
}

function useMine(conflict: DraftConflict): void {
  const mine = props.mine[conflict.change]
  const kind = kindOf(mine)
  drafts.value = {
    ...drafts.value,
    [conflict.change]: { text: initialText(mine, kind), value: mine, error: null },
  }
}

const complete = computed(() =>
  props.conflicts.every((conflict) => {
    const draft = drafts.value[conflict.change]
    return draft !== undefined && draft.error === null
  }),
)

const saveCount = computed(() => props.conflicts.length + props.otherChanges)

function submit(): void {
  if (!complete.value || props.pending) return
  const results = new Map<number, unknown>()
  for (const conflict of props.conflicts) {
    results.set(conflict.change, drafts.value[conflict.change]?.value ?? null)
  }
  emit('submit', results)
}

/** "you saw 0.5" / "you saw nothing" — the value this editor loaded. */
function sawText(conflict: DraftConflict): string {
  return conflict.wasPresent ? summarise(conflict.was) : 'nothing'
}

/** "you have 0.6" / "nothing" — what this editor wants. */
function mineText(conflict: DraftConflict): string {
  const mine = props.mine[conflict.change]
  return mine === undefined ? 'nothing' : summarise(mine)
}

/** Their side, named when the server still has the save that touched the path. */
function theirsLabel(conflict: DraftConflict): string {
  if (conflict.lastChangedBy !== null && conflict.lastChangedBy.actor !== '') {
    return conflict.lastChangedBy.actor
  }
  return 'Someone else'
}

function theirsText(conflict: DraftConflict): string {
  return conflict.currentPresent ? summarise(conflict.current) : 'nothing'
}

/** One-line rendering for the read-only columns; JSON for containers. */
function summarise(value: unknown): string {
  if (value === null) return 'null'
  if (Array.isArray(value)) return `[${value.length} ${value.length === 1 ? 'entry' : 'entries'}]`
  if (isPlainObject(value)) {
    const keys = Object.keys(value)
    return `{${keys.length} ${keys.length === 1 ? 'key' : 'keys'}}`
  }
  if (typeof value === 'string') return value === '' ? '""' : value
  return String(value)
}
</script>

<template>
  <IonModal :is-open="props.isOpen" data-testid="merge-conflicts" @did-dismiss="emit('dismiss')">
    <IonHeader>
      <IonToolbar>
        <IonTitle
          >Resolve {{ props.conflicts.length }} conflict{{
            props.conflicts.length === 1 ? '' : 's'
          }}</IonTitle
        >
        <IonButtons slot="end">
          <IonButton data-testid="merge-cancel" @click="emit('dismiss')">Cancel</IonButton>
        </IonButtons>
      </IonToolbar>
    </IonHeader>

    <IonContent class="ion-padding">
      <h2 class="merge__heading">
        {{ props.saves.length }} save{{ props.saves.length === 1 ? '' : 's' }} since you loaded this
        {{ props.subject }}
      </h2>
      <ol v-if="props.saves.length > 0" class="merge__saves" data-testid="merge-saves">
        <li v-for="save in props.saves" :key="save.revision">
          rev {{ save.revision }}
          <span class="merge__actor">{{ save.actor }}</span>
          {{ new Date(save.at).toLocaleTimeString() }}
          <span v-if="save.baseVersion !== null">built on version {{ save.baseVersion }}</span>
        </li>
      </ol>

      <p class="merge__note">
        These elements changed since you loaded this {{ props.subject }}. Everything else you
        changed will save as it is.
      </p>

      <section
        v-for="conflict in props.conflicts"
        :key="conflict.change"
        class="merge__conflict"
        :data-testid="`merge-conflict-${conflict.change}`"
      >
        <h3 class="merge__path" data-testid="merge-path">{{ pathLabel(conflict.path) }}</h3>
        <p class="merge__reason">{{ conflict.reason }}</p>

        <dl class="merge__values">
          <div class="merge__value">
            <dt>you saw</dt>
            <dd>{{ sawText(conflict) }}</dd>
          </div>
          <div class="merge__value">
            <dt>{{ theirsLabel(conflict) }} has</dt>
            <dd data-testid="merge-theirs">{{ theirsText(conflict) }}</dd>
          </div>
          <div class="merge__value">
            <dt>you have</dt>
            <dd>{{ mineText(conflict) }}</dd>
          </div>
        </dl>

        <!-- A container is edited as JSON in a textarea: side-by-side columns of two
             lists of objects are unreadable at a dialog's width. -->
        <label class="merge__result">
          <span>result</span>
          <textarea
            v-if="kindFor(conflict) === 'json'"
            class="merge__json"
            spellcheck="false"
            data-testid="merge-result"
            :value="draftFor(conflict).text"
            @input="onResultInput(conflict, ($event.target as HTMLTextAreaElement).value)"
          />
          <select
            v-else-if="kindFor(conflict) === 'boolean'"
            class="merge__input"
            data-testid="merge-result"
            :value="draftFor(conflict).text"
            @change="onResultInput(conflict, ($event.target as HTMLSelectElement).value)"
          >
            <option value="true">true</option>
            <option value="false">false</option>
          </select>
          <!-- Native controls rather than Ionic's: a dialog that pulls in IonInput and
               IonSelect doubles its own bundle for two inputs, and the design system
               styles these already. -->
          <input
            v-else
            class="merge__input"
            data-testid="merge-result"
            :type="kindFor(conflict) === 'number' ? 'number' : 'text'"
            :value="draftFor(conflict).text"
            @input="onResultInput(conflict, ($event.target as HTMLInputElement).value)"
          />
        </label>

        <p v-if="draftFor(conflict).error !== null" class="merge__error" role="alert">
          {{ draftFor(conflict).error }}
        </p>

        <div class="merge__choose">
          <IonButton
            size="small"
            fill="outline"
            data-testid="merge-use-theirs"
            @click="useTheirs(conflict)"
          >
            Use theirs
          </IonButton>
          <IonButton
            size="small"
            fill="outline"
            data-testid="merge-use-mine"
            @click="useMine(conflict)"
          >
            Use mine
          </IonButton>
        </div>
      </section>

      <p v-if="props.otherChanges > 0" class="merge__note" data-testid="merge-others">
        {{ props.otherChanges }} other change{{ props.otherChanges === 1 ? '' : 's' }} of yours will
        save as {{ props.otherChanges === 1 ? 'it is' : 'they are' }}.
      </p>

      <div class="merge__actions">
        <IonButton
          expand="block"
          data-testid="merge-save"
          :disabled="!complete || props.pending"
          @click="submit"
        >
          <IonSpinner v-if="props.pending" name="dots" />
          <span v-else>Save {{ saveCount }} change{{ saveCount === 1 ? '' : 's' }}</span>
        </IonButton>
        <IonButton
          expand="block"
          fill="clear"
          color="medium"
          data-testid="merge-discard"
          :disabled="props.pending"
          @click="emit('discard')"
        >
          Discard my changes and load theirs
        </IonButton>
      </div>

      <IonNote v-if="!complete" class="merge__note">
        Save is available once every conflict has a valid result.
      </IonNote>
    </IonContent>
  </IonModal>
</template>

<style scoped>
.merge__heading {
  font-size: 1rem;
  margin-bottom: 0.25rem;
}

.merge__saves {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-3) 1.25rem;
  padding: 0;
}

.merge__actor {
  color: var(--ds-text);
}

.merge__note {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.merge__conflict {
  border-top: 1px solid var(--ds-border);
  padding: var(--ds-space-3) 0;
}

.merge__path {
  font-family: var(--ds-font-mono);
  font-size: 0.95rem;
  margin: 0;
}

.merge__reason {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0.25rem 0;
}

.merge__values {
  display: grid;
  gap: var(--ds-space-2);
  grid-template-columns: repeat(3, minmax(0, 1fr));
  margin: var(--ds-space-2) 0;
}

.merge__value dt {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs, 0.75rem);
}

.merge__value dd {
  font-family: var(--ds-font-mono);
  font-size: 0.85rem;
  margin: 0;
  overflow-wrap: anywhere;
}

.merge__result {
  display: block;
  margin-top: var(--ds-space-2);
}

.merge__json {
  font-family: var(--ds-font-mono);
  font-size: 0.85rem;
  min-height: 8rem;
  width: 100%;
}

.merge__input {
  width: 100%;
}

.merge__choose {
  display: flex;
  gap: var(--ds-space-2);
  margin-top: var(--ds-space-2);
}

.merge__error {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-sm);
}

.merge__actions {
  margin-top: var(--ds-space-5);
}
</style>
