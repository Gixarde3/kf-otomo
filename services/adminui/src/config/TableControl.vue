<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { useVirtualizer } from '@tanstack/vue-virtual'
import { computed, nextTick, ref, watch } from 'vue'

import type { ValidationIssue } from '@/api/config'
import { enumOptions, memberForToken, numberFrom, textFor, tokenForValue } from '@/config/controls'
import type { DocumentChange } from '@/config/diff'
import {
  choicesFor,
  columnChoicesKey,
  hiddenWithChoices,
  readColumnChoices,
  writeColumnChoices,
} from '@/config/columnChoices'
import ImageField from '@/config/ImageField.vue'
import ImageThumb from '@/config/ImageThumb.vue'
import type { FormField, TablePresentation } from '@/config/presentation'
import SchemaField from '@/config/SchemaField.vue'
import {
  cellOf,
  cellPointer,
  cellText,
  decodeSegment,
  dirtyMap,
  iconColumnOf,
  issueRow,
  newRowFor,
  rowIcon,
  rowName,
  rowPolicy,
  searchRows,
  tableColumns,
  withCell,
  type TableColumn,
} from '@/config/table'

/**
 * An array of records as an editable grid (design/17, UI-21 to UI-24).
 *
 * The same contract as SchemaField: it receives the array, emits the whole next
 * array, and emits nothing it was not asked to write. Each cell is the scalar
 * control its column's schema calls for, drawn as a native input because a grid
 * of a few thousand rows cannot afford a component tree per cell. A column the
 * cell cannot edit in place (an array or an object inside a row) opens the
 * ordinary field editor in a side panel, so the table never guesses that shape.
 *
 * Rows are virtualised, so only the visible ones exist in the DOM. That is why
 * focus is moved by row POSITION rather than by element: the row below may not
 * have been drawn yet when the person presses the down arrow.
 */

const props = withDefaults(
  defineProps<{
    field: FormField
    pointer: string
    value: unknown
    issues?: ValidationIssue[]
    changes?: DocumentChange[]
    presentation?: TablePresentation
    disabled?: boolean
    depth?: number
    /** The namespace the table is in, which keys the person's Columns choices. */
    namespace?: string
  }>(),
  {
    issues: () => [],
    changes: () => [],
    presentation: undefined,
    disabled: false,
    depth: 0,
    namespace: undefined,
  },
)

const emit = defineEmits<{ 'update:value': [value: unknown] }>()

const ROW_HEIGHT_PX = 36
/** Wide enough for the delete confirmation, Delete and Keep side by side. */
const ACTIONS_WIDTH_PX = 128

const rows = computed<unknown[]>(() => (Array.isArray(props.value) ? props.value : []))
const columns = computed(() => tableColumns(props.field.schema, props.presentation))
/** The image that stands for a row where rows are listed by name, if the table has one. */
const iconColumn = computed(() => iconColumnOf(columns.value))

// ---------------------------------------------------------------------------
// Column visibility
// ---------------------------------------------------------------------------

const hidden = ref<Set<string>>(new Set())

/** The layout's own hidden columns, before the person's choices. */
const defaultHidden = computed(
  () => new Set(columns.value.filter((c) => !c.visible).map((c) => c.field.name)),
)

/**
 * Where this person's Columns choices are kept, or null when the table is not
 * inside a namespace (a cell editor's nested table): those stay for the page.
 */
const choicesKey = computed(() =>
  props.namespace === undefined ? null : columnChoicesKey(props.namespace, props.pointer),
)

watch(
  [columns, choicesKey],
  ([next, key]) => {
    const frozen = new Set(next.filter((c) => c.frozen).map((c) => c.field.name))
    const choices = key === null ? { shown: [], hidden: [] } : readColumnChoices(key)
    hidden.value = hiddenWithChoices(defaultHidden.value, frozen, choices)
  },
  { immediate: true },
)

const shown = computed(() => columns.value.filter((column) => !hidden.value.has(column.field.name)))

