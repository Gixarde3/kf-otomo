<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, ref, watch } from 'vue'

import { describeFailure, type FailureMessage } from '@/api/messages'
import {
  previewIssues,
  previewRule,
  type FieldIssue,
  type RecordingKeys,
  type RecordingRow,
} from '@/api/patch'
import {
  DataTable,
  Dialog,
  ErrorPanel,
  FormField,
  SelectInput,
  StatusBadge,
  TextInput,
} from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'
import DurationField from '@/curation/DurationField.vue'
import FilterBuilder from '@/curation/FilterBuilder.vue'
import {
  MAX_LIMIT,
  emptyDraft,
  toDraft,
  toRule,
  type RuleDraft,
  type WireRule,
} from '@/curation/rule'

/**
 * Add or edit one rule.
 *
 * Nothing here saves anything. "Done" hands the rule back to the page, which stages it in
 * the draft document; the draft is saved, versioned and published through the Config flow
 * like every other namespace. "Preview" is the one call this makes: it asks Patch what the
 * rule would select right now, stores nothing, and shows each recording's tags and metadata
 * excerpt so the operator can see whether the filters mean what they meant.
 */

const props = defineProps<{
  open: boolean
  /** The rule being edited, or null for a new one. */
  rule: WireRule | null
  /** Names already in the document, so a new rule cannot collide. */
  otherNames: string[]
  keys: RecordingKeys | null
  readOnly?: boolean
}>()

const emit = defineEmits<{ close: []; done: [rule: WireRule] }>()

const draft = ref<RuleDraft>(emptyDraft())
const shownProblems = ref(false)

const rows = ref<RecordingRow[] | null>(null)
const previewing = ref(false)
const previewFailure = ref<FailureMessage | null>(null)
const previewFaults = ref<FieldIssue[]>([])
const previewedAt = ref<string | null>(null)

watch(
  () => props.open,
  (open) => {
    if (!open) return
    draft.value = props.rule === null ? emptyDraft() : toDraft(props.rule)
    shownProblems.value = false
    rows.value = null
    previewFailure.value = null
    previewFaults.value = []
  },
  { immediate: true },
)

const built = computed(() => toRule(draft.value))
const clash = computed(() => {
  const name = draft.value.name.trim()
  return name !== '' && props.otherNames.includes(name)
    ? 'Another rule in this document already has this name.'
    : null
})

function problem(path: string): string | null {
  if (!shownProblems.value) return null
  return built.value.problems.find((p) => p.path === path)?.message ?? null
}

const visibleProblems = computed(() => (shownProblems.value ? built.value.problems : []))
const title = computed(() =>
  props.readOnly ? 'Rule' : props.rule === null ? 'Add a rule' : 'Edit rule',
)

async function preview(): Promise<void> {
  shownProblems.value = true
  previewFailure.value = null
  previewFaults.value = []
  const rule = built.value.rule
  if (rule === null) return
  previewing.value = true
  try {
    rows.value = await previewRule(rule)
    previewedAt.value = new Date().toISOString()
  } catch (error) {
    rows.value = null
    const faults = previewIssues(error)
    if (faults !== null) previewFaults.value = faults
    else previewFailure.value = describeFailure(error)
  } finally {
    previewing.value = false
  }
}

function done(): void {
  shownProblems.value = true
  const rule = built.value.rule
  if (rule === null || clash.value !== null) return
  emit('done', rule)
}

const columns: DataTableColumn[] = [
  { key: 'recordingId', label: 'Recording', mono: true },
  { key: 'createdAt', label: 'Created' },
  { key: 'tags', label: 'Tags' },
  { key: 'meta', label: 'Metadata' },
]

function metaText(row: RecordingRow): string {
  return Object.entries(row.meta)
    .map(([key, value]) => `${key}: ${String(value)}`)
    .join('  ·  ')
}

function when(iso: string): string {
  const at = new Date(iso)
  return Number.isNaN(at.getTime()) ? iso : at.toLocaleString()
}
</script>

