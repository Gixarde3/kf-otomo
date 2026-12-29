<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onMounted, ref, shallowRef } from 'vue'
import { RouterLink } from 'vue-router'

import AnnouncementCard from '@/announcements/AnnouncementCard.vue'
import AnnouncementEditor from '@/announcements/AnnouncementEditor.vue'
import {
  NAMESPACE,
  announcementsOf,
  boundaries,
  feedAt,
  hiddenReason,
  rowValid,
  standing,
  withAnnouncements,
  type Standing,
  type WireAnnouncement,
} from '@/announcements/model'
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
import { ApiError } from '@/api/errors'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { hasRoleAtLeast } from '@/auth/roles'
import {
  Breadcrumbs,
  DataTable,
  Dialog,
  EmptyState,
  ErrorPanel,
  FormField,
  PageHeader,
  Panel,
  SelectInput,
  StatusBadge,
  TextInput,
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
import { browserZone, toLocalIn } from '@/liveops/maintenanceForm'
import { useSessionStore } from '@/stores/session'

/**
 * Announcements: the rows players may be shown, composed, previewed and scheduled.
 *
 * The announcements are the `announcements` namespace's DRAFT, and this page edits that
 * draft rather than keeping a store of its own. Edits are staged in memory, saved as a change
 * set against the revision the page read (the same save the namespace editor makes, with the
 * same merge editor on a conflict), then versioned with the same dialog and published through
 * the release composer, which carries the type-to-confirm gate for LIVE. So an announcement
 * rolls back with the release it shipped in, and its audit is Config's.
 *
 * That also fixes what "publish" and "unpublish" mean here. They mark a row published or as a
 * draft in the draft, which only reaches players once the draft is saved, versioned and
 * released. The page says so where the buttons are, because a button called Publish that did
 * not publish would be a trap.
 *
 * The body is plain text, as the namespace's schema stores it. The form refuses text that
 * looks like markup instead of rendering it: a tag typed here would reach players literally.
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
/** The namespace does not exist: different advice from a failure. */
const missing = ref(false)

const baseline = shallowRef<unknown>(withAnnouncements([]))
const document = shallowRef<unknown>(withAnnouncements([]))
const revision = ref(0)
const updatedAt = ref<string | null>(null)

const rows = computed(() => announcementsOf(document.value))
const changes = computed(() => diffDocuments(baseline.value, document.value))
const dirty = computed(() => changes.value.length > 0)
const reviewChanges = computed(() => documentDiff(baseline.value, document.value))

const editorOpen = ref(false)
const editing = ref<number | null>(null)
const reviewOpen = ref(false)
const createOpen = ref(false)

const saving = ref(false)
const saveFailure = ref<FailureMessage | null>(null)
const serverIssues = ref<ValidationIssue[] | null>(null)
const merge = ref<ConflictDetails | null>(null)
const mergeChangeSet = ref<DraftChange[] | null>(null)
/** The step after a save: saved, then versioned, then released. */
const savedAt = ref<string | null>(null)
const versioned = ref<number | null>(null)

/** The zone times are shown in. Typing them is the editor's own choice. */
const zone = browserZone()

// ---------------------------------------------------------------------------
// The table
// ---------------------------------------------------------------------------

interface Row {
  index: number
  row: WireAnnouncement
  standing: Standing
  /** Whether the row, with the others, would be refused by the form's rules. */
  valid: boolean
}

const now = ref(new Date())

const tableRows = computed<Row[]>(() =>
  rows.value.map((row, index) => ({
    index,
    row,
    standing: standing(row, now.value),
    valid: rowValid(
      row,
      rows.value.filter((_, other) => other !== index),
    ),
  })),
)

const columns: DataTableColumn[] = [
  { key: 'title', label: 'Title' },
  { key: 'id', label: 'Id', mono: true },
  { key: 'locale', label: 'Language', mono: true },
  { key: 'state', label: 'State' },
  { key: 'window', label: 'Window' },
  { key: 'order', label: 'Order', align: 'end' },
  { key: 'actions', label: '', align: 'end' },
]

const STANDING_BADGE: Record<Standing, { status: StatusKind; label: string }> = {
  draft: { status: 'neutral', label: 'Draft' },
  scheduled: { status: 'info', label: 'Scheduled' },
  live: { status: 'ok', label: 'Live' },
  expired: { status: 'warn', label: 'Expired' },
}

function local(iso: string | null): string {
  return iso === null ? '' : toLocalIn(iso, zone).replace('T', ' ')
}

function windowText(row: WireAnnouncement): string {
  if (row.starts_at === null && row.ends_at === null) return 'Always'
  const from = row.starts_at === null ? 'any time' : local(row.starts_at)
  const to = row.ends_at === null ? 'no end' : local(row.ends_at)
  return `${from} to ${to}`
}

// ---------------------------------------------------------------------------
// Loading and staging
// ---------------------------------------------------------------------------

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
}

