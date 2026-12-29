<script setup lang="ts">
import { computed, ref, useId, watch } from 'vue'

import {
  boundIsCount,
  boundKeywords,
  displayValue,
  fieldWarnings,
  nameProblem,
  parseBound,
  parseTyped,
  supportsDefault,
  supportsEnum,
  TYPE_LABELS,
  type FieldModel,
  type FieldType,
} from '@/config/schemaModel'

/**
 * One field of the visual schema editor: its name, type, whether it is
 * required, its bounds, its allowed values and its default.
 *
 * Text boxes hold what is being typed and commit on change (blur or Enter), so
 * the JSON beside them moves once per finished edit rather than on every key,
 * and a half-typed number is never written into the schema. A box whose text is
 * not a value says why under itself and commits nothing. When the schema moves
 * underneath (the JSON was edited, or a save normalised it), every box takes the
 * new value.
 */

const props = defineProps<{
  field: FieldModel
  /** Every field at this scope, to refuse a rename onto a taken name. */
  siblings: FieldModel[]
  types: Exclude<FieldType, 'custom'>[]
  readonly: boolean
  first: boolean
  last: boolean
  /**
   * Only the head line is shown: name, type, required, a summary of the rules and
   * the row controls. The details stay mounted (v-show), so a half-typed value or a
   * table's own collapsed columns survive collapsing.
   */
  collapsed: boolean
  /** Extra words for the collapsed summary that only the list knows: "3 columns · key id". */
  summaryExtra?: string
}>()

const emit = defineEmits<{
  rename: [to: string]
  type: [type: Exclude<FieldType, 'custom'>]
  required: [required: boolean]
  bound: [which: 'min' | 'max', value: number | null]
  enum: [values: unknown[] | null]
  default: [value: unknown]
  move: [offset: -1 | 1]
  remove: []
  toggle: []
}>()

const nameText = ref('')
const minText = ref('')
const maxText = ref('')
const defaultText = ref('')
const enumText = ref('')

const nameError = ref<string | null>(null)
const minError = ref<string | null>(null)
const maxError = ref<string | null>(null)
const defaultError = ref<string | null>(null)
const enumError = ref<string | null>(null)

function resetFromField(): void {
  nameText.value = props.field.name
  minText.value = props.field.min === null ? '' : String(props.field.min)
  maxText.value = props.field.max === null ? '' : String(props.field.max)
  defaultText.value = displayValue(props.field.defaultValue)
  nameError.value = null
  minError.value = null
  maxError.value = null
  defaultError.value = null
}

watch(() => props.field, resetFromField, { immediate: true, deep: true })

const bounds = computed(() => boundKeywords(props.field.type))
const boundUnit = computed(() => {
  if (props.field.type === 'string') return 'Length'
  if (props.field.type === 'table') return 'Rows'
  return null
})
const canEnum = computed(() => supportsEnum(props.field.type))
const canDefault = computed(() => supportsDefault(props.field.type))
const warnings = computed(() => fieldWarnings(props.field))
const inputErrors = computed(() =>
  [minError.value, maxError.value, defaultError.value].filter(
    (problem): problem is string => problem !== null,
  ),
)
const isCustom = computed(() => props.field.type === 'custom')

/** What a collapsed row says about its rules, so collapsing hides controls, not facts. */
const summary = computed(() => {
  const field = props.field
  const parts: string[] = []
  const unit = field.type === 'string' ? ' chars' : field.type === 'table' ? ' rows' : ''
  if (field.min !== null && field.max !== null) parts.push(`${field.min}–${field.max}${unit}`)
  else if (field.min !== null) parts.push(`≥ ${field.min}${unit}`)
  else if (field.max !== null) parts.push(`≤ ${field.max}${unit}`)
  if (field.enumValues !== null) {
    parts.push(
      `${field.enumValues.length} allowed value${field.enumValues.length === 1 ? '' : 's'}`,
    )
  }
  if (field.defaultValue !== undefined) parts.push(`default ${displayValue(field.defaultValue)}`)
  if (props.summaryExtra) parts.push(props.summaryExtra)
  return parts.join(' · ')
})

