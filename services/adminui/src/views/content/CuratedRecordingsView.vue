<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onMounted, ref, shallowRef } from 'vue'
import { RouterLink } from 'vue-router'

import {
  conflictsFrom,
  getDraft,
  isStaleRevision,
  patchDraft,
  validateDocument,
  type ConflictDetails,
  type DraftSnapshot,
  type ValidationIssue,
} from '@/api/config'
import { describeFailure, type FailureMessage } from '@/api/messages'
import {
  getCurationStatus,
  getRecordingKeys,
  type CurationStatus,
  type RecordingKeys,
  type RuleStatus,
} from '@/api/patch'
import { ApiError } from '@/api/errors'
import { hasRoleAtLeast } from '@/auth/roles'
import {
  Breadcrumbs,
  DataTable,
  Dialog,
  EmptyState,
  ErrorPanel,
  PageHeader,
  Panel,
  StatusBadge,
  ViewState,
} from '@/components/ui'
import type { DataTableColumn, StatusKind } from '@/components/ui'
import { useToast } from '@/composables/useToast'
import {
  changeSet,
  clone,
  resolveChangeSet,
  valueAtPath,
  type DraftChange,
} from '@/config/changeSet'
import CreateVersionDialog from '@/config/CreateVersionDialog.vue'
import { diffDocuments, documentDiff } from '@/config/diff'
import DiffView from '@/config/DiffView.vue'
import MergeConflictDialog from '@/config/MergeConflictDialog.vue'
import RuleEditor from '@/curation/RuleEditor.vue'
import {
  MAX_RULES,
  NAMESPACE,
  describeRule,
  humanDuration,
  rulesOf,
  withRules,
  type WireRule,
} from '@/curation/rule'
import { useSessionStore } from '@/stores/session'

/**
 * Curated recordings: the opt-in rules that make Patch compute a recording list.
 *
 * A rule says what belongs in a list (a lookback window, filters on tags and on the
 * recordings' metadata, an optional number to rank by, a size) and how often to recompute
 * it. Patch evaluates every enabled rule on a schedule and serves the result at
 * `GET /patch/v1/recordings?list=<name>`. Nothing on this page, or in the service, knows
 * what a deployment's tags or metadata mean.
 *
 * Editing is the Config flow and not a second write path. The rules are the `patch.curation`
 * namespace's DRAFT: this page stages edits in memory, saves them as a change set against
 * the revision it read (the same save the namespace editor makes, with the same merge
 * editor on a conflict), then offers to cut a version (the same dialog) and to publish it
 * through the release composer, which carries the type-to-confirm gate for LIVE. What Patch
 * is computing right now comes from the LIVE release and is read-only here.
 */

const session = useSessionStore()
const toast = useToast()

const canEdit = computed(
  () => session.status === 'authenticated' && hasRoleAtLeast(session.roles, 'live_ops'),
)
const isAdmin = computed(
  () => session.status === 'authenticated' && hasRoleAtLeast(session.roles, 'admin'),
)

const loading = ref(true)
const failure = ref<FailureMessage | null>(null)
/** The namespace does not exist (a Config that predates it): different advice from a failure. */
const missing = ref(false)

const baseline = shallowRef<unknown>(withRules([]))
const document = shallowRef<unknown>(withRules([]))
const revision = ref(0)
const updatedAt = ref<string | null>(null)

const status = ref<CurationStatus | null>(null)
const statusFailure = ref<FailureMessage | null>(null)
const keys = ref<RecordingKeys | null>(null)

const rules = computed(() => rulesOf(document.value))
const changes = computed(() => diffDocuments(baseline.value, document.value))
const dirty = computed(() => changes.value.length > 0)

const editorOpen = ref(false)
const editing = ref<number | null>(null)
const reviewOpen = ref(false)
const createOpen = ref(false)

const saving = ref(false)
const saveFailure = ref<FailureMessage | null>(null)
const serverIssues = ref<ValidationIssue[] | null>(null)
const merge = ref<ConflictDetails | null>(null)
const mergeChangeSet = ref<DraftChange[] | null>(null)
/** The step the person is on after a save: saved, then versioned, then publish. */
const savedAt = ref<string | null>(null)
const versioned = ref<number | null>(null)

