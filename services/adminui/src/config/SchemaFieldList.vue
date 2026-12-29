<script setup lang="ts">
import { computed, ref } from 'vue'

import SchemaFieldRow from '@/config/SchemaFieldRow.vue'
import {
  addField,
  freshName,
  moveField,
  readFields,
  removeField,
  renameField,
  setBound,
  setDefault,
  setEnum,
  setFieldType,
  setRequired,
  tableKeyOf,
  tableScope,
  TYPE_LABELS,
  type FieldModel,
  type FieldType,
  type Schema,
  type Scope,
} from '@/config/schemaModel'

/**
 * The fields at one scope of a schema: the document's own properties, or the
 * columns of a table. Each row's edit becomes a new schema through the pure
 * functions in `schemaModel.ts` and goes up as `update`; this component keeps
 * no copy of the schema, so it always shows what the JSON says.
 *
 * A table field gets the `table` slot under its row, which is where the parent
 * draws the table's columns and settings.
 */

const props = defineProps<{
  schema: unknown
  scope: Scope
  types: Exclude<FieldType, 'custom'>[]
  readonly: boolean
  /** What one field is called here: "field" or "column". */
  noun: string
}>()

const emit = defineEmits<{ update: [schema: Schema] }>()

defineSlots<{ table(props: { field: FieldModel }): unknown }>()

const fields = computed<FieldModel[]>(() => readFields(props.schema, props.scope) ?? [])

const newType = ref<Exclude<FieldType, 'custom'>>('string')

/**
 * Past this many fields, a list starts with every row collapsed to its head line, so
 * a table of twenty columns reads as a list of names rather than a wall of controls.
 * A short list starts open, because there is nothing to tidy.
 */
const COLLAPSE_OVER = 4

/**
 * Whether each row is collapsed, by field name. A name not in the map has not been
 * seen yet and takes the default for the list's length; the map is view state only
 * and never reaches the schema.
 */
const collapsedByName = ref(new Map<string, boolean>())

function isCollapsed(name: string): boolean {
  return collapsedByName.value.get(name) ?? fields.value.length > COLLAPSE_OVER
}

function setCollapsed(name: string, collapsed: boolean): void {
  const next = new Map(collapsedByName.value)
  next.set(name, collapsed)
  collapsedByName.value = next
}

function setAll(collapsed: boolean): void {
  collapsedByName.value = new Map(fields.value.map((field) => [field.name, collapsed]))
}

const allCollapsed = computed(() => fields.value.every((field) => isCollapsed(field.name)))
const allExpanded = computed(() => fields.value.every((field) => !isCollapsed(field.name)))

/** A table's collapsed head says how big it is and what identifies a row. */
function summaryExtra(field: FieldModel): string | undefined {
  if (field.type !== 'table') return undefined
  const columns = readFields(props.schema, tableScope(field.name))?.length ?? 0
  const key = tableKeyOf(props.schema, field.name)
  const parts = [`${columns} column${columns === 1 ? '' : 's'}`]
  if (key !== null) parts.push(`key ${key}`)
  return parts.join(' · ')
}

function add(): void {
  const name = freshName(fields.value, props.noun === 'column' ? 'column' : 'field')
  // A new field opens: its rules are what the person is about to set.
  setCollapsed(name, false)
  emit('update', addField(props.schema, props.scope, name, newType.value))
}

function rename(from: string, to: string): void {
  // The row keeps its open or closed state under its new name.
  setCollapsed(to, isCollapsed(from))
  emit('update', renameField(props.schema, props.scope, from, to))
}

function remove(name: string): void {
  emit('update', removeField(props.schema, props.scope, name))
}
</script>

<template>
  <div class="fields">
    <div v-if="fields.length > 1" class="fields__bar">
      <span class="fields__count">{{ fields.length }} {{ noun }}s</span>
      <button
        type="button"
        class="fields__bar-button"
        :disabled="allExpanded"
        :data-testid="`expand-all-${noun}s`"
        @click="setAll(false)"
      >
        Expand all
      </button>
      <button
        type="button"
        class="fields__bar-button"
        :disabled="allCollapsed"
        :data-testid="`collapse-all-${noun}s`"
        @click="setAll(true)"
      >
        Collapse all
      </button>
    </div>
    <ul v-if="fields.length > 0" class="fields__list">
      <SchemaFieldRow
        v-for="(field, index) in fields"
        :key="field.name"
        :field="field"
        :siblings="fields"
        :types="types"
        :readonly="readonly"
        :first="index === 0"
        :last="index === fields.length - 1"
        :collapsed="isCollapsed(field.name)"
        :summary-extra="summaryExtra(field)"
        @toggle="setCollapsed(field.name, !isCollapsed(field.name))"
        @rename="(to) => rename(field.name, to)"
        @type="(type) => emit('update', setFieldType(schema, scope, field.name, type))"
        @required="(on) => emit('update', setRequired(schema, scope, field.name, on))"
        @bound="(which, value) => emit('update', setBound(schema, scope, field.name, which, value))"
        @enum="(values) => emit('update', setEnum(schema, scope, field.name, values))"
        @default="(value) => emit('update', setDefault(schema, scope, field.name, value))"
        @move="(offset) => emit('update', moveField(schema, scope, field.name, offset))"
        @remove="remove(field.name)"
      >
        <slot v-if="field.type === 'table'" name="table" :field="field" />
      </SchemaFieldRow>
    </ul>
    <p v-else class="fields__empty">
      No {{ noun }}s yet.<template v-if="!readonly"> Add one below.</template>
    </p>

    <form v-if="!readonly" class="fields__add" @submit.prevent="add">
      <select
        v-model="newType"
        class="ds-control fields__add-type"
        :aria-label="`Type of the new ${noun}`"
        :data-testid="`add-${noun}-type`"
      >
        <option v-for="type in types" :key="type" :value="type">{{ TYPE_LABELS[type] }}</option>
      </select>
      <button type="submit" class="fields__add-button" :data-testid="`add-${noun}`">
        Add {{ noun }}
      </button>
    </form>
  </div>
</template>

<style scoped>
.fields__list {
  list-style: none;
  margin: 0;
  padding: 0;
}

.fields__bar {
  align-items: center;
  display: flex;
  gap: var(--ds-space-2);
  padding-bottom: var(--ds-space-2);
}

.fields__count {
  color: var(--ds-text-muted);
  flex: 1;
  font-size: var(--ds-font-size-sm);
}

.fields__bar-button {
  background: none;
  border: none;
  border-radius: var(--ds-radius-sm);
  color: var(--ds-accent);
  cursor: pointer;
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
  padding: var(--ds-space-1) var(--ds-space-2);
}

.fields__bar-button:disabled {
  color: var(--ds-text-muted);
  cursor: default;
}

.fields__bar-button:hover:not(:disabled) {
  background: var(--ds-accent-soft);
}

.fields__bar-button:focus-visible {
  box-shadow: var(--ds-focus-ring);
  outline: none;
}

.fields__empty {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-2) 0;
}

.fields__add {
  border-top: 1px dashed var(--ds-border);
  display: flex;
  gap: var(--ds-space-2);
  padding-top: var(--ds-space-3);
}

.fields__add-type {
  width: 11rem;
}

.fields__add-button {
  background: none;
  border: 1px solid var(--ds-accent);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-accent);
  cursor: pointer;
  font-weight: 700;
  padding: 0 var(--ds-space-4);
}

.fields__add-button:hover {
  background: var(--ds-accent-soft);
}

.fields__add-button:focus-visible {
  box-shadow: var(--ds-focus-ring);
  outline: none;
}
</style>