function applyDraft(draft: DraftSnapshot): void {
  baseline.value = clone(draft.document)
  document.value = clone(draft.document)
  revision.value = draft.revision
  updatedAt.value = draft.updatedAt
  serverIssues.value = null
  merge.value = null
  mergeChangeSet.value = null
  now.value = new Date()
}

function setRows(next: WireAnnouncement[]): void {
  document.value = withAnnouncements(next)
  savedAt.value = null
}

function addRow(): void {
  editing.value = null
  editorOpen.value = true
}

function editRow(index: number): void {
  editing.value = index
  editorOpen.value = true
}

function removeRow(index: number): void {
  setRows(rows.value.filter((_, i) => i !== index))
}

/** Marks a row published, or back to a draft. Nothing reaches players until it is released. */
function setPublished(index: number, published: boolean): void {
  if (!canEdit.value) return
  setRows(rows.value.map((row, i) => (i === index ? { ...row, published } : row)))
}

function onRowDone(row: WireAnnouncement): void {
  if (editing.value === null) setRows([...rows.value, row])
  else setRows(rows.value.map((existing, i) => (i === editing.value ? row : existing)))
  editorOpen.value = false
}

/** The rows the editor must not collide with: all of them but the one being edited. */
const otherRows = computed(() => rows.value.filter((_, i) => i !== editing.value))

function discard(): void {
  document.value = clone(baseline.value)
  serverIssues.value = null
  saveFailure.value = null
}

// ---------------------------------------------------------------------------
// Saving: the namespace editor's own save
// ---------------------------------------------------------------------------

/** Rows the form's rules refuse, which would only fail at Config. */
const invalidCount = computed(() => tableRows.value.filter((entry) => !entry.valid).length)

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

// ---------------------------------------------------------------------------
// What players see
// ---------------------------------------------------------------------------

const previewLocale = ref('en')
/** `now`, or the RFC 3339 instant of a start or end in the draft. */
const previewMoment = ref('now')

const moments = computed(() => {
  const list: { value: string; label: string }[] = [{ value: 'now', label: 'Right now' }]
  const seen = new Set<string>()
  for (const edge of boundaries(rows.value)) {
    const key = `${edge.at}|${edge.kind}|${edge.id}`
    if (seen.has(key)) continue
    seen.add(key)
    list.push({
      value: edge.at,
      label: `${local(edge.at)}: “${edge.title}” ${edge.kind}`,
    })
  }
  return list
})

const previewAt = computed(() =>
  previewMoment.value === 'now' ? now.value : new Date(previewMoment.value),
)

const feed = computed(() => feedAt(rows.value, previewAt.value, previewLocale.value))

