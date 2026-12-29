<script setup lang="ts">
import {
  IonButton,
  IonInput,
  IonNote,
  IonSelect,
  IonSelectOption,
  IonText,
  IonToggle,
} from '@ionic/vue'
import { computed, ref, watch } from 'vue'

import type { ValidationIssue } from '@/api/config'
import { describeValue, diffDocuments, type DocumentChange } from '@/config/diff'
import {
  fieldFor,
  propertiesOf,
  requiredOf,
  type FormField,
  type TablePresentation,
} from '@/config/presentation'
import {
  controlFor,
  enumOptions,
  helpFor,
  isReadOnly,
  labelAndUnit,
  memberForToken,
  numberFrom,
  textFor,
  tokenForValue,
} from '@/config/controls'
import { fieldOf, messagesFor, withField } from '@/config/document'
import ImageField from '@/config/ImageField.vue'
import RawJsonEditor from '@/config/RawJsonEditor.vue'
import { encodeSegment } from '@/config/table'
import TableControl from '@/config/TableControl.vue'

/**
 * One field of a schema-driven form.
 *
 * The control comes from the schema (`controlFor`) and nothing about it is
 * specific to a game: the whole point of the Config design is that a namespace is
 * arbitrary JSON plus its own schema, so a form generated from it is what makes
 * an editor possible without the SPA knowing any project's tables.
 *
 * This component is also its own recursion. An array of scalars is a repeater of
 * one control per item, and that control is the same decision applied to the
 * item's schema, so it renders one of itself per item. The recursion terminates
 * because `controlFor` never answers `scalars` for a scalar item schema: an array
 * of arrays is `json`.
 *
 * The same recursion draws an object that declares its properties, as a fieldset
 * of one of these per property, and an array of such objects is handed to
 * TableControl. Both stop at MAX_DEPTH, past which a container is raw JSON again:
 * a form nested five deep is harder to read than the JSON it stands for.
 *
 * It emits the VALUE, never a serialised form of it, and it emits `undefined` to
 * say "this field should not be in the document". The owner of the document
 * decides what that means, which is what keeps absent and null distinct all the
 * way to the saved JSON.
 */

const props = withDefaults(
  defineProps<{
    field: FormField
    /** The JSON Pointer of this field, for matching validation issues to it. */
    pointer: string
    value: unknown
    issues?: ValidationIssue[]
    disabled?: boolean
    /** Table layouts from the presentation envelope, by pointer. */
    tables?: Record<string, TablePresentation>
    /** The editor's unsaved changes, so a table can mark the cells they touch. */
    changes?: DocumentChange[]
    /** How many containers this field is inside. */
    depth?: number
    /**
     * Compare against `baseline` (the saved value) and mark the field when it
     * differs. Off by default: a field in a cell editor has nothing to compare to.
     */
    compare?: boolean
    baseline?: unknown
    /** The namespace being edited, so a table can keep its Columns choices. */
    namespace?: string
  }>(),
  {
    issues: () => [],
    disabled: false,
    tables: () => ({}),
    changes: () => [],
    depth: 0,
    compare: false,
    baseline: undefined,
    namespace: undefined,
  },
)

const emit = defineEmits<{ 'update:value': [value: unknown] }>()

const MAX_DEPTH = 4

const SCALAR_KINDS = new Set<string>([
  'string',
  'date',
  'integer',
  'number',
  'boolean',
  'enum',
  'image',
])

const kind = computed(() => {
  const control = controlFor(props.field.schema)
  if ((control === 'object' || control === 'table') && props.depth >= MAX_DEPTH) return 'json'
  return control
})
const messages = computed(() =>
  // A fieldset's children show their own issues, so a fieldset shows only the
  // ones about the object itself. A table lists everything under it.
  kind.value === 'object'
    ? props.issues.filter((issue) => issue.pointer === props.pointer).map((issue) => issue.message)
    : messagesFor(props.issues, props.pointer),
)

const options = computed(() => enumOptions(props.field.schema))

