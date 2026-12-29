<script setup lang="ts">
import { computed, ref, useId, watch } from 'vue'

import {
  labelValueProblem,
  labelsOf,
  refOf,
  refTableProblem,
  setLabels,
  setRef,
  supportsLabels,
  supportsRef,
  TYPE_LABELS,
  type FieldModel,
  type LabelEntry,
  type Schema,
} from '@/config/schemaModel'

/**
 * One column's table settings: `x-otomo-labels`, names for the values the
 * column holds, and `x-otomo-ref`, the table in another namespace whose row key
 * the value is (design/17 §2.1).
 *
 * The label list is edited as a draft and written when every row of it reads,
 * so a half-typed value never lands in the schema. Unlike `enum`, labels do not
 * limit the values: a value with no label stays valid.
 */

const props = defineProps<{
  schema: unknown
  table: string
  column: FieldModel
  readonly: boolean
  namespaces: string[]
}>()

const emit = defineEmits<{ update: [schema: Schema] }>()

const id = useId()

const canLabel = computed(() => supportsLabels(props.column.type))
const canRef = computed(() => supportsRef(props.column.type))

const labels = computed(() => labelsOf(props.schema, props.table, props.column.name))
const ref_ = computed(() => refOf(props.schema, props.table, props.column.name))

const draft = ref<LabelEntry[]>([])
const refNamespace = ref('')
const refTable = ref('')
const refTouched = ref(false)

watch(
  labels,
  (next) => {
    draft.value = (next ?? []).map((entry) => ({ ...entry }))
  },
  { immediate: true },
)

watch(
  ref_,
  (next) => {
    refNamespace.value = next?.namespace ?? ''
    refTable.value = next?.table ?? ''
    refTouched.value = false
  },
  { immediate: true },
)

const problems = computed(() =>
  draft.value.map((entry) => labelValueProblem(props.column.type, entry.value)),
)
const duplicates = computed(() => {
  const seen = new Map<string, number>()
  for (const entry of draft.value) {
    const value = entry.value.trim()
    seen.set(value, (seen.get(value) ?? 0) + 1)
  }
  return draft.value.map((entry) => (seen.get(entry.value.trim()) ?? 0) > 1)
})

function commitLabels(): void {
  if (problems.value.some((problem) => problem !== null)) return
  if (duplicates.value.some(Boolean)) return
  emit('update', setLabels(props.schema, props.table, props.column.name, draft.value))
}

function addLabel(): void {
  draft.value.push({ value: '', label: '' })
}

function removeLabel(index: number): void {
  draft.value.splice(index, 1)
  commitLabels()
}

const refTableError = computed(() =>
  refTouched.value && refNamespace.value.trim() !== ''
    ? refTableProblem(refTable.value.trim())
    : null,
)

function commitRef(): void {
  refTouched.value = true
  const namespace = refNamespace.value.trim()
  // `/rows` is the conventional table (design/17 §1), so an empty box means it.
  const table = refTable.value.trim() === '' && namespace !== '' ? '/rows' : refTable.value.trim()
  if (namespace !== '') refTable.value = table
  if (namespace === '') {
    if (ref_.value !== null)
      emit('update', setRef(props.schema, props.table, props.column.name, null))
    return
  }
  if (refTableProblem(table) !== null) return
  if (ref_.value?.namespace === namespace && ref_.value.table === table) return
  emit('update', setRef(props.schema, props.table, props.column.name, { namespace, table }))
}

function clearRef(): void {
  emit('update', setRef(props.schema, props.table, props.column.name, null))
}

const summary = computed(() => {
  const parts: string[] = []
  if (labels.value !== null) {
    parts.push(`${labels.value.length} label${labels.value.length === 1 ? '' : 's'}`)
  }
  if (ref_.value !== null) parts.push(`refers to ${ref_.value.namespace}${ref_.value.table}`)
  return parts.length === 0 ? 'No labels or reference' : parts.join(', ')
})
</script>