function toggleColumn(name: string): void {
  const next = new Set(hidden.value)
  if (next.has(name)) next.delete(name)
  else next.add(name)
  hidden.value = next
  if (choicesKey.value !== null) {
    writeColumnChoices(choicesKey.value, choicesFor(defaultHidden.value, next))
  }
}

function widthOf(column: TableColumn): number {
  switch (column.kind) {
    case 'boolean':
      return 80
    case 'integer':
    case 'number':
      return column.key ? 96 : 116
    case 'date':
      return 156
    case 'enum':
      return 176
    case 'string':
      return 208
    case 'image':
      return 104
    default:
      return 136
  }
}

/** Left offsets of the frozen columns, so each sticks just right of the one before. */
const stickyLeft = computed(() => {
  const offsets = new Map<string, number>()
  let left = 0
  for (const column of shown.value) {
    if (!column.frozen) break
    offsets.set(column.field.name, left)
    left += widthOf(column)
  }
  return offsets
})

const gridWidth = computed(
  () => shown.value.reduce((sum, column) => sum + widthOf(column), 0) + ACTIONS_WIDTH_PX,
)

// ---------------------------------------------------------------------------
// Search and virtualisation
// ---------------------------------------------------------------------------

const query = ref('')
const visibleRows = computed(() =>
  searchRows(rows.value, columns.value, props.presentation, query.value),
)

const scrollRef = ref<HTMLElement | null>(null)

const virtualizer = useVirtualizer(
  computed(() => ({
    count: visibleRows.value.length,
    getScrollElement: () => scrollRef.value,
    estimateSize: () => ROW_HEIGHT_PX,
    overscan: 8,
  })),
)

const virtualItems = computed(() => virtualizer.value.getVirtualItems())
const totalHeight = computed(() => virtualizer.value.getTotalSize())

/**
 * Columns are virtualised too. A wide table drawn whole is tens of inputs per
 * row, and it is the number of inputs, not of rows, that makes scrolling
 * stutter. Frozen columns are always drawn (they are sticky), and the scrolling
 * ones are windowed by a second, horizontal virtualiser whose list starts after
 * them.
 */
const frozenColumns = computed(() => shown.value.filter((column) => column.frozen))
const scrollColumns = computed(() => shown.value.filter((column) => !column.frozen))
const frozenWidth = computed(() =>
  frozenColumns.value.reduce((sum, column) => sum + widthOf(column), 0),
)
const scrollWidth = computed(() =>
  scrollColumns.value.reduce((sum, column) => sum + widthOf(column), 0),
)

const columnVirtualizer = useVirtualizer(
  computed(() => ({
    horizontal: true,
    count: scrollColumns.value.length,
    getScrollElement: () => scrollRef.value,
    estimateSize: (index: number) => {
      const column = scrollColumns.value[index]
      return column === undefined ? 0 : widthOf(column)
    },
    scrollMargin: frozenWidth.value,
    overscan: 2,
  })),
)

type Slot = { kind: 'column'; column: TableColumn } | { kind: 'spacer'; key: string; width: number }

/** What each row draws, left to right: frozen, a spacer, the window, a spacer. */
const slots = computed<Slot[]>(() => {
  const frozen = frozenColumns.value.map((column): Slot => ({ kind: 'column', column }))
  const items = columnVirtualizer.value.getVirtualItems()
  const windowed: Slot[] = []
  let drawnWidth = 0
  for (const item of items) {
    const column = scrollColumns.value[item.index]
    if (column === undefined) continue
    windowed.push({ kind: 'column', column })
    drawnWidth += widthOf(column)
  }
  if (windowed.length === 0) return frozen
  const lead = Math.max(0, items[0].start - frozenWidth.value)
  const trail = Math.max(0, scrollWidth.value - lead - drawnWidth)
  return [
    ...frozen,
    { kind: 'spacer', key: 'lead', width: lead },
    ...windowed,
    { kind: 'spacer', key: 'trail', width: trail },
  ]
})