/** The label without a trailing "(unit)", and the unit as a suffix. */
const shown = computed(() => labelAndUnit(props.field.schema, props.field.label))
const help = computed(() => helpFor(props.field.schema))
const readOnly = computed(() => isReadOnly(props.field.schema))
/** Scalars are one control and sit two to a row; containers take the full width. */
const wide = computed(() => !SCALAR_KINDS.has(kind.value))
/** The raw key, beside the label, unless the label already says it. */
const showKey = computed(() => shown.value.label.toLowerCase() !== props.field.name.toLowerCase())
const helpId = computed(() => `help-${props.pointer.replace(/[^A-Za-z0-9_-]/g, '-')}`)

/** The saved value differs from the one in hand. Containers mark their own cells. */
const edited = computed(
  () =>
    props.compare &&
    SCALAR_KINDS.has(kind.value) &&
    diffDocuments(props.baseline, props.value).length > 0,
)

/** What a value reads like beside the input: enum members by their label. */
function spell(value: unknown): string {
  if (value === undefined) return 'not set'
  const member = options.value.find((option) => option.token === tokenForValue(value))
  if (member !== undefined) return member.label
  if (typeof value === 'string') return value === '' ? 'empty' : value
  if (typeof value === 'boolean') return value ? 'on' : 'off'
  return describeValue(value)
}

const was = computed(() => (edited.value ? spell(props.baseline) : null))
const defaultText = computed(() =>
  props.field.schema.default === undefined ? null : spell(props.field.schema.default),
)

/**
 * What a number field is showing.
 *
 * A local buffer, because a half-typed number is not a value: `-` and `1.` are
 * on the way to a number and are not one yet. Committing only complete numbers
 * means the document never holds something the schema's `type` rejects, and the
 * buffer is what keeps the character a person just typed on screen.
 */
const draft = ref<string | null>(null)

watch(
  () => props.value,
  () => {
    // The document changed under us (a reload, a conflict, a revert), so
    // whatever was half-typed is no longer describing this field.
    draft.value = null
  },
)

const numberText = computed(() => draft.value ?? textFor(props.value))

function onNumber(text: string | number | null | undefined): void {
  const raw = String(text ?? '')
  const outcome = numberFrom(raw, kind.value === 'integer')
  if (outcome.kind === 'value') {
    draft.value = null
    emit('update:value', outcome.value)
    return
  }
  if (outcome.kind === 'empty') {
    draft.value = null
    emit('update:value', undefined)
    return
  }
  draft.value = raw
}

function onText(text: string | number | null | undefined): void {
  const raw = String(text ?? '')
  emit('update:value', raw === '' ? undefined : raw)
}

function onDate(text: string | number | null | undefined): void {
  const raw = String(text ?? '')
  emit('update:value', raw === '' ? undefined : raw)
}

function onEnum(token: string | number | null | undefined): void {
  if (token === '' || token === null || token === undefined) {
    emit('update:value', undefined)
    return
  }
  const member = memberForToken(String(token))
  emit('update:value', member === undefined ? undefined : member)
}

function onToggle(checked: unknown): void {
  emit('update:value', checked === true)
}

// ---------------------------------------------------------------------------
// Arrays of scalars
// ---------------------------------------------------------------------------

const items = computed<unknown[]>(() => (Array.isArray(props.value) ? props.value : []))

/**
 * The item's schema as a field of its own, so the repeater renders the same
 * component rather than a second implementation of "a string input".
 */
const itemField = computed<FormField>(() => {
  const schema = props.field.schema
  const items = schema.items
  return {
    name: props.field.name,
    label: props.field.label,
    required: false,
    schema: typeof items === 'object' && items !== null ? (items as Record<string, unknown>) : {},
  }
})

function setItem(index: number, value: unknown): void {
  const next = [...items.value]
  // An item emptied to nothing is removed rather than left as a hole: an array
  // with an undefined in the middle cannot survive JSON.stringify, and a
  // placeholder `null` would be a value the person did not type.
  if (value === undefined) next.splice(index, 1)
  else next[index] = value
  emit('update:value', next)
}

