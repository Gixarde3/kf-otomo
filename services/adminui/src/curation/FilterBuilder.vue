<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { useId } from 'vue'

import { FormField, SelectInput, TextInput } from '@/components/ui'
import type { RecordingKeys } from '@/api/patch'
import {
  MAX_FILTERS,
  META_OPS,
  newFilterRow,
  type FilterKind,
  type FilterRow,
  type MetaOp,
  type RuleProblem,
} from '@/curation/rule'

/**
 * The filter builder: rows of [tag equals | tag prefix | meta path] + operator + value.
 *
 * Every row is free text. The tags and metadata keys Patch has seen are offered as
 * suggestions (a `datalist`), never as the only choices: a deployment may be about to
 * record something it has not recorded yet, and the platform has no vocabulary of its own.
 * All rows must hold for a recording to be selected.
 */

const props = defineProps<{
  modelValue: FilterRow[]
  keys: RecordingKeys | null
  problems: RuleProblem[]
  disabled?: boolean
}>()

const emit = defineEmits<{ 'update:modelValue': [rows: FilterRow[]] }>()

const listId = useId()
const tagListId = `${listId}-tags`
const prefixListId = `${listId}-prefixes`
const pathListId = `${listId}-paths`

const KIND_LABELS: Record<FilterKind, string> = {
  'tag-equals': 'Tag equals',
  'tag-prefix': 'Tag starts with',
  meta: 'Metadata',
}

const OP_LABELS: Record<MetaOp, string> = {
  eq: 'equals',
  ne: 'is not',
  gt: 'is greater than',
  gte: 'is at least',
  lt: 'is less than',
  lte: 'is at most',
  in: 'is one of',
  exists: 'is present / missing',
}

function update(index: number, patch: Partial<FilterRow>): void {
  emit(
    'update:modelValue',
    props.modelValue.map((row, i) => (i === index ? { ...row, ...patch } : row)),
  )
}

function setKind(index: number, kind: FilterKind): void {
  update(index, { kind, text: '' })
}

function setOp(index: number, op: MetaOp): void {
  const row = props.modelValue[index]
  const numeric = op === 'gt' || op === 'gte' || op === 'lt' || op === 'lte'
  update(index, {
    op,
    // A value typed for one operator is rarely meaningful for another.
    value: op === 'exists' ? 'true' : op === row.op ? row.value : '',
    valueType: numeric ? 'number' : row.valueType,
  })
}

function add(): void {
  emit('update:modelValue', [...props.modelValue, newFilterRow()])
}

function remove(index: number): void {
  emit(
    'update:modelValue',
    props.modelValue.filter((_, i) => i !== index),
  )
}

function problemFor(index: number, field: string): string | null {
  return props.problems.find((p) => p.path === `filters[${index}].${field}`)?.message ?? null
}

function takesType(op: MetaOp): boolean {
  return op === 'eq' || op === 'ne' || op === 'in'
}
</script>