/** The drawn rows, each with what its cells need worked out once. */
const drawnRows = computed(() =>
  virtualItems.value.map((item) => {
    const index = visibleRows.value[item.index]
    const row = rows.value[index]
    return {
      position: item.index,
      index,
      row,
      start: item.start,
      name: rowName(row, index, props.field.schema, props.presentation),
    }
  }),
)

/** Each enum column's options, built once rather than once per drawn cell. */
const optionsByColumn = computed(() => {
  const options = new Map<string, ReturnType<typeof enumOptions>>()
  for (const column of columns.value) {
    if (column.kind === 'enum') options.set(column.field.name, enumOptions(column.field.schema))
  }
  return options
})

// ---------------------------------------------------------------------------
// Issues and unsaved changes
// ---------------------------------------------------------------------------

const dirty = computed(() => dirtyMap(props.changes, props.pointer))

/** Messages by `row/column`, and by row for issues about a row as a whole. */
const cellIssues = computed(() => {
  const cells = new Map<string, string[]>()
  const wholeRows = new Map<number, string[]>()
  for (const issue of props.issues) {
    const row = issueRow(issue.pointer, props.pointer)
    if (row === null) continue
    const rest = issue.pointer.slice(props.pointer.length + 1).split('/')
    const column = rest[1]
    if (column === undefined) {
      wholeRows.set(row, [...(wholeRows.get(row) ?? []), issue.message])
    } else {
      const key = `${row}/${decodeSegment(column)}`
      cells.set(key, [...(cells.get(key) ?? []), issue.message])
    }
  }
  return { cells, wholeRows }
})

/** Every issue under this table, for the strip above the grid. */
const tableIssues = computed(() =>
  props.issues.filter(
    (issue) => issue.pointer === props.pointer || issue.pointer.startsWith(`${props.pointer}/`),
  ),
)

function issueLabel(issue: ValidationIssue): string {
  const row = issueRow(issue.pointer, props.pointer)
  if (row === null) return props.field.label
  const name = rowName(rows.value[row], row, props.field.schema, props.presentation)
  const column = issue.pointer.slice(props.pointer.length + 1).split('/')[1]
  return column === undefined ? name : `${name} · ${decodeSegment(column)}`
}

/** The icon of the row an issue is about, or undefined for one about the table. */
function issueIcon(issue: ValidationIssue): unknown {
  const row = issueRow(issue.pointer, props.pointer)
  return row === null ? undefined : rowIcon(rows.value[row], iconColumn.value)
}

function messagesAt(row: number, column: string): string[] {
  return cellIssues.value.cells.get(`${row}/${column}`) ?? []
}

function isDirty(row: number, column: string): boolean {
  return dirty.value.rows.has(row) || dirty.value.cells.has(`${row}/${column}`)
}

// ---------------------------------------------------------------------------
// Editing
// ---------------------------------------------------------------------------

const policy = computed(() => rowPolicy(props.field.schema, props.presentation, rows.value.length))

function editable(column: TableColumn): boolean {
  return !props.disabled && !column.readOnly
}

function setCell(row: number, column: string, value: unknown): void {
  const next = [...rows.value]
  next[row] = withCell(next[row], column, value)
  emit('update:value', next)
}

/** Half-typed numbers, by `row/column`, exactly as SchemaField buffers one. */
const drafts = ref<Map<string, string>>(new Map())

watch(
  () => props.value,
  () => {
    if (drafts.value.size > 0) drafts.value = new Map()
  },
)

function numberText(row: number, column: string): string {
  return drafts.value.get(`${row}/${column}`) ?? textFor(cellOf(rows.value[row], column))
}

function onNumber(row: number, column: TableColumn, event: Event): void {
  const raw = (event.target as HTMLInputElement).value
  const outcome = numberFrom(raw, column.kind === 'integer')
  const key = `${row}/${column.field.name}`
  const next = new Map(drafts.value)
  if (outcome.kind === 'incomplete') {
    next.set(key, raw)
    drafts.value = next
    return
  }
  next.delete(key)
  drafts.value = next
  setCell(row, column.field.name, outcome.kind === 'value' ? outcome.value : undefined)
}