/** Problems in this row, counted on the head so a collapsed row cannot hide one. */
const problemCount = computed(
  () =>
    warnings.value.length +
    inputErrors.value.length +
    (enumError.value === null ? 0 : 1) +
    (nameError.value === null ? 0 : 1),
)

// Unique per row: two tables can each have a column called `id`.
const detailsId = useId()
const inputMode = computed(() =>
  props.field.type === 'integer' || boundIsCount(props.field.type) ? 'numeric' : 'decimal',
)

/** The value's JSON, which is how an enum member is matched and carried by a select. */
function token(value: unknown): string {
  return JSON.stringify(value) ?? ''
}

const enumTokens = computed(() => (props.field.enumValues ?? []).map(token))
const defaultToken = computed(() =>
  props.field.defaultValue === undefined ? '' : token(props.field.defaultValue),
)

function commitName(): void {
  const next = nameText.value.trim()
  if (next === props.field.name) {
    nameText.value = props.field.name
    nameError.value = null
    return
  }
  const problem = nameProblem(props.siblings, next, props.field.name)
  if (problem === 'empty') nameError.value = 'Enter a name.'
  else if (problem === 'taken') nameError.value = `There is already a field called ${next}.`
  else {
    nameError.value = null
    emit('rename', next)
  }
}

function commitBound(which: 'min' | 'max'): void {
  const text = which === 'min' ? minText.value : maxText.value
  const { value, problem } = parseBound(props.field.type, text)
  if (which === 'min') minError.value = problem
  else maxError.value = problem
  if (problem !== null) return
  if (value === (which === 'min' ? props.field.min : props.field.max)) return
  emit('bound', which, value)
}

function commitDefaultText(): void {
  const { value, problem } = parseTyped(props.field.type, defaultText.value)
  defaultError.value = problem
  if (problem !== null) return
  if (token(value) === defaultToken.value || (value === undefined && defaultToken.value === '')) {
    return
  }
  emit('default', value)
}

function onDefaultSelect(event: Event): void {
  const chosen = (event.target as HTMLSelectElement).value
  emit('default', chosen === '' ? undefined : (JSON.parse(chosen) as unknown))
}

function addEnumValue(): void {
  const { value, problem } = parseTyped(props.field.type, enumText.value)
  if (problem !== null) {
    enumError.value = problem
    return
  }
  if (value === undefined) {
    enumError.value = 'Enter a value to add.'
    return
  }
  if (enumTokens.value.includes(token(value))) {
    enumError.value = `${displayValue(value)} is already allowed.`
    return
  }
  enumError.value = null
  enumText.value = ''
  emit('enum', [...(props.field.enumValues ?? []), value])
}

function removeEnumValue(index: number): void {
  const values = [...(props.field.enumValues ?? [])]
  values.splice(index, 1)
  emit('enum', values.length === 0 ? null : values)
}

function onType(event: Event): void {
  emit('type', (event.target as HTMLSelectElement).value as Exclude<FieldType, 'custom'>)
}

function onEnter(event: KeyboardEvent): void {
  ;(event.target as HTMLInputElement).blur()
}
</script>