function addItem(): void {
  emit('update:value', [...items.value, null])
}

function removeItem(index: number): void {
  const next = [...items.value]
  next.splice(index, 1)
  emit('update:value', next)
}

// ---------------------------------------------------------------------------
// Objects that declare their properties
// ---------------------------------------------------------------------------

const childFields = computed<FormField[]>(() => {
  const properties = propertiesOf(props.field.schema)
  const required = requiredOf(props.field.schema)
  return Object.keys(properties).map((name) => fieldFor(name, properties[name], required))
})

function setChild(name: string, value: unknown): void {
  const next = withField(props.value, name, value)
  // An object emptied of every key is left out rather than stored as `{}`, the
  // same as a scalar field emptied to nothing, unless the schema requires it.
  emit('update:value', Object.keys(next).length === 0 && !props.field.required ? undefined : next)
}

// ---------------------------------------------------------------------------
// The raw sub-editor, for what the form cannot lay out
// ---------------------------------------------------------------------------

const rawText = ref('')
const rawError = ref<string | null>(null)

watch(
  () => props.value,
  () => {
    rawText.value = JSON.stringify(props.value ?? null, null, 2)
    rawError.value = null
  },
  { immediate: true },
)

function onRaw(text: string): void {
  rawText.value = text
  try {
    emit('update:value', JSON.parse(text))
    rawError.value = null
  } catch {
    // The editor keeps what was typed and says so. Refusing to emit leaves the
    // last valid value in the document, which is the honest state while the text
    // is unparsable.
    rawError.value = 'Not valid JSON yet. The last valid value is still in the document.'
  }
}
</script>