function onText(row: number, column: string, event: Event): void {
  const raw = (event.target as HTMLInputElement).value
  setCell(row, column, raw === '' ? undefined : raw)
}

function onToggle(row: number, column: string, event: Event): void {
  setCell(row, column, (event.target as HTMLInputElement).checked)
}

function onEnum(row: number, column: string, event: Event): void {
  const token = (event.target as HTMLSelectElement).value
  if (token === '') {
    setCell(row, column, undefined)
    return
  }
  const member = memberForToken(token)
  setCell(row, column, member)
}

function summary(value: unknown): string {
  if (value === undefined) return 'Not set'
  if (Array.isArray(value)) return value.length === 1 ? '1 item' : `${value.length} items`
  if (typeof value === 'object' && value !== null) {
    const count = Object.keys(value).length
    return count === 1 ? '1 field' : `${count} fields`
  }
  return cellText(value)
}

// ---------------------------------------------------------------------------
// Keyboard: up and down (and Enter) move between rows, Tab moves across, Esc
// puts back the value the cell had when it was focused.
// ---------------------------------------------------------------------------

let focusedOriginal: { row: number; column: string; value: unknown } | null = null

function onFocus(row: number, column: string): void {
  focusedOriginal = { row, column, value: cellOf(rows.value[row], column) }
}

function onKeydown(event: KeyboardEvent, position: number, column: string): void {
  if (event.key === 'ArrowDown' || (event.key === 'Enter' && !event.shiftKey)) {
    event.preventDefault()
    void focusCell(position + 1, column)
  } else if (event.key === 'ArrowUp' || (event.key === 'Enter' && event.shiftKey)) {
    event.preventDefault()
    void focusCell(position - 1, column)
  } else if (event.key === 'Escape' && focusedOriginal !== null) {
    event.preventDefault()
    const { row, column: name, value } = focusedOriginal
    if (cellOf(rows.value[row], name) !== value) setCell(row, name, value)
    ;(event.target as HTMLElement).blur()
  }
}