<template>
  <details class="column" :data-testid="`column-settings-${column.name}`">
    <summary class="column__summary">
      <span class="column__name">{{ column.name }}</span>
      <span class="column__type">{{ TYPE_LABELS[column.type] }}</span>
      <span class="column__state">{{ summary }}</span>
    </summary>

    <div class="column__body">
      <p v-if="!canLabel && !canRef" class="column__note">
        This column's type has no table settings.
      </p>

      <section v-if="canLabel" class="column__section" :aria-labelledby="`${id}-labels`">
        <h4 :id="`${id}-labels`" class="column__heading">Value labels</h4>
        <p class="column__note">
          Names shown for values in the table editor. Values without a label are still allowed.
        </p>
        <ul v-if="draft.length > 0" class="column__labels" data-testid="column-labels">
          <li v-for="(entry, index) in draft" :key="index" class="column__label-row">
            <input
              v-model="entry.value"
              class="ds-control column__label-value"
              :placeholder="column.type === 'integer' ? '7' : 'value'"
              :inputmode="column.type === 'integer' ? 'numeric' : 'text'"
              :aria-label="`Value ${index + 1} of ${column.name}`"
              :aria-invalid="entry.value !== '' && (problems[index] !== null || duplicates[index])"
              :readonly="readonly"
              data-testid="label-value"
              @change="commitLabels"
            />
            <span class="column__arrow" aria-hidden="true">shows as</span>
            <input
              v-model="entry.label"
              class="ds-control"
              placeholder="Label"
              :aria-label="`Label for value ${index + 1} of ${column.name}`"
              :readonly="readonly"
              data-testid="label-text"
              @change="commitLabels"
            />
            <button
              v-if="!readonly"
              type="button"
              class="column__icon"
              :aria-label="`Remove label ${index + 1} of ${column.name}`"
              @click="removeLabel(index)"
            >
              ✕
            </button>
            <p
              v-if="entry.value !== '' && (problems[index] !== null || duplicates[index])"
              class="column__error"
              role="alert"
            >
              {{ problems[index] ?? `${entry.value.trim()} has more than one label.` }}
            </p>
          </li>
        </ul>
        <button
          v-if="!readonly"
          type="button"
          class="column__text-button"
          data-testid="label-add"
          @click="addLabel"
        >
          Add a label
        </button>
      </section>

      <section v-if="canRef" class="column__section" :aria-labelledby="`${id}-ref`">
        <h4 :id="`${id}-ref`" class="column__heading">Reference</h4>
        <p class="column__note">The value is the row key of a row in another namespace's table.</p>
        <div class="column__ref">
          <label class="column__ref-field">
            <span class="column__label">Namespace</span>
            <input
              v-model="refNamespace"
              class="ds-control"
              :list="`${id}-namespaces`"
              placeholder="None"
              spellcheck="false"
              autocomplete="off"
              :readonly="readonly"
              :aria-label="`Namespace ${column.name} refers to`"
              data-testid="ref-namespace"
              @change="commitRef"
            />
            <datalist :id="`${id}-namespaces`">
              <option v-for="name in namespaces" :key="name" :value="name" />
            </datalist>
          </label>
          <label class="column__ref-field column__ref-field--narrow">
            <span class="column__label">Table</span>
            <input
              v-model="refTable"
              class="ds-control"
              placeholder="/rows"
              spellcheck="false"
              autocomplete="off"
              :readonly="readonly"
              :aria-label="`Table ${column.name} refers to`"
              :aria-invalid="refTableError !== null"
              data-testid="ref-table"
              @change="commitRef"
            />
          </label>
          <button
            v-if="!readonly && ref_ !== null"
            type="button"
            class="column__text-button column__ref-clear"
            data-testid="ref-clear"
            @click="clearRef"
          >
            Remove reference
          </button>
        </div>
        <p v-if="refTableError !== null" class="column__error" role="alert">{{ refTableError }}</p>
      </section>
    </div>
  </details>
</template>

<style scoped>
.column {
  border-top: 1px solid var(--ds-border);
}

.column:first-child {
  border-top: 0;
}

.column__summary {
  align-items: baseline;
  cursor: pointer;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  padding: var(--ds-space-2) 0;
}

.column__summary:focus-visible {
  border-radius: var(--ds-radius-sm);
  box-shadow: var(--ds-focus-ring);
  outline: none;
}

.column__name {
  font-family: var(--ds-font-mono);
  font-weight: 600;
}

.column__type {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.column__state {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin-left: auto;
}

.column__body {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-4);
  padding: var(--ds-space-1) 0 var(--ds-space-4) var(--ds-space-4);
}

.column__section {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
}

.column__heading {
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.column__note {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.column__labels {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
  list-style: none;
  margin: 0;
  padding: 0;
}

.column__label-row {
  align-items: center;
  display: grid;
  gap: var(--ds-space-2);
  grid-template-columns: 7rem auto minmax(0, 1fr) auto;
}

.column__label-value {
  font-family: var(--ds-font-mono);
}

.column__arrow {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
}

.column__label-row .column__error {
  grid-column: 1 / -1;
}

.column__ref {
  align-items: flex-end;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
}

.column__ref-field {
  display: flex;
  flex: 1 1 12rem;
  flex-direction: column;
  gap: var(--ds-space-1);
}

.column__ref-field--narrow {
  flex: 0 1 8rem;
}

.column__label {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  font-weight: 600;
}

.column__icon {
  background: none;
  border: 1px solid transparent;
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text-muted);
  cursor: pointer;
  height: var(--ds-control-height);
  width: var(--ds-control-height);
}

.column__icon:hover {
  border-color: var(--ds-border);
  color: var(--ds-danger);
}

.column__text-button {
  align-self: flex-start;
  background: none;
  border: 0;
  border-radius: var(--ds-radius-sm);
  color: var(--ds-accent);
  cursor: pointer;
  font-weight: 600;
  padding: var(--ds-space-1) 0;
}

.column__ref-clear {
  align-self: center;
}

.column__text-button:hover {
  text-decoration: underline;
}

.column__icon:focus-visible,
.column__text-button:focus-visible {
  box-shadow: var(--ds-focus-ring);
  outline: none;
}

.column__error {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}
</style>