<template>
  <div
    class="field"
    :class="{
      'field--wide': wide,
      'field--edited': edited,
      'field--readonly': readOnly,
    }"
    :data-edited="edited ? 'true' : undefined"
  >
    <!-- The readable label with the raw key BESIDE it, on one line (a reader who
         must write a query or read a diff needs the key). Containers draw their
         own, in the legend or the group heading. -->
    <div v-if="!wide" class="field__head">
      <span class="field__label">
        {{ shown.label
        }}<span v-if="field.required" class="field__required" aria-hidden="true">*</span>
      </span>
      <code v-if="showKey" class="field__key">{{ field.name }}</code>
      <span v-if="readOnly" class="field__tag" data-testid="field-readonly">read-only</span>
    </div>

    <div v-if="kind === 'string'" class="field__control">
      <IonInput
        :model-value="textFor(value)"
        :aria-label="field.label"
        :aria-describedby="help !== null ? helpId : undefined"
        fill="outline"
        :required="field.required"
        :readonly="readOnly"
        :disabled="disabled"
        @update:model-value="onText"
      >
        <span v-if="shown.unit !== null" v-bind="{ slot: 'end' }" class="field__suffix">{{
          shown.unit
        }}</span>
      </IonInput>
    </div>

    <div v-else-if="kind === 'image'" class="field__control">
      <ImageField
        :value="value"
        :label="field.label"
        :disabled="disabled || readOnly"
        @update:value="(next) => emit('update:value', next)"
      />
    </div>

    <div v-else-if="kind === 'date'" class="field__control">
      <IonInput
        :model-value="textFor(value)"
        :aria-label="field.label"
        :aria-describedby="help !== null ? helpId : undefined"
        fill="outline"
        type="date"
        :required="field.required"
        :readonly="readOnly"
        :disabled="disabled"
        @update:model-value="onDate"
      />
    </div>

    <div v-else-if="kind === 'integer' || kind === 'number'" class="field__control">
      <IonInput
        :model-value="numberText"
        :aria-label="field.label"
        :aria-describedby="help !== null ? helpId : undefined"
        fill="outline"
        type="number"
        inputmode="decimal"
        :step="kind === 'integer' ? '1' : 'any'"
        :required="field.required"
        :readonly="readOnly"
        :disabled="disabled"
        @update:model-value="onNumber"
        @ion-blur="draft = null"
      >
        <span v-if="shown.unit !== null" v-bind="{ slot: 'end' }" class="field__suffix">{{
          shown.unit
        }}</span>
      </IonInput>
    </div>

    <div v-else-if="kind === 'boolean'" class="field__control">
      <IonToggle
        :model-value="value === true"
        :aria-label="field.label"
        :disabled="disabled || readOnly"
        justify="start"
        @update:model-value="onToggle"
      >
        {{ value === true ? 'On' : 'Off' }}
      </IonToggle>
    </div>

    <div v-else-if="kind === 'enum'" class="field__control">
      <IonSelect
        :model-value="tokenForValue(value)"
        :aria-label="field.label"
        fill="outline"
        placeholder="Not set"
        :disabled="disabled || readOnly"
        @update:model-value="onEnum"
      >
        <IonSelectOption v-for="option in options" :key="option.token" :value="option.token">
          {{ option.label }}
        </IonSelectOption>
      </IonSelect>
    </div>

    <div v-else-if="kind === 'scalars'" class="field__group">
      <p class="field__head">
        <span class="field__label">{{ field.label }}</span>
        <code v-if="field.label !== field.name" class="field__key">{{ field.name }}</code>
      </p>
      <p v-if="help !== null" class="field__help">{{ help }}</p>
      <div v-for="(item, index) in items" :key="index" class="field__repeater-row">
        <SchemaField
          :field="itemField"
          :pointer="`${pointer}/${index}`"
          :value="item"
          :issues="issues"
          :disabled="disabled"
          @update:value="(next) => setItem(index, next)"
        />
        <IonButton
          fill="clear"
          color="danger"
          size="small"
          :aria-label="`Remove ${field.label} item ${index + 1}`"
          @click="removeItem(index)"
        >
          Remove
        </IonButton>
      </div>
      <IonButton size="small" fill="outline" :disabled="disabled" @click="addItem">
        Add {{ field.label }}
      </IonButton>
    </div>

    <fieldset v-else-if="kind === 'object'" class="field__group field__fieldset">
      <legend class="field__head">
        <span class="field__label">{{ field.label }}</span>
        <code v-if="field.label !== field.name" class="field__key">{{ field.name }}</code>
      </legend>
      <p v-if="help !== null" class="field__help">{{ help }}</p>
      <div class="field__grid">
        <SchemaField
          v-for="child in childFields"
          :key="child.name"
          :field="child"
          :pointer="`${pointer}/${encodeSegment(child.name)}`"
          :value="fieldOf(value, child.name)"
          :issues="issues"
          :disabled="disabled"
          :tables="tables"
          :changes="changes"
          :namespace="namespace"
          :depth="depth + 1"
          :compare="compare"
          :baseline="fieldOf(baseline, child.name)"
          @update:value="(next) => setChild(child.name, next)"
        />
      </div>
    </fieldset>

    <TableControl
      v-else-if="kind === 'table'"
      :field="field"
      :pointer="pointer"
      :value="value"
      :issues="issues"
      :changes="changes"
      :presentation="tables[pointer]"
      :namespace="namespace"
      :disabled="disabled"
      :depth="depth"
      @update:value="(next) => emit('update:value', next)"
    />

    <div v-else class="field__group">
      <p class="field__head">
        <span class="field__label">{{ field.label }}</span>
        <code v-if="field.label !== field.name" class="field__key">{{ field.name }}</code>
      </p>
      <IonNote class="field__hint">
        This field's shape is not one the form lays out, so it is edited as JSON.
      </IonNote>
      <RawJsonEditor
        :model-value="rawText"
        :readonly="disabled"
        :aria-label="`${field.label} as JSON`"
        @update:model-value="onRaw"
      />
      <IonText v-if="rawError !== null" color="danger">
        <p class="field__message">{{ rawError }}</p>
      </IonText>
    </div>

    <!-- An edited value says what it was, and what the schema's default is, next
         to the input rather than in a tooltip. -->
    <p v-if="edited" class="field__was" data-testid="field-was">
      <span>was {{ was }}</span>
      <span v-if="defaultText !== null"> &middot; default {{ defaultText }}</span>
    </p>

    <!-- Inline help: always visible, a line or two under the field. -->
    <p v-if="help !== null && !wide" :id="helpId" class="field__help">{{ help }}</p>

    <!-- A table lists its own problems, row by row, so they are not repeated
         here. -->
    <IonText v-if="messages.length > 0 && kind !== 'table'" color="danger" role="alert">
      <p v-for="message in messages" :key="message" class="field__message">
        {{ field.label }} {{ message }}
      </p>
    </IonText>
  </div>