function escapeSelector(value: string): string {
  return typeof CSS !== 'undefined' && typeof CSS.escape === 'function'
    ? CSS.escape(value)
    : value.replace(/["\\]/g, '\\$&')
}

async function focusCell(position: number, column: string): Promise<void> {
  if (position < 0 || position >= visibleRows.value.length) return
  virtualizer.value.scrollToIndex?.(position, { align: 'auto' })
  // The column may be outside the horizontal window as well.
  const columnIndex = scrollColumns.value.findIndex((candidate) => candidate.field.name === column)
  if (columnIndex !== -1) columnVirtualizer.value.scrollToIndex?.(columnIndex, { align: 'auto' })
  await nextTick()
  // One frame for the virtualiser to draw the row it just scrolled to.
  await new Promise((resolve) => requestAnimationFrame(() => resolve(undefined)))
  const element = scrollRef.value?.querySelector<HTMLElement>(
    `[data-cell="${position}:${escapeSelector(column)}"]`,
  )
  element?.focus()
}

function goToIssue(issue: ValidationIssue): void {
  const row = issueRow(issue.pointer, props.pointer)
  if (row === null) return
  const column = issue.pointer.slice(props.pointer.length + 1).split('/')[1]
  void revealRow(row, column === undefined ? undefined : decodeSegment(column))
}

/** Jumps to a row by its document index, clearing a search that hides it. */
async function revealRow(row: number, column: string | undefined): Promise<void> {
  let position = visibleRows.value.indexOf(row)
  if (position === -1) {
    query.value = ''
    await nextTick()
    position = row
  }
  const target = column ?? shown.value.find((c) => c.inline && editable(c))?.field.name
  if (target !== undefined) await focusCell(position, target)
}

// ---------------------------------------------------------------------------
// Rows
// ---------------------------------------------------------------------------

const pendingDelete = ref<number | null>(null)

async function addRow(): Promise<void> {
  if (!policy.value.canAdd || props.disabled) return
  const row = newRowFor(props.field.schema, props.presentation, rows.value)
  emit('update:value', [...rows.value, row])
  await nextTick()
  await revealRow(rows.value.length - 1, undefined)
}

function deleteRow(row: number): void {
  pendingDelete.value = null
  if (!policy.value.canDelete || props.disabled) return
  const next = [...rows.value]
  next.splice(row, 1)
  emit('update:value', next)
  if (panel.value?.row === row) panel.value = null
}

// ---------------------------------------------------------------------------
// The side panel, for cells the grid does not edit in place
// ---------------------------------------------------------------------------

const panel = ref<{ row: number; column: TableColumn } | null>(null)

const panelField = computed<FormField | null>(() => {
  if (panel.value === null) return null
  const { row, column } = panel.value
  const name = rowName(rows.value[row], row, props.field.schema, props.presentation)
  return { ...column.field, label: `${name} · ${column.field.label}` }
})

function openPanel(row: number, column: TableColumn): void {
  panel.value = { row, column }
}
</script>

<template>
  <div class="table-control" :data-pointer="pointer">
    <div class="table-control__head">
      <p class="table-control__label">
        {{ field.label }}
        <span class="table-control__count">
          {{
            visibleRows.length === rows.length
              ? rows.length
              : `${visibleRows.length} of ${rows.length}`
          }}
          {{ rows.length === 1 ? 'row' : 'rows' }}
        </span>
      </p>
      <div class="table-control__tools">
        <input
          v-model="query"
          class="table-control__search"
          type="search"
          :aria-label="`Search ${field.label}`"
          placeholder="Search"
        />
        <details class="table-control__columns">
          <summary>Columns</summary>
          <div class="table-control__chooser-list">
            <label
              v-for="column in columns"
              :key="column.field.name"
              class="table-control__chooser"
            >
              <input
                type="checkbox"
                :checked="!hidden.has(column.field.name)"
                :disabled="column.frozen"
                @change="toggleColumn(column.field.name)"
              />
              {{ column.field.label }}
            </label>
          </div>
        </details>
        <IonButton
          size="small"
          fill="outline"
          :disabled="disabled || !policy.canAdd"
          data-testid="table-add-row"
          @click="addRow"
        >
          Add row
        </IonButton>
      </div>
    </div>

    <!-- Every problem under this table, including the ones in rows that are
         scrolled out of view, each with a way to get to it. -->
    <ul v-if="tableIssues.length > 0" class="table-control__issues" role="alert">
      <li v-for="issue in tableIssues" :key="issue.pointer + issue.message">
        <button type="button" class="table-control__issue" @click="goToIssue(issue)">
          <ImageThumb
            v-if="iconColumn !== null && issueRow(issue.pointer, pointer) !== null"
            :value="issueIcon(issue)"
            :size="18"
          />
          <strong>{{ issueLabel(issue) }}</strong> {{ issue.message }}
        </button>
      </li>
    </ul>

    <div
      ref="scrollRef"
      class="table-control__scroll"
      role="grid"
      :aria-label="field.label"
      :aria-rowcount="visibleRows.length + 1"
    >
      <div class="table-control__grid" :style="{ width: `${gridWidth}px` }">
        <div class="table-control__row table-control__row--header" role="row">
          <template
            v-for="slot in slots"
            :key="slot.kind === 'column' ? slot.column.field.name : slot.key"
          >
            <div
              v-if="slot.kind === 'column'"
              role="columnheader"
              class="table-control__cell table-control__cell--header"
              :class="{ 'table-control__cell--frozen': slot.column.frozen }"
              :style="{
                width: `${widthOf(slot.column)}px`,
                left: slot.column.frozen
                  ? `${stickyLeft.get(slot.column.field.name)}px`
                  : undefined,
              }"
              :title="
                typeof slot.column.field.schema.description === 'string'
                  ? slot.column.field.schema.description
                  : slot.column.field.name
              "
            >
              {{ slot.column.field.label
              }}<span v-if="slot.column.field.required" aria-hidden="true">*</span>
            </div>
            <div v-else class="table-control__spacer" :style="{ width: `${slot.width}px` }" />
          </template>
          <div
            class="table-control__cell table-control__cell--header"
            :style="{ width: `${ACTIONS_WIDTH_PX}px` }"
          />
        </div>

        <div class="table-control__body" :style="{ height: `${totalHeight}px` }">
          <div
            v-for="drawn in drawnRows"
            :key="drawn.index"
            role="row"
            class="table-control__row"
            :class="{
              'table-control__row--dirty': dirty.rows.has(drawn.index),
              'table-control__row--invalid': cellIssues.wholeRows.has(drawn.index),
            }"
            :style="{ transform: `translateY(${drawn.start}px)`, height: `${ROW_HEIGHT_PX}px` }"
            :data-row="drawn.index"
          >
            <template
              v-for="slot in slots"
              :key="slot.kind === 'column' ? slot.column.field.name : slot.key"
            >
              <div
                v-if="slot.kind === 'column'"
                role="gridcell"
                class="table-control__cell"
                :class="{
                  'table-control__cell--frozen': slot.column.frozen,
                  'table-control__cell--dirty': isDirty(drawn.index, slot.column.field.name),
                  'table-control__cell--invalid':
                    messagesAt(drawn.index, slot.column.field.name).length > 0,
                  'table-control__cell--key': slot.column.key,
                }"
                :style="{
                  width: `${widthOf(slot.column)}px`,
                  left: slot.column.frozen
                    ? `${stickyLeft.get(slot.column.field.name)}px`
                    : undefined,
                }"
                :title="messagesAt(drawn.index, slot.column.field.name).join('\n') || undefined"
              >
                <template v-if="slot.column.inline">
                  <ImageField
                    v-if="slot.column.kind === 'image'"
                    compact
                    :value="cellOf(drawn.row, slot.column.field.name)"
                    :label="`${slot.column.field.label}, ${drawn.name}`"
                    :disabled="!editable(slot.column)"
                    :data-cell="`${drawn.position}:${slot.column.field.name}`"
                    @update:value="(next) => setCell(drawn.index, slot.column.field.name, next)"
                    @focus="onFocus(drawn.index, slot.column.field.name)"
                  />
                  <input
                    v-else-if="slot.column.kind === 'boolean'"
                    type="checkbox"
                    :checked="cellOf(drawn.row, slot.column.field.name) === true"
                    :disabled="!editable(slot.column)"
                    :data-cell="`${drawn.position}:${slot.column.field.name}`"
                    :aria-label="`${slot.column.field.label}, ${drawn.name}`"
                    @change="(event) => onToggle(drawn.index, slot.column.field.name, event)"
                    @focus="onFocus(drawn.index, slot.column.field.name)"
                    @keydown="(event) => onKeydown(event, drawn.position, slot.column.field.name)"
                  />
                  <select
                    v-else-if="slot.column.kind === 'enum'"
                    :value="tokenForValue(cellOf(drawn.row, slot.column.field.name)) ?? ''"
                    :disabled="!editable(slot.column)"
                    :data-cell="`${drawn.position}:${slot.column.field.name}`"
                    :aria-label="`${slot.column.field.label}, ${drawn.name}`"
                    @change="(event) => onEnum(drawn.index, slot.column.field.name, event)"
                    @focus="onFocus(drawn.index, slot.column.field.name)"
                  >
                    <option value="">—</option>
                    <option
                      v-for="option in optionsByColumn.get(slot.column.field.name) ?? []"
                      :key="option.token"
                      :value="option.token"
                    >
                      {{ option.label }}
                    </option>
                  </select>
                  <input
                    v-else-if="slot.column.kind === 'integer' || slot.column.kind === 'number'"
                    type="text"
                    inputmode="decimal"
                    :value="numberText(drawn.index, slot.column.field.name)"
                    :readonly="!editable(slot.column)"
                    :data-cell="`${drawn.position}:${slot.column.field.name}`"
                    :aria-label="`${slot.column.field.label}, ${drawn.name}`"
                    @input="(event) => onNumber(drawn.index, slot.column, event)"
                    @focus="onFocus(drawn.index, slot.column.field.name)"
                    @keydown="(event) => onKeydown(event, drawn.position, slot.column.field.name)"
                  />
                  <input
                    v-else
                    :type="slot.column.kind === 'date' ? 'date' : 'text'"
                    :value="textFor(cellOf(drawn.row, slot.column.field.name))"
                    :readonly="!editable(slot.column)"
                    :data-cell="`${drawn.position}:${slot.column.field.name}`"
                    :aria-label="`${slot.column.field.label}, ${drawn.name}`"
                    @input="(event) => onText(drawn.index, slot.column.field.name, event)"
                    @focus="onFocus(drawn.index, slot.column.field.name)"
                    @keydown="(event) => onKeydown(event, drawn.position, slot.column.field.name)"
                  />
                </template>
                <button
                  v-else
                  type="button"
                  class="table-control__open"
                  :data-cell="`${drawn.position}:${slot.column.field.name}`"
                  @click="openPanel(drawn.index, slot.column)"
                >
                  {{ summary(cellOf(drawn.row, slot.column.field.name)) }}
                </button>
              </div>
              <div v-else class="table-control__spacer" :style="{ width: `${slot.width}px` }" />
            </template>

            <div
              class="table-control__cell table-control__cell--actions"
              :style="{ width: `${ACTIONS_WIDTH_PX}px` }"
            >
              <template v-if="pendingDelete === drawn.index">
                <button
                  type="button"
                  class="table-control__danger"
                  data-testid="table-confirm-delete"
                  @click="deleteRow(drawn.index)"
                >
                  Delete
                </button>
                <button type="button" @click="pendingDelete = null">Keep</button>
              </template>
              <button
                v-else-if="policy.canDelete && !disabled"
                type="button"
                :aria-label="`Delete ${drawn.name}`"
                data-testid="table-delete-row"
                @click="pendingDelete = drawn.index"
              >
                Delete
              </button>
            </div>
          </div>
        </div>
      </div>
    </div>

    <p v-if="rows.length === 0" class="table-control__empty">No rows yet.</p>

    <aside
      v-if="panel !== null && panelField !== null"
      class="table-control__panel"
      aria-label="Cell editor"
    >
      <ImageThumb
        v-if="iconColumn !== null"
        class="table-control__panel-icon"
        :value="rowIcon(rows[panel.row], iconColumn)"
        :size="40"
      />
      <SchemaField
        :field="panelField"
        :pointer="cellPointer(pointer, panel.row, panel.column.field.name)"
        :value="cellOf(rows[panel.row], panel.column.field.name)"
        :issues="issues"
        :changes="changes"
        :disabled="disabled || panel.column.readOnly"
        :depth="depth + 1"
        @update:value="
          (next) => panel !== null && setCell(panel.row, panel.column.field.name, next)
        "
      />
      <IonButton size="small" fill="clear" @click="panel = null">Done</IonButton>
    </aside>
  </div>