/** Published rows the player does not see at that moment, each with the reason. */
const hidden = computed(() =>
  rows.value
    .map((row) => ({ row, reason: hiddenReason(row, previewAt.value) }))
    .filter((entry) => entry.reason !== null),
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
      <div class="ds-page" data-testid="announcements-page">
        <PageHeader
          title="Announcements"
          subtitle="Compose, schedule and preview what players are told."
          :updated-at="updatedAt"
        >
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <IonButton v-if="canEdit && !missing" data-testid="add-announcement" @click="addRow">
              Add an announcement
            </IonButton>
          </template>
        </PageHeader>

        <EmptyState
          v-if="missing"
          title="This deployment does not have an announcements namespace yet"
          detail="Create a client namespace called announcements and paste in the schema from the namespace presets guide, then reload this page."
          data-testid="announcements-missing"
        >
          <template #actions>
            <RouterLink to="/config">Go to namespaces</RouterLink>
          </template>
        </EmptyState>

        <ViewState
          v-else
          :loading="loading"
          :failure="failure"
          loading-label="Reading the draft..."
          @retry="load"
        >
          <Panel v-if="rows.length === 0" data-testid="announcements-empty">
            <EmptyState
              title="No announcements yet"
              detail="An announcement is a title and a body, in one language per row, with an optional start and end. Nothing reaches players until you save the draft, create a version and release it."
            >
              <template #actions>
                <IonButton v-if="canEdit" data-testid="add-first" @click="addRow">
                  Write the first one
                </IonButton>
                <p v-else class="ann__muted">
                  Editing needs the live ops role. You can still read everything here.
                </p>
              </template>
            </EmptyState>
          </Panel>

          <template v-else>
            <Panel :padding="false" class="ann__table">
              <DataTable :columns="columns" :rows="tableRows" row-key="index">
                <template #cell-title="{ row }">
                  <button
                    type="button"
                    class="ann__link"
                    data-testid="announcement-open"
                    @click="editRow(row.index)"
                  >
                    {{ row.row.title || 'Untitled' }}
                  </button>
                  <StatusBadge v-if="!row.valid" status="danger" small data-testid="row-invalid">
                    needs fixing
                  </StatusBadge>
                </template>
                <template #cell-id="{ row }"
                  ><span class="ann__nowrap">{{ row.row.id }}</span></template
                >
                <template #cell-locale="{ row }">{{ row.row.locale }}</template>
                <template #cell-state="{ row }">
                  <StatusBadge small :status="STANDING_BADGE[row.standing].status">
                    {{ STANDING_BADGE[row.standing].label }}
                  </StatusBadge>
                </template>
                <template #cell-window="{ row }">
                  <span class="ann__nowrap">{{ windowText(row.row) }}</span>
                </template>
                <template #cell-order="{ row }">{{ row.row.order }}</template>
                <template #cell-actions="{ row }">
                  <IonButton
                    fill="clear"
                    size="small"
                    :data-testid="canEdit ? 'announcement-edit' : 'announcement-view'"
                    @click.stop="editRow(row.index)"
                  >
                    {{ canEdit ? 'Edit' : 'View' }}
                  </IonButton>
                  <template v-if="canEdit">
                    <IonButton
                      v-if="row.row.published"
                      fill="clear"
                      size="small"
                      data-testid="announcement-unpublish"
                      @click.stop="setPublished(row.index, false)"
                    >
                      Unpublish
                    </IonButton>
                    <IonButton
                      v-else
                      fill="clear"
                      size="small"
                      data-testid="announcement-publish"
                      @click.stop="setPublished(row.index, true)"
                    >
                      Publish
                    </IonButton>
                    <IonButton
                      fill="clear"
                      size="small"
                      color="danger"
                      data-testid="announcement-remove"
                      @click.stop="removeRow(row.index)"
                    >
                      Remove
                    </IonButton>
                  </template>
                </template>
              </DataTable>
            </Panel>
            <p class="ann__muted">
              Publish and Unpublish mark a row in your draft. A change reaches players only after
              you save the draft, create a version and release it.
            </p>

            <Panel title="What players see" data-testid="announcements-preview">
              <div class="ann__controls">
                <FormField v-slot="{ id }" label="Language">
                  <TextInput :id="id" v-model="previewLocale" data-testid="preview-locale" />
                </FormField>
                <FormField v-slot="{ id }" label="At">
                  <SelectInput :id="id" v-model="previewMoment" data-testid="preview-moment">
                    <option v-for="option in moments" :key="option.value" :value="option.value">
                      {{ option.label }}
                    </option>
                  </SelectInput>
                </FormField>
              </div>
              <p class="ann__muted">
                This reads your draft, not what is live, using the rule a game applies: published,
                inside its window, in the player's language (or English), lowest order first.
              </p>

              <div v-if="feed.length > 0" class="ann__feed" data-testid="preview-feed">
                <AnnouncementCard
                  v-for="item in feed"
                  :key="`${item.id}-${item.locale}`"
                  :title="item.title"
                  :body="item.body"
                  :locale="item.locale"
                  :starts-at="item.starts_at"
                />
              </div>
              <p v-else class="ann__muted" data-testid="preview-empty">
                A player sees nothing at this moment.
              </p>

              <details v-if="hidden.length > 0" class="ann__hidden" data-testid="preview-hidden">
                <summary>Not shown at this moment ({{ hidden.length }})</summary>
                <ul>
                  <li v-for="entry in hidden" :key="`${entry.row.id}-${entry.row.locale}`">
                    <strong>{{ entry.row.title || entry.row.id }}</strong> ({{ entry.row.locale }}):
                    {{ entry.reason }}
                  </li>
                </ul>
              </details>
            </Panel>
          </template>

          <Panel v-if="dirty" class="ann__staged" data-testid="staged-bar">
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
                <IonButton
                  v-if="canEdit"
                  :disabled="saving || invalidCount > 0"
                  data-testid="save-draft"
                  @click="save"
                >
                  {{ saving ? 'Saving...' : 'Save draft' }}
                </IonButton>
              </div>
            </div>
            <p v-if="invalidCount > 0" class="ann__fault" role="alert" data-testid="save-blocked">
              {{ invalidCount }} {{ invalidCount === 1 ? 'row needs' : 'rows need' }} fixing before
              the draft can be saved. Open the marked rows.
            </p>
            <ul v-if="serverIssues !== null" class="ann__faults" role="alert">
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
            title="Next: version and release"
            data-testid="publish-steps"
          >
            <p class="ann__muted">
              <StatusBadge status="ok">Draft saved</StatusBadge>
              The draft is not live. Cut a version from it, then release that version to a channel
              with the release composer. Releasing to live asks you to type <code>live</code> to
              confirm.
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
                  Release to dev
                </RouterLink>
                <RouterLink to="/config/releases/staging/compose" data-testid="publish-staging">
                  Release to staging
                </RouterLink>
                <RouterLink
                  v-if="isAdmin"
                  to="/config/releases/live/compose"
                  data-testid="publish-live"
                >
                  Release to live
                </RouterLink>
              </template>
              <RouterLink
                :to="{ path: '/dashboard/audit', query: { source: 'config' } }"
                data-testid="audit-link"
              >
                See it in the audit log
              </RouterLink>
            </div>
          </Panel>
        </ViewState>
      </div>
    </IonContent>

    <AnnouncementEditor
      :open="editorOpen"
      :row="editing === null ? null : (rows[editing] ?? null)"
      :others="otherRows"
      :read-only="!canEdit"
      @close="editorOpen = false"
      @done="onRowDone"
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
.ann__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-3) 0;
}

.ann__table {
  margin-bottom: var(--ds-space-2);
}

.ann__nowrap {
  white-space: nowrap;
}

.ann__link {
  background: none;
  border: 0;
  color: var(--ds-accent);
  cursor: pointer;
  font: inherit;
  padding: 0;
  text-decoration: underline;
}

.ann__controls {
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: repeat(auto-fit, minmax(12rem, 1fr));
}

.ann__feed {
  display: grid;
  gap: var(--ds-space-3);
  margin-top: var(--ds-space-3);
}

.ann__hidden {
  font-size: var(--ds-font-size-sm);
  margin-top: var(--ds-space-3);
}

.ann__hidden summary {
  cursor: pointer;
}

.ann__fault,
.ann__faults {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-2) 0 0;
}

.ann__faults {
  padding-left: var(--ds-space-4);
}

.ann__staged {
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
</style>