</template>

<style scoped>
.field {
  min-width: 0;
}

/* Containers (objects, tables, repeaters, raw JSON) take the whole row. */
.field--wide {
  grid-column: 1 / -1;
}

.field__head {
  align-items: baseline;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-1) var(--ds-space-2);
  margin: 0 0 var(--ds-space-1);
}

.field__label {
  color: var(--ds-text);
  font-family: var(--ds-font-heading);
  font-size: var(--ds-font-size-md);
  font-weight: 700;
}

.field__required {
  color: var(--ds-text-muted);
  margin-left: 2px;
}

/* The raw key sits on the label line, muted, in mono. */
.field__key {
  color: var(--ds-text-muted);
  font-family: var(--app-font-mono);
  font-size: var(--ds-font-size-xs);
}

.field__tag {
  background: var(--ds-neutral-soft);
  border-radius: var(--ds-radius-pill);
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  font-weight: 600;
  margin-left: auto;
  padding: 0 var(--ds-space-2);
}

.field__control ion-input,
.field__control ion-select {
  --border-radius: var(--ds-radius-md);
  --border-color: var(--ds-border-strong);
  --background: var(--ds-surface);
  --color: var(--ds-text);
  --highlight-color-focused: var(--ds-accent);
  min-height: var(--ds-control-height);
}

.field__suffix {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  padding-right: var(--ds-space-2);
}

/* A value that differs from the saved one: an accent border, never amber (amber
 * means Degraded). */
.field--edited .field__control ion-input,
.field--edited .field__control ion-select {
  --border-color: var(--ds-accent);
  --border-width: 2px;
  --background: var(--ds-accent-soft);
}

.field__was {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  font-variant-numeric: tabular-nums;
  margin: var(--ds-space-1) 0 0;
}

.field__was span:first-child {
  color: var(--ds-accent);
  font-weight: 600;
}

/* Read-only must not look editable: sunken, borderless, tagged. */
.field--readonly .field__control ion-input,
.field--readonly .field__control ion-select {
  --background: var(--ds-surface-sunken);
  --border-width: 0;
  --color: var(--ds-text-muted);
}

.field__help {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  line-height: var(--ds-line-height-normal);
  margin: var(--ds-space-1) 0 0;
  max-width: 60ch;
}

.field__group {
  margin: 0;
}

.field__hint {
  display: block;
  font-size: var(--ds-font-size-xs);
  margin-bottom: var(--ds-space-1);
}

.field__message {
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-1) 0 0;
}

.field__fieldset {
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-md);
  min-width: 0;
  padding: var(--ds-space-2) var(--ds-space-4) var(--ds-space-4);
}

.field__fieldset > .field__head {
  float: none;
  padding: 0 var(--ds-space-1);
}

.field__grid {
  display: grid;
  gap: var(--ds-space-4);
  grid-template-columns: minmax(0, 1fr);
}

.field__repeater-row {
  align-items: center;
  display: flex;
  gap: var(--ds-space-2);
}

.field__repeater-row .field {
  flex: 1;
}

@media (min-width: 1100px) {
  .field__grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
</style>