</template>

<style scoped>
.table-control {
  margin: 0.75rem 0;
}

.table-control__head {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  justify-content: space-between;
  margin-bottom: var(--ds-space-2);
}

.table-control__label {
  font-weight: 600;
  margin: 0;
}

.table-control__count {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  font-weight: 400;
  margin-left: var(--ds-space-2);
}

.table-control__tools {
  align-items: center;
  display: flex;
  gap: var(--ds-space-2);
}

.table-control__search,
.table-control__cell input,
.table-control__cell select {
  background: var(--ds-surface);
  border: 1px solid var(--ds-border);
  border-radius: 4px;
  color: var(--ds-text);
  font: inherit;
  font-size: var(--ds-font-size-sm);
  padding: 2px 6px;
}

.table-control__columns {
  font-size: var(--ds-font-size-sm);
  position: relative;
}

.table-control__columns summary {
  cursor: pointer;
}

.table-control__chooser-list {
  background: var(--ds-surface-raised);
  border: 1px solid var(--ds-border);
  border-radius: 4px;
  max-height: 16rem;
  overflow-y: auto;
  padding: var(--ds-space-1) var(--ds-space-2);
  position: absolute;
  right: 0;
  top: calc(100% + 4px);
  z-index: 5;
}

.table-control__chooser {
  display: block;
  white-space: nowrap;
}

