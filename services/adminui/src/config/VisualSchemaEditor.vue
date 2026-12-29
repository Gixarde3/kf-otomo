<script setup lang="ts">
import { computed, useId } from 'vue'

import SchemaColumnSettings from '@/config/SchemaColumnSettings.vue'
import SchemaFieldList from '@/config/SchemaFieldList.vue'
import {
  COLUMN_TYPES,
  keyCandidates,
  readFields,
  ROOT_SCOPE,
  ROOT_TYPES,
  scopeSchema,
  setTableKey,
  supportsLabels,
  supportsRef,
  tableKeyOf,
  tableScope,
  type Schema,
} from '@/config/schemaModel'

/**
 * The visual schema editor: the document's fields, and for each table its
 * columns and its settings (row key, value labels, references).
 *
 * It takes the parsed schema and gives back a new one on every edit; the page
 * turns that into the JSON text, which stays the single source of truth. A root
 * that is not an object of properties has no fields to lay out, so it is left to
 * the JSON and said so.
 */

const props = defineProps<{
  schema: unknown
  readonly: boolean
  /** Namespace names offered when a column refers to another table. */
  namespaces: string[]
}>()

const emit = defineEmits<{ update: [schema: Schema] }>()

const id = useId()

const editable = computed(() => scopeSchema(props.schema, ROOT_SCOPE) !== undefined)

function columnsOf(table: string) {
  return readFields(props.schema, tableScope(table)) ?? []
}

/** Columns that labels or a reference can describe; a list or custom column has neither. */
function settingsColumns(table: string) {
  return columnsOf(table).filter(
    (column) => supportsLabels(column.type) || supportsRef(column.type),
  )
}

function onKey(table: string, event: Event): void {
  const value = (event.target as HTMLSelectElement).value
  emit('update', setTableKey(props.schema, table, value === '' ? null : value))
}

function update(next: Schema): void {
  emit('update', next)
}
</script>

<template>
  <div class="visual" data-testid="visual-schema-editor">
    <p v-if="!editable" class="visual__unsupported" role="note">
      This schema's root is not an object of fields, so it can only be edited as JSON.
    </p>

    <SchemaFieldList
      v-else
      :schema="schema"
      :scope="ROOT_SCOPE"
      :types="ROOT_TYPES"
      :readonly="readonly"
      noun="field"
      @update="update"
    >
      <template #table="{ field }">
        <div class="table" :data-testid="`table-${field.name}`">
          <section class="table__part" :aria-labelledby="`${id}-${field.name}-columns`">
            <h3 :id="`${id}-${field.name}-columns`" class="table__heading">Columns</h3>
            <SchemaFieldList
              :schema="schema"
              :scope="tableScope(field.name)"
              :types="COLUMN_TYPES"
              :readonly="readonly"
              noun="column"
              @update="update"
            />
          </section>

          <section class="table__part" :aria-labelledby="`${id}-${field.name}-settings`">
            <h3 :id="`${id}-${field.name}-settings`" class="table__heading">Table settings</h3>

            <label class="table__key">
              <span class="table__label">Row key</span>
              <select
                class="ds-control"
                :value="tableKeyOf(schema, field.name) ?? ''"
                :disabled="readonly"
                :aria-label="`Row key of ${field.name}`"
                data-testid="table-key"
                @change="onKey(field.name, $event)"
              >
                <option value="">None</option>
                <option
                  v-for="column in keyCandidates(columnsOf(field.name))"
                  :key="column.name"
                  :value="column.name"
                >
                  {{ column.name }}
                </option>
                <option
                  v-if="
                    tableKeyOf(schema, field.name) !== null &&
                    !keyCandidates(columnsOf(field.name)).some(
                      (column) => column.name === tableKeyOf(schema, field.name),
                    )
                  "
                  :value="tableKeyOf(schema, field.name)!"
                >
                  {{ tableKeyOf(schema, field.name) }} (not a text or whole-number column)
                </option>
              </select>
              <span class="table__hint">
                The column that identifies a row. Its values must be unique, and references from
                other tables point at it.
              </span>
            </label>

            <div v-if="settingsColumns(field.name).length > 0" class="table__columns">
              <SchemaColumnSettings
                v-for="column in settingsColumns(field.name)"
                :key="column.name"
                :schema="schema"
                :table="field.name"
                :column="column"
                :readonly="readonly"
                :namespaces="namespaces"
                @update="update"
              />
            </div>
          </section>
        </div>
      </template>
    </SchemaFieldList>
  </div>
</template>

<style scoped>
.visual__unsupported {
  background: var(--ds-info-soft);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text);
  margin: 0;
  padding: var(--ds-space-3) var(--ds-space-4);
}

.table {
  background: var(--ds-surface-sunken);
  border-left: 3px solid var(--ds-accent);
  border-radius: var(--ds-radius-sm);
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-4);
  margin-top: var(--ds-space-2);
  padding: var(--ds-space-3) var(--ds-space-4);
}

.table__part {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
}

.table__heading {
  font-size: var(--ds-font-size-md);
  margin: 0;
}

.table__key {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-1);
  max-width: 24rem;
}

.table__label {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  font-weight: 600;
}

.table__hint {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.table__columns {
  border-top: 1px solid var(--ds-border);
}
</style>