const liveByName = computed(() => {
  const map = new Map<string, RuleStatus>()
  for (const rule of status.value?.rules ?? []) map.set(rule.name, rule)
  return map
})

interface Row {
  index: number
  rule: WireRule
  live: RuleStatus | undefined
}

const rows = computed<Row[]>(() =>
  rules.value.map((rule, index) => ({ index, rule, live: liveByName.value.get(rule.name) })),
)

const columns: DataTableColumn[] = [
  { key: 'enabled', label: 'Enabled' },
  { key: 'name', label: 'List', mono: true },
  { key: 'window', label: 'Window' },
  { key: 'refresh', label: 'Refresh' },
  { key: 'limit', label: 'Size', align: 'end' },
  { key: 'state', label: 'On live' },
  { key: 'computed', label: 'Last computed' },
  { key: 'count', label: 'Holds', align: 'end' },
  { key: 'actions', label: '', align: 'end' },
]

async function load(): Promise<void> {
  loading.value = true
  failure.value = null
  missing.value = false
  try {
    applyDraft(await getDraft(NAMESPACE))
  } catch (error) {
    if (error instanceof ApiError && error.code === 'not_found') missing.value = true
    else failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
  // Live status and suggestions are context, not the page: their failure is a note.
  void refreshContext()
}

async function refreshContext(): Promise<void> {
  statusFailure.value = null
  const [s, k] = await Promise.allSettled([getCurationStatus(), getRecordingKeys()])
  if (s.status === 'fulfilled') status.value = s.value
  else {
    status.value = null
    statusFailure.value = describeFailure(s.reason)
  }
  keys.value = k.status === 'fulfilled' ? k.value : null
}

function applyDraft(draft: DraftSnapshot): void {
  baseline.value = clone(draft.document)
  document.value = clone(draft.document)
  revision.value = draft.revision
  updatedAt.value = draft.updatedAt
  serverIssues.value = null
  merge.value = null
  mergeChangeSet.value = null
}

function setRules(next: WireRule[]): void {
  document.value = withRules(next)
  savedAt.value = null
}

function toggle(index: number): void {
  if (!canEdit.value) return
  setRules(rules.value.map((r, i) => (i === index ? { ...r, enabled: !r.enabled } : r)))
}

function addRule(): void {
  editing.value = null
  editorOpen.value = true
}

function editRule(index: number): void {
  editing.value = index
  editorOpen.value = true
}

function removeRule(index: number): void {
  setRules(rules.value.filter((_, i) => i !== index))
}

function onRuleDone(rule: WireRule): void {
  if (editing.value === null) setRules([...rules.value, rule])
  else setRules(rules.value.map((r, i) => (i === editing.value ? rule : r)))
  editorOpen.value = false
}

const otherNames = computed(() =>
  rules.value.filter((_, i) => i !== editing.value).map((r) => r.name),
)

function discard(): void {
  document.value = clone(baseline.value)
  serverIssues.value = null
  saveFailure.value = null
}

async function save(): Promise<void> {
  if (saving.value || !canEdit.value || !dirty.value) return
  saving.value = true
  saveFailure.value = null
  try {
    // Config's validator is the authority on whether this can become a version.
    const verdict = await validateDocument(NAMESPACE, document.value)
    if (!verdict.valid) {
      serverIssues.value = verdict.errors
      return
    }
    serverIssues.value = null
    await sendChanges(changeSet(baseline.value, document.value), revision.value)
  } catch (error) {
    saveFailure.value = describeFailure(error)
  } finally {
    saving.value = false
  }
}

async function sendChanges(changesToSend: DraftChange[], baseRevision: number): Promise<void> {
  try {
    const saved = await patchDraft(NAMESPACE, baseRevision, changesToSend)
    applyDraft(saved.draft)
    savedAt.value = saved.draft.updatedAt
    versioned.value = null
    toast.success(
      saved.saves.length > 0
        ? `Draft saved, merged with ${saved.saves.length} other save${saved.saves.length === 1 ? '' : 's'}.`
        : 'Draft saved.',
    )
  } catch (error) {
    const details = conflictsFrom(error)
    if (details !== null) {
      merge.value = details
      mergeChangeSet.value = changesToSend
      return
    }
    if (isStaleRevision(error)) await load()
    throw error
  }
}

const mergeMine = computed<Record<number, unknown>>(() => {
  const mine: Record<number, unknown> = {}
  for (const conflict of merge.value?.conflicts ?? []) {
    mine[conflict.change] = valueAtPath(document.value, conflict.path)
  }
  return mine
})
const mergeOthers = computed(() =>
  Math.max(0, (mergeChangeSet.value?.length ?? 0) - (merge.value?.conflicts.length ?? 0)),
)

async function onMergeSubmit(results: Map<number, unknown>): Promise<void> {
  const details = merge.value
  const refused = mergeChangeSet.value
  if (details === null || refused === null) return
  saving.value = true
  try {
    await sendChanges(resolveChangeSet(refused, details.conflicts, results), revision.value)
  } catch (error) {
    merge.value = null
    mergeChangeSet.value = null
    saveFailure.value = describeFailure(error)
  } finally {
    saving.value = false
  }
}

async function onMergeDiscard(): Promise<void> {
  merge.value = null
  mergeChangeSet.value = null
  await load()
}

async function onVersionCreated(version: number): Promise<void> {
  createOpen.value = false
  versioned.value = version
  toast.success(`Version ${version} created.`)
  await load()
}

async function onReloadFromCreate(): Promise<void> {
  createOpen.value = false
  await load()
}

const reviewChanges = computed(() => documentDiff(baseline.value, document.value))

const STATE_BADGE: Record<string, { status: StatusKind; label: string }> = {
  serving: { status: 'ok', label: 'Serving' },
  pending: { status: 'warn', label: 'Computing' },
  disabled: { status: 'neutral', label: 'Disabled' },
  error: { status: 'danger', label: 'Error' },
}

function liveBadge(row: Row): { status: StatusKind; label: string } {
  if (row.live === undefined) return { status: 'neutral', label: 'Not published' }
  return STATE_BADGE[row.live.state] ?? STATE_BADGE.error
}

function when(iso: string | null): string {
  if (iso === null) return '-'
  const at = new Date(iso)
  return Number.isNaN(at.getTime()) ? iso : at.toLocaleString()
}

const liveErrors = computed(() =>
  (status.value?.rules ?? []).flatMap((r) => r.errors.map((e) => ({ name: r.name, ...e }))),
)

onMounted(load)
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <IonMenuButton slot="start" />
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page" data-testid="curation-page">
        <PageHeader
          title="Curated recordings"
          subtitle="Lists of recordings Patch computes from rules you write."
          :updated-at="updatedAt"
        >
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <IonButton
              v-if="canEdit && rules.length > 0"
              :disabled="rules.length >= MAX_RULES"
              data-testid="add-rule"
              @click="addRule"
            >
              Add a rule
            </IonButton>
          </template>
        </PageHeader>

        <EmptyState
          v-if="missing"
          title="This deployment does not have the rules document yet"
          detail="The patch.curation namespace is created by 'config seed'. Run it, then reload this page."
          data-testid="curation-missing"
        />

        <ViewState
          v-else
          :loading="loading"
          :failure="failure"
          loading-label="Reading the draft..."
          @retry="load"
        >
          <Panel v-if="rules.length === 0" data-testid="curation-empty">
            <EmptyState
              title="Curated recordings are off"
              detail="Nothing is computed until you add a rule. A rule picks recordings by tag and by their metadata inside a recent window, optionally ranks them by a number, and Patch recomputes the list on a schedule and holds it steady in between. Clients read it at ?list=<name>, the same way they read a hand-published list."
            >
              <template #actions>
                <IonButton v-if="canEdit" data-testid="add-first-rule" @click="addRule">
                  Add your first rule
                </IonButton>
                <p v-else class="curation__muted">
                  Editing needs the live ops role. You can still read everything here.
                </p>
              </template>
            </EmptyState>
            <ol class="curation__steps">
              <li>Add a rule: name the list, choose a window, and add filters.</li>
              <li>Preview it to see exactly which recordings it would pick.</li>
              <li>Save the draft, create a version and publish it like any other config.</li>
            </ol>
          </Panel>

          <template v-else>
            <p
              v-if="statusFailure !== null"
              class="curation__note"
              role="status"
              data-testid="status-unavailable"
            >
              What Patch is computing on live could not be read ({{ statusFailure.summary }}). The
              rules below are the draft.
            </p>
            <p
              v-else-if="status !== null && status.loadError !== null"
              class="curation__note"
              role="alert"
            >
              Patch could not reload the published rules ({{ status.loadError }}). It is still using
              the last good ones.
            </p>

            <Panel
              v-if="liveErrors.length > 0"
              title="Rules Patch could not run"
              data-testid="live-errors"
            >
              <ul class="curation__faults">
                <li v-for="e in liveErrors" :key="e.path + e.message">
                  <strong>{{ e.name || 'unnamed' }}</strong
                  >: <code>{{ e.path }}</code> {{ e.message }}
                </li>
              </ul>
            </Panel>

            <Panel :padding="false" class="curation__table">
              <DataTable :columns="columns" :rows="rows" row-key="index">
                <template #cell-enabled="{ row }">
                  <label class="switch">
                    <input
                      type="checkbox"
                      role="switch"
                      :checked="row.rule.enabled"
                      :disabled="!canEdit"
                      :aria-label="`${row.rule.enabled ? 'Disable' : 'Enable'} ${row.rule.name}`"
                      data-testid="rule-toggle"
                      @change="toggle(row.index)"
                    />
                    <span>{{ row.rule.enabled ? 'On' : 'Off' }}</span>
                  </label>
                </template>
                <template #cell-name="{ row }">
                  <button
                    type="button"
                    class="curation__link"
                    :title="describeRule(row.rule)"
                    data-testid="rule-open"
                    @click="editRule(row.index)"
                  >
                    {{ row.rule.name }}
                  </button>
                </template>
                <template #cell-window="{ row }">{{ humanDuration(row.rule.window) }}</template>
                <template #cell-refresh="{ row }">{{ humanDuration(row.rule.refresh) }}</template>
                <template #cell-limit="{ row }">{{ row.rule.limit }}</template>
                <template #cell-state="{ row }">
                  <StatusBadge small :status="liveBadge(row).status">{{
                    liveBadge(row).label
                  }}</StatusBadge>
                </template>
                <template #cell-computed="{ row }">{{
                  when(row.live?.computedAt ?? null)
                }}</template>
                <template #cell-count="{ row }">{{ row.live?.size ?? '-' }}</template>
                <template #cell-actions="{ row }">
                  <IonButton
                    fill="clear"
                    size="small"
                    :data-testid="canEdit ? 'rule-edit' : 'rule-view'"
                    @click.stop="editRule(row.index)"
                  >
                    {{ canEdit ? 'Edit' : 'View' }}
                  </IonButton>
                  <IonButton
                    v-if="canEdit"
                    fill="clear"
                    size="small"
                    color="danger"
                    data-testid="rule-remove"
                    @click.stop="removeRule(row.index)"
                  >
                    Remove
                  </IonButton>
                </template>
              </DataTable>
            </Panel>
            <p class="curation__muted">
              “On live” and the last two columns are what Patch is computing from the
              <strong>published</strong> release; the rest is your draft. A change reaches players
              only after you publish it.
            </p>
          </template>

          <Panel v-if="dirty" class="curation__staged" data-testid="staged-bar">
            <div class="staged">
              <p class="staged__text" role="status">
                <StatusBadge status="warn">
                  {{ changes.length }} unsaved {{ changes.length === 1 ? 'change' : 'changes' }}
                </StatusBadge>
                Staged in this page only. Nothing is saved or published yet.
              </p>
              <div class="staged__actions">
                <IonButton fill="clear" data-testid="review-changes" @click="reviewOpen = true">
                  Review changes
                </IonButton>
                <IonButton
                  v-if="canEdit"
                  fill="clear"
                  color="medium"
                  data-testid="discard-changes"
                  @click="discard"
                >
                  Discard
                </IonButton>
                <IonButton v-if="canEdit" :disabled="saving" data-testid="save-draft" @click="save">
                  {{ saving ? 'Saving...' : 'Save draft' }}
                </IonButton>
              </div>
            </div>
            <ul v-if="serverIssues !== null" class="curation__faults" role="alert">
              <li v-for="i in serverIssues" :key="i.pointer + i.message">
                <code>{{ i.pointer || 'document' }}</code> {{ i.message }}
              </li>
            </ul>
            <ErrorPanel
              v-if="saveFailure !== null"
              :message="saveFailure.summary"
              :detail="saveFailure.detail"
              :request-id="saveFailure.reference"
            />
          </Panel>

          <Panel
            v-else-if="canEdit && savedAt !== null"
            title="Next: version and publish"
            data-testid="publish-steps"
          >
            <p class="curation__muted">
              <StatusBadge status="ok">Draft saved</StatusBadge>
              The draft is not live. Cut a version from it, then publish that version to a channel
              with the release composer. Publishing to live asks you to type
              <code>live</code> to confirm.
            </p>
            <div class="staged__actions">
              <IonButton
                v-if="versioned === null"
                data-testid="create-version"
                @click="createOpen = true"
              >
                Create a version
              </IonButton>
              <template v-else>
                <StatusBadge status="ok">Version {{ versioned }} created</StatusBadge>
                <RouterLink to="/config/releases/dev/compose" data-testid="publish-dev">
                  Publish to dev
                </RouterLink>
                <RouterLink to="/config/releases/staging/compose" data-testid="publish-staging">
                  Publish to staging
                </RouterLink>
                <RouterLink
                  v-if="isAdmin"
                  to="/config/releases/live/compose"
                  data-testid="publish-live"
                >
                  Publish to live
                </RouterLink>
              </template>
            </div>
          </Panel>
        </ViewState>
      </div>
    </IonContent>

    <RuleEditor
      :open="editorOpen"
      :rule="editing === null ? null : (rules[editing] ?? null)"
      :other-names="otherNames"
      :keys="keys"
      :read-only="!canEdit"
      @close="editorOpen = false"
      @done="onRuleDone"
    />

    <Dialog :open="reviewOpen" title="Review your changes" size="lg" @close="reviewOpen = false">
      <DiffView
        :changes="reviewChanges"
        from-ref="Saved draft"
        to-ref="Your edits"
        :from-document="baseline"
        :to-document="document"
      />
      <template #actions>
        <IonButton fill="clear" data-testid="review-close" @click="reviewOpen = false">
          Close
        </IonButton>
      </template>
    </Dialog>

    <MergeConflictDialog
      :is-open="merge !== null"
      :conflicts="merge?.conflicts ?? []"
      :saves="merge?.saves ?? []"
      :mine="mergeMine"
      :other-changes="mergeOthers"
      :pending="saving"
      subject="draft"
      @dismiss="merge = null"
      @submit="onMergeSubmit"
      @discard="onMergeDiscard"
    />

    <CreateVersionDialog
      v-if="canEdit"
      :is-open="createOpen"
      :namespace="NAMESPACE"
      :revision="revision"
      :local-changes="[]"
      @created="onVersionCreated"
      @dismiss="createOpen = false"
      @reload-draft="onReloadFromCreate"
    />
  </IonPage>
</template>

<style scoped>
.curation__steps {
  color: var(--ds-text-muted);
  margin: 0 auto var(--ds-space-3);
  max-width: 36rem;
  padding-left: var(--ds-space-5);
}

.curation__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-3) 0;
}

.curation__note {
  background: var(--ds-surface-sunken);
  border-radius: var(--ds-radius-sm);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-3);
  padding: var(--ds-space-2) var(--ds-space-3);
}

.curation__faults {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-sm);
  margin: 0;
  padding-left: var(--ds-space-4);
}

.curation__link {
  background: none;
  border: 0;
  color: var(--ds-accent);
  cursor: pointer;
  font: inherit;
  padding: 0;
  text-decoration: underline;
}

.curation__table {
  margin-bottom: var(--ds-space-2);
}

.curation__staged {
  margin-top: var(--ds-space-4);
}

.staged {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3);
  justify-content: space-between;
}

.staged__text {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  margin: 0;
}

.staged__actions {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3);
}

.switch {
  align-items: center;
  cursor: pointer;
  display: inline-flex;
  gap: var(--ds-space-2);
}
</style>