<template>
  <div class="filters" data-testid="filter-builder">
    <datalist :id="tagListId">
      <option v-for="t in keys?.tags ?? []" :key="t.value" :value="t.value" />
    </datalist>
    <datalist :id="prefixListId">
      <option v-for="p in keys?.tagPrefixes ?? []" :key="p.value" :value="p.value" />
    </datalist>
    <datalist :id="pathListId">
      <option v-for="k in keys?.metaKeys ?? []" :key="k.value" :value="k.value">
        {{ k.types.join(', ') }}
      </option>
    </datalist>

    <p v-if="modelValue.length === 0" class="filters__none" data-testid="filters-none">
      No filters: every recording inside the window is a candidate.
    </p>

    <ul class="filters__rows">
      <li
        v-for="(row, index) in modelValue"
        :key="row.id"
        class="filters__row"
        data-testid="filter-row"
      >
        <FormField v-slot="{ id, describedBy }" label="Match on">
          <SelectInput
            :id="id"
            :model-value="row.kind"
            :aria-describedby="describedBy"
            :disabled="disabled"
            data-testid="filter-kind"
            @update:model-value="setKind(index, $event as FilterKind)"
          >
            <option v-for="(label, kind) in KIND_LABELS" :key="kind" :value="kind">
              {{ label }}
            </option>
          </SelectInput>
        </FormField>

        <template v-if="row.kind !== 'meta'">
          <FormField
            v-slot="{ id, describedBy, invalid }"
            :label="row.kind === 'tag-equals' ? 'Tag' : 'Prefix'"
            :error="problemFor(index, 'text')"
          >
            <TextInput
              :id="id"
              :model-value="row.text"
              :aria-describedby="describedBy"
              :aria-invalid="invalid"
              :list="row.kind === 'tag-equals' ? tagListId : prefixListId"
              :disabled="disabled"
              autocomplete="off"
              :placeholder="row.kind === 'tag-equals' ? 'featured' : 'mode:'"
              data-testid="filter-text"
              @update:model-value="update(index, { text: $event })"
            />
          </FormField>
        </template>

        <template v-else>
          <FormField
            v-slot="{ id, describedBy, invalid }"
            label="Path"
            :error="problemFor(index, 'path')"
          >
            <TextInput
              :id="id"
              :model-value="row.path"
              :aria-describedby="describedBy"
              :aria-invalid="invalid"
              :list="pathListId"
              :disabled="disabled"
              autocomplete="off"
              placeholder="players"
              data-testid="filter-path"
              @update:model-value="update(index, { path: $event })"
            />
          </FormField>
          <FormField v-slot="{ id, describedBy }" label="Operator">
            <SelectInput
              :id="id"
              :model-value="row.op"
              :aria-describedby="describedBy"
              :disabled="disabled"
              data-testid="filter-op"
              @update:model-value="setOp(index, $event as MetaOp)"
            >
              <option v-for="op in META_OPS" :key="op" :value="op">{{ OP_LABELS[op] }}</option>
            </SelectInput>
          </FormField>
          <FormField v-if="row.op === 'exists'" v-slot="{ id, describedBy }" label="Should be">
            <SelectInput
              :id="id"
              :model-value="row.value === 'false' ? 'false' : 'true'"
              :aria-describedby="describedBy"
              :disabled="disabled"
              data-testid="filter-value"
              @update:model-value="update(index, { value: $event })"
            >
              <option value="true">Present</option>
              <option value="false">Missing</option>
            </SelectInput>
          </FormField>
          <template v-else>
            <FormField v-if="takesType(row.op)" v-slot="{ id, describedBy }" label="Value type">
              <SelectInput
                :id="id"
                :model-value="row.valueType"
                :aria-describedby="describedBy"
                :disabled="disabled"
                data-testid="filter-value-type"
                @update:model-value="update(index, { valueType: $event as FilterRow['valueType'] })"
              >
                <option value="number">Number</option>
                <option value="string">Text</option>
                <option value="boolean">True / false</option>
              </SelectInput>
            </FormField>
            <FormField
              v-slot="{ id, describedBy, invalid }"
              :label="row.op === 'in' ? 'Values' : 'Value'"
              :hint="row.op === 'in' ? 'Separate values with commas.' : undefined"
              :error="problemFor(index, 'value')"
            >
              <TextInput
                :id="id"
                :model-value="row.value"
                :aria-describedby="describedBy"
                :aria-invalid="invalid"
                :disabled="disabled"
                autocomplete="off"
                data-testid="filter-value"
                @update:model-value="update(index, { value: $event })"
              />
            </FormField>
          </template>
        </template>

        <IonButton
          v-if="!disabled"
          fill="clear"
          size="small"
          color="medium"
          class="filters__remove"
          :aria-label="`Remove filter ${index + 1}`"
          data-testid="filter-remove"
          @click="remove(index)"
        >
          Remove
        </IonButton>
      </li>
    </ul>

    <IonButton
      v-if="!disabled"
      fill="outline"
      size="small"
      :disabled="modelValue.length >= MAX_FILTERS"
      data-testid="filter-add"
      @click="add"
    >
      Add a filter
    </IonButton>
  </div>
</template>

<style scoped>
.filters__rows {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-3);
  list-style: none;
  margin: 0 0 var(--ds-space-3);
  padding: 0;
}

.filters__row {
  align-items: start;
  background: var(--ds-surface-sunken, var(--ds-surface));
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-sm);
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: repeat(auto-fit, minmax(10rem, 1fr));
  padding: var(--ds-space-3);
}

.filters__none {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-3);
}

.filters__remove {
  align-self: end;
  justify-self: start;
}
</style>