.table-control__issues {
  background: var(--ds-danger-soft);
  border-radius: 4px;
  list-style: none;
  margin: 0 0 var(--ds-space-2);
  max-height: 8rem;
  overflow-y: auto;
  padding: var(--ds-space-1) var(--ds-space-2);
}

.table-control__issue {
  align-items: center;
  display: inline-flex;
  gap: var(--ds-space-1);
  background: none;
  border: 0;
  color: var(--ds-danger);
  cursor: pointer;
  font: inherit;
  font-size: var(--ds-font-size-sm);
  padding: 2px 0;
  text-align: left;
}

.table-control__scroll {
  border: 1px solid var(--ds-border);
  border-radius: 4px;
  max-height: 60vh;
  overflow: auto;
}

.table-control__grid {
  position: relative;
}

.table-control__row {
  display: flex;
}

.table-control__row--header {
  background: var(--ds-surface-raised);
  border-bottom: 1px solid var(--ds-border);
  position: sticky;
  top: 0;
  z-index: 2;
}

.table-control__body {
  position: relative;
}

.table-control__body > .table-control__row {
  left: 0;
  position: absolute;
  top: 0;
}

.table-control__cell {
  align-items: center;
  background: var(--ds-surface);
  border-bottom: 1px solid var(--ds-border);
  border-right: 1px solid var(--ds-border);
  box-sizing: border-box;
  display: flex;
  flex: none;
  overflow: hidden;
  padding: 0 4px;
}