<template>
  <li
    class="field"
    :class="{ 'field--collapsed': collapsed }"
    :data-testid="`schema-field-${field.name}`"
  >
    <div class="field__head">
      <button
        type="button"
        class="field__toggle"
        :aria-expanded="!collapsed"
        :aria-controls="detailsId"
        :aria-label="`${collapsed ? 'Show' : 'Hide'} the rules for ${field.name}`"
        :title="collapsed ? 'Show rules' : 'Hide rules'"
        data-testid="field-toggle"
        @click="emit('toggle')"
      >
        <span class="field__chevron" aria-hidden="true">▸</span>
      </button>
      <div class="field__name">
        <input
          v-model="nameText"
          class="ds-control field__name-input"
          :aria-label="`Name of ${field.name}`"
          :aria-invalid="nameError !== null"
          :readonly="readonly"
          spellcheck="false"
          autocomplete="off"
          data-testid="field-name"
          @change="commitName"
          @keydown.enter.prevent="onEnter"
        />
      </div>

      <select
        v-if="!isCustom"
        class="ds-control field__type"
        :value="field.type"
        :disabled="readonly"
        :aria-label="`Type of ${field.name}`"
        data-testid="field-type"
        @change="onType"
      >
        <option v-for="type in types" :key="type" :value="type">{{ TYPE_LABELS[type] }}</option>
      </select>
      <span v-else class="field__custom" data-testid="field-type-custom">
        {{ field.shape }}
      </span>

      <label class="field__required">
        <input
          type="checkbox"
          :checked="field.required"
          :disabled="readonly"
          data-testid="field-required"
          @change="emit('required', ($event.target as HTMLInputElement).checked)"
        />
        Required
      </label>

      <div v-if="!readonly" class="field__actions">
        <button
          type="button"
          class="field__icon"
          :disabled="first"
          :aria-label="`Move ${field.name} up`"
          title="Move up"
          @click="emit('move', -1)"
        >
          ↑
        </button>
        <button
          type="button"
          class="field__icon"
          :disabled="last"
          :aria-label="`Move ${field.name} down`"
          title="Move down"
          @click="emit('move', 1)"
        >
          ↓
        </button>
        <button
          type="button"
          class="field__icon field__icon--danger"
          :aria-label="`Remove ${field.name}`"
          title="Remove"
          data-testid="field-remove"
          @click="emit('remove')"
        >
          ✕
        </button>
      </div>
    </div>

    <p v-if="nameError !== null" class="field__error" role="alert">{{ nameError }}</p>

    <p v-if="collapsed" class="field__summary" data-testid="field-summary">
      <span v-if="summary !== ''">{{ summary }}</span>
      <span v-else class="field__summary-none">No rules</span>
      <span v-if="problemCount > 0" class="field__problems" data-testid="field-problems">
        {{ problemCount }} {{ problemCount === 1 ? 'problem' : 'problems' }}
      </span>
    </p>

    <div v-show="!collapsed" :id="detailsId" class="field__details">
      <p v-if="isCustom" class="field__note">
        This field's shape has no visual controls. Edit its keywords in the JSON.
      </p>

      <div v-if="bounds !== null || canDefault" class="field__rules">
        <template v-if="bounds !== null">
          <label class="field__rule">
            <span class="field__rule-label">{{ boundUnit ? `${boundUnit} min` : 'Min' }}</span>
            <input
              v-model="minText"
              class="ds-control field__num"
              :inputmode="inputMode"
              :aria-label="`Minimum for ${field.name}`"
              :aria-invalid="minError !== null"
              :readonly="readonly"
              data-testid="field-min"
              @change="commitBound('min')"
              @keydown.enter.prevent="onEnter"
            />
          </label>
          <label class="field__rule">
            <span class="field__rule-label">{{ boundUnit ? `${boundUnit} max` : 'Max' }}</span>
            <input
              v-model="maxText"
              class="ds-control field__num"
              :inputmode="inputMode"
              :aria-label="`Maximum for ${field.name}`"
              :aria-invalid="maxError !== null"
              :readonly="readonly"
              data-testid="field-max"
              @change="commitBound('max')"
              @keydown.enter.prevent="onEnter"
            />
          </label>
        </template>

        <label v-if="canDefault" class="field__rule field__rule--wide">
          <span class="field__rule-label">Default</span>
          <select
            v-if="field.type === 'boolean' || field.enumValues !== null"
            class="ds-control"
            :value="defaultToken"
            :disabled="readonly"
            :aria-label="`Default for ${field.name}`"
            data-testid="field-default"
            @change="onDefaultSelect"
          >
            <option value="">No default</option>
            <template v-if="field.type === 'boolean'">
              <option value="true">Yes</option>
              <option value="false">No</option>
            </template>
            <template v-else>
              <option
                v-for="(member, index) in field.enumValues"
                :key="index"
                :value="token(member)"
              >
                {{ displayValue(member) }}
              </option>
            </template>
            <!-- A default the list no longer holds stays visible rather than
               silently reading as "No default". -->
            <option
              v-if="
                field.type !== 'boolean' &&
                defaultToken !== '' &&
                !enumTokens.includes(defaultToken)
              "
              :value="defaultToken"
            >
              {{ displayValue(field.defaultValue) }} (not allowed)
            </option>
          </select>
          <input
            v-else
            v-model="defaultText"
            class="ds-control"
            :inputmode="field.type === 'string' ? 'text' : 'decimal'"
            :aria-label="`Default for ${field.name}`"
            :aria-invalid="defaultError !== null"
            :readonly="readonly"
            placeholder="No default"
            data-testid="field-default"
            @change="commitDefaultText"
            @keydown.enter.prevent="onEnter"
          />
        </label>
      </div>

      <p v-for="(problem, index) in inputErrors" :key="index" class="field__error" role="alert">
        {{ problem }}
      </p>

      <div v-if="canEnum" class="field__enum">
        <span class="field__rule-label">Allowed values</span>
        <ul v-if="field.enumValues !== null" class="field__chips" data-testid="field-enum">
          <li v-for="(member, index) in field.enumValues" :key="token(member)" class="field__chip">
            <span>{{ displayValue(member) }}</span>
            <button
              v-if="!readonly"
              type="button"
              class="field__chip-remove"
              :aria-label="`Remove allowed value ${displayValue(member)} from ${field.name}`"
              @click="removeEnumValue(index)"
            >
              ✕
            </button>
          </li>
        </ul>
        <span v-else-if="readonly" class="field__any"
          >Any {{ TYPE_LABELS[field.type].toLowerCase() }}</span
        >
        <form v-if="!readonly" class="field__enum-add" @submit.prevent="addEnumValue">
          <input
            v-model="enumText"
            class="ds-control"
            :placeholder="
              field.enumValues === null ? 'Any value. Add one to limit them.' : 'Add a value'
            "
            :aria-label="`Add an allowed value to ${field.name}`"
            :aria-invalid="enumError !== null"
            data-testid="field-enum-input"
            @input="enumError = null"
          />
          <button type="submit" class="field__text-button" data-testid="field-enum-add">Add</button>
        </form>
      </div>
      <p v-if="enumError !== null" class="field__error" role="alert">{{ enumError }}</p>

      <ul v-if="warnings.length > 0" class="field__warnings" data-testid="field-warnings">
        <li v-for="warning in warnings" :key="warning">{{ warning }}</li>
      </ul>

      <slot />
    </div>
  </li>