<template>
  <Dialog :open="open" :title="title" size="lg" @close="emit('close')">
    <div class="rule" data-testid="rule-editor">
      <section class="rule__grid">
        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="List name"
          hint="What a client passes as ?list=. Lowercase letters, digits and . _ -"
          :error="problem('name') ?? clash"
          required
        >
          <TextInput
            :id="id"
            v-model="draft.name"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
            :disabled="readOnly"
            autocomplete="off"
            placeholder="highlights"
            data-testid="rule-name"
          />
        </FormField>

        <FormField
          v-slot="{ id, describedBy }"
          label="Status"
          hint="A disabled rule is kept but computes and serves nothing."
        >
          <SelectInput
            :id="id"
            :model-value="draft.enabled ? 'on' : 'off'"
            :aria-describedby="describedBy"
            :disabled="readOnly"
            data-testid="rule-enabled"
            @update:model-value="draft.enabled = $event === 'on'"
          >
            <option value="off">Disabled</option>
            <option value="on">Enabled</option>
          </SelectInput>
        </FormField>

        <DurationField
          v-model="draft.window"
          label="Window"
          hint="Only recordings created this recently are considered."
          :error="problem('window')"
          :disabled="readOnly"
          testid="rule-window"
        />
        <DurationField
          v-model="draft.refresh"
          label="Refresh every"
          hint="How often the list is recomputed. In between it does not change."
          :error="problem('refresh')"
          :disabled="readOnly"
          testid="rule-refresh"
        />

        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="Size"
          :hint="`The most recordings the list holds, up to ${MAX_LIMIT}.`"
          :error="problem('limit')"
        >
          <TextInput
            :id="id"
            v-model="draft.limit"
            inputmode="numeric"
            autocomplete="off"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
            :disabled="readOnly"
            data-testid="rule-limit"
          />
        </FormField>
      </section>

      <section class="rule__section">
        <h3 class="rule__heading">Filters</h3>
        <p class="rule__help">
          A recording is selected only when every filter holds. Tags and metadata paths are whatever
          your recordings carry; suggestions come from the newest ones.
        </p>
        <FilterBuilder
          v-model="draft.filters"
          :keys="keys"
          :problems="shownProblems ? built.problems : []"
          :disabled="readOnly"
        />
      </section>

      <section class="rule__section">
        <h3 class="rule__heading">Order</h3>
        <p class="rule__help">
          Without an order the list is newest first. To rank by a value, name a number in the
          metadata; recordings without one go last. Ties go to the newer recording.
        </p>
        <div class="rule__grid">
          <FormField v-slot="{ id, describedBy }" label="Rank by">
            <SelectInput
              :id="id"
              :model-value="draft.order.enabled ? 'meta' : 'newest'"
              :aria-describedby="describedBy"
              :disabled="readOnly"
              data-testid="order-mode"
              @update:model-value="draft.order.enabled = $event === 'meta'"
            >
              <option value="newest">Newest first</option>
              <option value="meta">A number in the metadata</option>
            </SelectInput>
          </FormField>
          <template v-if="draft.order.enabled">
            <FormField
              v-slot="{ id, describedBy, invalid }"
              label="Metadata path"
              :error="problem('order.path')"
            >
              <TextInput
                :id="id"
                v-model="draft.order.path"
                list="rule-order-paths"
                autocomplete="off"
                :aria-describedby="describedBy"
                :aria-invalid="invalid"
                :disabled="readOnly"
                placeholder="score"
                data-testid="order-path"
              />
              <datalist id="rule-order-paths">
                <option v-for="k in keys?.metaKeys ?? []" :key="k.value" :value="k.value" />
              </datalist>
            </FormField>
            <FormField v-slot="{ id, describedBy }" label="Direction">
              <SelectInput
                :id="id"
                v-model="draft.order.direction"
                :aria-describedby="describedBy"
                :disabled="readOnly"
                data-testid="order-direction"
              >
                <option value="desc">Highest first</option>
                <option value="asc">Lowest first</option>
              </SelectInput>
            </FormField>
          </template>
        </div>
      </section>

      <section class="rule__section" data-testid="rule-preview">
        <div class="rule__preview-head">
          <h3 class="rule__heading">Preview</h3>
          <IonButton
            fill="outline"
            size="small"
            :disabled="previewing"
            data-testid="preview-button"
            @click="preview"
          >
            {{ previewing ? 'Evaluating...' : 'Preview' }}
          </IonButton>
        </div>
        <p class="rule__help">
          Evaluates this rule against the recordings right now. Nothing is stored or published.
        </p>

        <ul v-if="visibleProblems.length > 0" class="rule__faults" role="alert">
          <li v-for="p in visibleProblems" :key="p.path + p.message">
            <code>{{ p.path }}</code> {{ p.message }}
          </li>
        </ul>
        <ul v-if="previewFaults.length > 0" class="rule__faults" role="alert">
          <li v-for="f in previewFaults" :key="f.path + f.message">
            <code>{{ f.path }}</code> {{ f.message }}
          </li>
        </ul>
        <ErrorPanel
          v-if="previewFailure !== null"
          :message="previewFailure.summary"
          :detail="previewFailure.detail"
          :request-id="previewFailure.reference"
        />

        <template v-if="rows !== null">
          <p class="rule__count" role="status" data-testid="preview-count">
            <StatusBadge :status="rows.length > 0 ? 'ok' : 'warn'">
              {{ rows.length }} {{ rows.length === 1 ? 'recording' : 'recordings' }}
            </StatusBadge>
            <span v-if="previewedAt">as of {{ when(previewedAt) }}, in list order</span>
          </p>
          <DataTable :columns="columns" :rows="rows" row-key="recordingId">
            <template #cell-createdAt="{ row }">{{ when(row.createdAt) }}</template>
            <template #cell-tags="{ row }">
              <span class="rule__tags">
                <StatusBadge v-for="t in row.tags" :key="t" small :icon="false">{{
                  t
                }}</StatusBadge>
                <span v-if="row.tags.length === 0" class="rule__muted">none</span>
              </span>
            </template>
            <template #cell-meta="{ row }">
              <span class="rule__meta">{{ metaText(row) || 'none' }}</span>
            </template>
            <template #empty>No recording in the window matches every filter.</template>
          </DataTable>
        </template>
      </section>
    </div>

    <template #actions>
      <IonButton fill="clear" data-testid="rule-cancel" @click="emit('close')">
        {{ readOnly ? 'Close' : 'Cancel' }}
      </IonButton>
      <IonButton v-if="!readOnly" data-testid="rule-done" @click="done">
        {{ rule === null ? 'Add to draft' : 'Update draft' }}
      </IonButton>
    </template>
  </Dialog>
</template>

<style scoped>
.rule {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-5);
}

.rule__grid {
  display: grid;
  gap: var(--ds-space-4);
  grid-template-columns: repeat(auto-fit, minmax(14rem, 1fr));
}

.rule__heading {
  font-size: var(--ds-font-size-lg);
  margin: 0 0 var(--ds-space-1);
}

.rule__help {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-3);
}

.rule__preview-head {
  align-items: center;
  display: flex;
  justify-content: space-between;
}

.rule__faults {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-3);
  padding-left: var(--ds-space-4);
}

.rule__count {
  align-items: center;
  display: flex;
  gap: var(--ds-space-2);
  margin: 0 0 var(--ds-space-2);
}

.rule__tags {
  display: inline-flex;
  flex-wrap: wrap;
  gap: var(--ds-space-1);
}

.rule__meta {
  font-size: var(--ds-font-size-sm);
  font-variant-numeric: tabular-nums;
}

.rule__muted {
  color: var(--ds-text-muted);
}
</style>