.table-control__cell input:not([type='checkbox']),
.table-control__cell select {
  min-width: 0;
  width: 100%;
}

.table-control__cell--header {
  background: var(--ds-surface-raised);
  font-size: var(--ds-font-size-xs);
  font-weight: 600;
  min-height: 32px;
  white-space: nowrap;
}

.table-control__cell--frozen {
  position: sticky;
  z-index: 1;
}

.table-control__row--header .table-control__cell--frozen {
  z-index: 3;
}

/* A cell that cannot be edited reads as text, not as an input that ignores you. */
.table-control__cell input[readonly],
.table-control__cell select:disabled {
  background: transparent;
  border-color: transparent;
  color: var(--ds-text-muted);
}

.table-control__cell--key input {
  font-family: var(--app-font-mono);
}

.table-control__row--dirty .table-control__cell,
.table-control__cell--dirty {
  background: var(--ds-warn-soft);
}

.table-control__row--invalid .table-control__cell,
.table-control__cell--invalid {
  background: var(--ds-danger-soft);
  box-shadow: inset 0 0 0 1px var(--ds-danger);
}

.table-control__spacer {
  flex: none;
}

.table-control__cell--actions {
  gap: 4px;
  padding-right: 8px;
}

.table-control__cell button {
  background: none;
  border: 1px solid var(--ds-border);
  border-radius: 4px;
  color: var(--ds-text);
  cursor: pointer;
  font-size: var(--ds-font-size-xs);
  padding: 2px 6px;
}

.table-control__open {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  width: 100%;
}

.table-control__cell .table-control__danger {
  border-color: var(--ds-danger);
  color: var(--ds-danger);
}

.table-control__empty {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.table-control__panel-icon {
  float: right;
}

.table-control__panel {
  border: 1px solid var(--ds-border);
  border-radius: 4px;
  margin-top: var(--ds-space-2);
  padding: var(--ds-space-2) var(--ds-space-3);
}
</style>