</template>

<style scoped>
.field {
  border-top: 1px solid var(--ds-border);
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
  padding: var(--ds-space-3) 0;
}

.field:first-child {
  border-top: 0;
}

.field__head {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
}

/* The details keep the row's own column rhythm, now one level down. */
.field__details {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
}

.field--collapsed {
  gap: var(--ds-space-1);
  padding: var(--ds-space-2) 0;
}

.field__toggle {
  align-items: center;
  background: none;
  border: 1px solid transparent;
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text-muted);
  cursor: pointer;
  display: inline-flex;
  flex: none;
  height: var(--ds-control-height);
  justify-content: center;
  width: 1.75rem;
}

.field__toggle:hover {
  border-color: var(--ds-border);
  color: var(--ds-text);
}

.field__toggle:focus-visible {
  box-shadow: var(--ds-focus-ring);
  outline: none;
}

.field__chevron {
  display: inline-block;
  transition: transform 120ms ease;
}

.field__toggle[aria-expanded='true'] .field__chevron {
  transform: rotate(90deg);
}

@media (prefers-reduced-motion: reduce) {
  .field__chevron {
    transition: none;
  }
}

/* Lined up under the name, past the toggle. */
.field__summary {
  align-items: center;
  color: var(--ds-text-muted);
  display: flex;
  flex-wrap: wrap;
  font-size: var(--ds-font-size-sm);
  gap: var(--ds-space-2);
  margin: 0;
  padding-left: calc(1.75rem + var(--ds-space-2));
}

.field__summary-none {
  font-style: italic;
}

.field__problems {
  background: var(--ds-warn-soft);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-warn);
  font-weight: 600;
  padding: 0 var(--ds-space-2);
}

.field__name {
  flex: 1 1 6rem;
  min-width: 0;
}

.field__name-input {
  font-family: var(--ds-font-mono);
  font-weight: 600;
}

.field__type {
  flex: 0 1 9rem;
  width: auto;
}

.field__custom {
  background: var(--ds-neutral-soft);
  border-radius: var(--ds-radius-pill);
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  padding: var(--ds-space-1) var(--ds-space-3);
}

.field__required {
  align-items: center;
  color: var(--ds-text);
  cursor: pointer;
  display: inline-flex;
  font-size: var(--ds-font-size-sm);
  gap: var(--ds-space-1);
  white-space: nowrap;
}

.field__actions {
  display: flex;
  gap: var(--ds-space-1);
  margin-left: auto;
}

.field__icon {
  background: none;
  border: 1px solid transparent;
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text-muted);
  cursor: pointer;
  font-size: var(--ds-font-size-md);
  height: var(--ds-control-height);
  width: var(--ds-control-height);
}

.field__icon:hover:not(:disabled) {
  border-color: var(--ds-border);
  color: var(--ds-text);
}

.field__icon--danger:hover:not(:disabled) {
  color: var(--ds-danger);
}

.field__icon:disabled {
  cursor: not-allowed;
  opacity: 0.35;
}

.field__icon:focus-visible,
.field__chip-remove:focus-visible,
.field__text-button:focus-visible {
  box-shadow: var(--ds-focus-ring);
  outline: none;
}

.field__rules {
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3);
}

.field__rule {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-1);
  width: 7.5rem;
}

.field__rule--wide {
  flex: 1 1 12rem;
  width: auto;
}

.field__rule-label {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  font-weight: 600;
}

.field__num {
  font-variant-numeric: tabular-nums;
}

.field__enum {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-1);
}

.field__chips {
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-1);
  list-style: none;
  margin: 0;
  padding: 0;
}

.field__chip {
  align-items: center;
  background: var(--ds-accent-soft);
  border-radius: var(--ds-radius-pill);
  color: var(--ds-text);
  display: inline-flex;
  font-family: var(--ds-font-mono);
  font-size: var(--ds-font-size-sm);
  gap: var(--ds-space-1);
  padding: 0 var(--ds-space-1) 0 var(--ds-space-3);
}

.field__chip-remove {
  background: none;
  border: 0;
  border-radius: var(--ds-radius-pill);
  color: var(--ds-text-muted);
  cursor: pointer;
  padding: var(--ds-space-1) var(--ds-space-2);
}

.field__chip-remove:hover {
  color: var(--ds-danger);
}

.field__any {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.field__enum-add {
  display: flex;
  gap: var(--ds-space-2);
  max-width: 24rem;
}

.field__text-button {
  background: none;
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-accent);
  cursor: pointer;
  font-weight: 600;
  padding: 0 var(--ds-space-3);
}

.field__text-button:hover {
  border-color: var(--ds-accent);
}

.field__note {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.field__error {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.field__warnings {
  background: var(--ds-warn-soft);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text);
  font-size: var(--ds-font-size-sm);
  margin: 0;
  padding: var(--ds-space-2) var(--ds-space-3) var(--ds-space-2) var(--ds-space-6);
}
</style>
