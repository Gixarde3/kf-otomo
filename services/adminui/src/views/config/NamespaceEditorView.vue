<script setup lang="ts">
import { useRouteParam } from '@/composables/useRouteParam'
import {
  IonButton,
  IonContent,
  IonHeader,
  IonMenuButton,
  IonPage,
  IonSpinner,
  IonToolbar,
} from '@ionic/vue'
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'

import {
  conflictsFrom,
  getDiff,
  getDraft,
  getSchema,
  isStaleRevision,
  patchDraft,
  validateDocument,
  type ConflictDetails,
  type DraftSnapshot,
  type SchemaSnapshot,
  type ValidationIssue,
  type VersionDiff,
} from '@/api/config'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { hasRoleAtLeast } from '@/auth/roles'
import {
  Breadcrumbs,
  CopyableId,
  EmptyState,
  ErrorPanel,
  PageHeader,
  Panel,
  Toolbar,
} from '@/components/ui'
import RoleGate from '@/components/RoleGate.vue'
import CreateVersionDialog from '@/config/CreateVersionDialog.vue'
import DiffView from '@/config/DiffView.vue'
import MergeConflictDialog from '@/config/MergeConflictDialog.vue'
import RawJsonEditor from '@/config/RawJsonEditor.vue'
import SchemaField from '@/config/SchemaField.vue'
import VersionsTab from '@/config/VersionsTab.vue'
import { keyIssues } from '@/config/table'
import {
  changeSet,
  resolveChangeSet,
  valueAtPath,
  type DraftChange,
  type SaveSummary,
} from '@/config/changeSet'
import { diffDocuments, formatPointer, type DocumentChange } from '@/config/diff'
import { clone, fieldOf, parseRaw, serialise, unclaimedIssues, withField } from '@/config/document'
import { buildForm, loadEnvelope, type FormModel } from '@/config/presentation'
import { validateLocally } from '@/config/validation'
import { useSessionStore } from '@/stores/session'

/**
 * The schema-driven editor for one namespace.
 *
 * Everything on screen is derived from documents the SERVER holds: the
 * namespace's JSON Schema, the draft, and the immutable versions. Nothing here
 * knows what a namespace contains. A game's table is arbitrary JSON with its own
 * schema, so the form is generated from the schema, the labels and grouping come
 * from optional presentation metadata the project authored, and whatever the form
 * model cannot lay out falls back to a raw JSON editor for that field alone.
 *
 * The reconciliation rule, which is the whole design of the two editing modes:
 * **the parsed document is the single source of truth, always.** The form writes
 * into it, the raw tab parses into it on every keystroke, and a save always
 * stores the document in hand. There is never a text buffer and a form model
 * that could disagree about what is about to be saved.
 *
 * Role gating is presentation (WEB-5). A viewer may open the route and read the
 * form, the JSON and the version history, but the editor renders no mutating
 * control for them and the gateway refuses the request regardless.
 *
 * Saving sends a change set (design/18 §2.1): the revision the draft was read at
 * plus the elements that changed, each carrying what it looked like here. Config
 * applies them to the draft as it stands, so a colleague's unrelated save survives
 * and two people editing different values both save without being asked anything.
 * A `409 conflicts` is the merge editor: only the elements that really collided,
 * with their value, ours, and a result to type. Cutting a version is a separate
 * mutation, cut from the server draft at the same revision, with its own dialog.
 */

const route = useRoute()
const router = useRouter()
const session = useSessionStore()

const namespace = useRouteParam('namespace')

const loading = ref(true)
const failure = ref<FailureMessage | null>(null)

const schema = ref<SchemaSnapshot | null>(null)
const form = ref<FormModel | null>(null)

/**
 * The document in hand: what the form and the raw tab both write into.
 *
 * Shallow refs, because every write replaces the document whole (`withField`,
 * `parseRaw`, `clone`) and nothing mutates it in place. A deep ref would wrap a
 * table of thousands of rows in reactive proxies and make every diff and every
 * validation walk them (design/17, D7).
 */
const document = shallowRef<unknown>({})
/** What the server last gave us. The baseline the unsaved changes are against. */
const baseline = shallowRef<unknown>({})

const revision = ref(0)
const baseVersion = ref(0)
const updatedBy = ref('')
/** The saver's display name (§2.4); falls back to the id for a row older than it. */
const updatedByName = ref('')
const updatedAt = ref('')

type EditorTab = 'form' | 'raw' | 'versions'
const tab = ref<EditorTab>(initialTab())
const rawText = ref('')
/** Non-null while the raw text is not a document: the reason, in a sentence. */
const rawProblem = ref<string | null>(null)
const showChanges = ref(false)

/** Versions tab: the two refs being compared, in selection order. */
const from = ref<string | null>(initialParam('from'))
const to = ref<string | null>(initialParam('to'))
const diff = ref<VersionDiff | null>(null)
const diffFailure = ref<FailureMessage | null>(null)
const diffLoading = ref(false)
/** Bumped after a version is created so the history list reloads. */
const versionsRefresh = ref(0)

const createOpen = ref(false)
const versionToast = ref<string | null>(null)

/** The local validator's opinion, which is a hint. Config's is the authority, and it is below. */
const localIssues = ref<ValidationIssue[]>([])
/** What Config's validator said on the last save attempt. It wins over the local check's. */
const serverIssues = ref<ValidationIssue[] | null>(null)
/**
 * What Config said Create version would refuse, from the last save or the last refused
 * version: repeated keys and references that match no row. It describes the document
 * it was given, so an edit clears it until the next save rechecks.
 */
const serverTableProblems = ref<ValidationIssue[]>([])
const schemaUnavailable = ref<string | null>(null)

const saving = ref(false)
const savedAt = ref<string | null>(null)
const saveFailure = ref<FailureMessage | null>(null)
/**
 * The merge editor's state, non-null while a save is refused for real conflicts. The
 * change set that was refused is kept beside it so a resolution resends the same
 * elements with the store's current value as their `was` (§2.5).
 */
const merge = ref<ConflictDetails | null>(null)
const mergeChangeSet = ref<DraftChange[] | null>(null)
/** "Merged with 2 saves by Ben Okafor and Ana Ruiz", shown after a save that merged. */
const mergedNotice = ref<string | null>(null)

const canEdit = computed(
  () => session.status === 'authenticated' && hasRoleAtLeast(session.roles, 'live_ops'),
)
const isAdmin = computed(
  () => session.status === 'authenticated' && hasRoleAtLeast(session.roles, 'admin'),
)

/** To the schema page. Unsaved edits here would be lost by the navigation, so it asks first. */
function openSchema(): void {
  if (dirty.value && !window.confirm('You have unsaved changes. Leave without saving them?')) {
    return
  }
  void router.push({ name: 'config-namespace-schema', params: { name: namespace.value } })
}

const issues = computed(() => serverIssues.value ?? localIssues.value)

/**
 * Everything Create version would refuse that the schema alone does not: repeated
 * keys, checked live here, and Config's word on the last saved or refused document,
 * which also covers references (they need the other namespace's rows).
 */
const versionProblems = computed<ValidationIssue[]>(() => {
  const all = [...keyIssues(schema.value?.schema, document.value), ...serverTableProblems.value]
  const seen = new Set<string>()
  return all.filter((issue) => {
    const id = `${issue.pointer}\u0000${issue.message}`
    if (seen.has(id)) return false
    seen.add(id)
    return true
  })
})
const changes = computed<DocumentChange[]>(() => diffDocuments(baseline.value, document.value))
const dirty = computed(() => changes.value.length > 0)

const fieldPointers = computed(() =>
  (form.value?.sections ?? []).flatMap((section) =>
    section.fields.map((field) => `/${field.name}`),
  ),
)
const unclaimed = computed(() => unclaimedIssues(issues.value, fieldPointers.value))

const canSave = computed(
  () =>
    canEdit.value && !loading.value && !saving.value && dirty.value && rawProblem.value === null,
)

const TABS: { value: EditorTab; label: string }[] = [
  { value: 'form', label: 'Form' },
  { value: 'raw', label: 'JSON' },
  { value: 'versions', label: 'Versions' },
]

const comparing = computed(() => from.value !== null && to.value !== null)

function initialTab(): EditorTab {
  if (route.query.tab === 'versions') return 'versions'
  if (route.query.tab === 'raw') return 'raw'
  return 'form'
}

function initialParam(name: 'from' | 'to'): string | null {
  const value = route.query[name]
  return typeof value === 'string' && value !== '' ? value : null
}

/**
 * Revalidates the document in hand.
 *
 * Both validators run against the SAME document, which is what keeps a locally
 * valid form and a stored document the same thing. A schema the local validator
 * cannot use is reported as unavailable rather than as valid: an editor that
 * says "no
 * problems" because it never managed to check is worse than one that admits it
 * does not know.
 */
function revalidate(): void {
  serverIssues.value = null
  if (schema.value === null) return

  const result = validateLocally(schema.value.schema, document.value, cacheKey())
  if (result.kind === 'valid') {
    localIssues.value = []
    schemaUnavailable.value = null
    return
  }
  if (result.kind === 'invalid') {
    localIssues.value = result.errors
    schemaUnavailable.value = null
    return
  }
  localIssues.value = []
  schemaUnavailable.value = result.reason
}

function cacheKey(): string {
  return `${namespace.value}@${schema.value?.schemaVersion ?? 0}`
}

/**
 * How long the last local validation took, and the timer of one that is waiting.
 *
 * A document of a few thousand table rows takes cfworker long enough that
 * validating on every keystroke makes typing lag (design/17, D7). Once a run has
 * taken longer than a frame, edits are validated 250 ms after the last one
 * instead. Small documents keep validating on every edit. Config validates again
 * on save either way, and its verdict is the one that counts.
 */
const SLOW_VALIDATION_MS = 16
const VALIDATION_DELAY_MS = 250
let lastValidationMs = 0
let validationTimer: ReturnType<typeof setTimeout> | null = null

function timedRevalidate(): void {
  if (validationTimer !== null) {
    clearTimeout(validationTimer)
    validationTimer = null
  }
  const started = performance.now()
  revalidate()
  lastValidationMs = performance.now() - started
}

onBeforeUnmount(() => {
  if (validationTimer !== null) clearTimeout(validationTimer)
})

function adopt(document_: unknown): void {
  document.value = document_
  serverTableProblems.value = []
  if (lastValidationMs <= SLOW_VALIDATION_MS) {
    timedRevalidate()
    return
  }
  // The server's verdict described the previous document, so it goes now, not
  // when the delayed local run lands.
  serverIssues.value = null
  if (validationTimer !== null) clearTimeout(validationTimer)
  validationTimer = setTimeout(timedRevalidate, VALIDATION_DELAY_MS)
}

function setField(name: string, value: unknown): void {
  if (!canEdit.value) return
  adopt(withField(document.value, name, value))
}

function onRawInput(text: string): void {
  if (!canEdit.value) return
  rawText.value = text
  const parsed = parseRaw(text)
  if (parsed.kind === 'document') {
    // Live, so the unsaved-changes list and the save button tell the truth about
    // what is in the text editor rather than about what it last parsed to.
    rawProblem.value = null
    adopt(parsed.document)
    return
  }
  rawProblem.value = parsed.message
}

function toRaw(): void {
  // Always re-serialised from the document. The form is the authority while you
  // are in the form, so the raw view shows the document as it stands, with the
  // indentation a document would be stored with.
  rawText.value = serialise(document.value)
  rawProblem.value = null
  tab.value = 'raw'
}

function toForm(): void {
  if (rawProblem.value !== null) return
  tab.value = 'form'
}

/** The segment's `update:modelValue` carries `string | number | undefined`. */
function onTabChange(value: string | number | undefined): void {
  if (value === 'raw') toRaw()
  else if (value === 'form') toForm()
  else if (value === 'versions') tab.value = 'versions'
}

function revert(): void {
  if (!canEdit.value) return
  adopt(clone(baseline.value))
}

async function load(): Promise<void> {
  loading.value = true
  failure.value = null
  try {
    // In parallel: the editor needs both, and neither depends on the other. The
    // envelope is a third read that is allowed to fail on its own (a project
    // that has authored no presentation metadata has no such namespace at all),
    // so it is not in this Promise.all.
    const [schemaSnapshot, draft] = await Promise.all([
      getSchema(namespace.value),
      getDraft(namespace.value),
    ])
    const envelope = await loadEnvelope(namespace.value)

    schema.value = schemaSnapshot
    form.value = buildForm(schemaSnapshot.schema, envelope)

    baseline.value = clone(draft.document)
    document.value = clone(draft.document)
    revision.value = draft.revision
    baseVersion.value = draft.baseVersion
    updatedBy.value = draft.updatedBy
    updatedByName.value = draft.updatedByName
    updatedAt.value = draft.updatedAt

    rawProblem.value = null
    if (tab.value === 'raw') rawText.value = serialise(document.value)
    savedAt.value = null
    saveFailure.value = null
    serverTableProblems.value = []
    versionToast.value = null
    mergedNotice.value = null
    merge.value = null
    mergeChangeSet.value = null
    timedRevalidate()
  } catch (error) {
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
}

async function save(): Promise<void> {
  if (saving.value || !canEdit.value) return
  if (validationTimer !== null) {
    // Config is about to answer for this document; a late local run would
    // clear its verdict.
    clearTimeout(validationTimer)
    validationTimer = null
  }
  saving.value = true
  saveFailure.value = null

  try {
    // Config's validator first, because it is the authority and because a
    // document that fails it would be stored as a draft that cannot become a
    // version (CFG-B4). The local validator already warned; this decides.
    const verdict = await validateDocument(namespace.value, document.value)
    serverTableProblems.value = verdict.warnings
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

/**
 * One PATCH, with the three answers a change-set save can have (§2.1, §2.2).
 *
 * 200: the draft is adopted as it came back, which includes whatever colleagues
 * saved — and if there were any, `mergedNotice` says who and what, so nobody's
 * view goes stale without their knowing. 409 conflicts: only the elements that
 * really collided are left for the merge editor, and the resent set is the one we
 * sent, rebased. 409 stale_revision: the editor claims a revision the server has
 * not reached, which is a reload rather than a merge.
 */
async function sendChanges(changesToSend: DraftChange[], baseRevision: number): Promise<void> {
  if (changesToSend.length === 0) {
    baseline.value = clone(document.value)
    return
  }
  try {
    const saved = await patchDraft(namespace.value, baseRevision, changesToSend)
    adoptServerDraft(saved.draft)
    mergedNotice.value = mergedMessage(saved.saves)
  } catch (error) {
    const details = conflictsFrom(error)
    if (details !== null) {
      merge.value = details
      mergeChangeSet.value = changesToSend
      return
    }
    if (isStaleRevision(error)) {
      await refreshDraft()
    }
    throw error
  }
}

/** Take the server's draft as both what is on screen and what it is measured against. */
function adoptServerDraft(next: DraftSnapshot): void {
  baseline.value = clone(next.document)
  document.value = clone(next.document)
  revision.value = next.revision
  baseVersion.value = next.baseVersion
  updatedBy.value = next.updatedBy
  updatedByName.value = next.updatedByName
  updatedAt.value = next.updatedAt
  savedAt.value = next.updatedAt
  rawProblem.value = null
  serverIssues.value = null
  merge.value = null
  mergeChangeSet.value = null
  if (tab.value === 'raw') rawText.value = serialise(document.value)
  timedRevalidate()
}

/** "Merged with 2 saves by Ben Okafor and Ana Ruiz", or null when nothing merged. */
function mergedMessage(saves: SaveSummary[]): string | null {
  if (saves.length === 0) return null
  const names = [...new Set(saves.map((save) => (save.actor === '' ? 'someone else' : save.actor)))]
  const who =
    names.length === 1
      ? names[0]
      : `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}`
  const count = `${saves.length} save${saves.length === 1 ? '' : 's'}`
  return `Merged with ${count} by ${who}`
}

/** What this editor wants at each conflicted element: the merge editor's starting result. */
const mergeMine = computed<Record<number, unknown>>(() => {
  const mine: Record<number, unknown> = {}
  for (const conflict of merge.value?.conflicts ?? []) {
    mine[conflict.change] = valueAtPath(document.value, conflict.path)
  }
  return mine
})

/** The refused save's changes that did NOT collide: they go in untouched. */
const mergeOthers = computed(() => {
  const refused = mergeChangeSet.value?.length ?? 0
  return Math.max(0, refused - (merge.value?.conflicts.length ?? 0))
})

/**
 * Resend the change set with every conflict resolved (§2.5).
 *
 * Each resolved change takes the store's current value as its `was`, so it holds;
 * the changes that never conflicted are resent unchanged. If someone saves again
 * meanwhile, the answer is another 409 and the dialog comes back with only the new
 * conflicts — it does not ask about the ones just settled.
 */
async function onMergeSubmit(results: Map<number, unknown>): Promise<void> {
  const details = merge.value
  const refused = mergeChangeSet.value
  if (details === null || refused === null) return

  const resolved = resolveChangeSet(refused, details.conflicts, results)
  const base = revision.value
  saving.value = true
  saveFailure.value = null
  try {
    await sendChanges(resolved, base)
  } catch (error) {
    merge.value = null
    mergeChangeSet.value = null
    saveFailure.value = describeFailure(error)
  } finally {
    saving.value = false
  }
}

/** Give up this editor's changes and take the draft as the refused save left it. */
async function onMergeDiscard(): Promise<void> {
  merge.value = null
  mergeChangeSet.value = null
  await refreshDraft()
}

/** The create-version button: local edits have to be saved before versioning. */
async function openCreate(): Promise<void> {
  if (!canEdit.value) return
  if (dirty.value) {
    if (!window.confirm('Save your draft before creating a version?')) return
    await save()
    if (dirty.value) return
  }
  versionToast.value = null
  createOpen.value = true
}

/** Adopt the draft the server now holds, usually right after a version was cut. */
async function refreshDraft(): Promise<void> {
  try {
    const fresh = await getDraft(namespace.value)
    baseline.value = clone(fresh.document)
    document.value = clone(fresh.document)
    revision.value = fresh.revision
    baseVersion.value = fresh.baseVersion
    updatedBy.value = fresh.updatedBy
    updatedByName.value = fresh.updatedByName
    updatedAt.value = fresh.updatedAt
    serverIssues.value = null
    saveFailure.value = null
    merge.value = null
    mergeChangeSet.value = null
    if (tab.value === 'raw') rawText.value = serialise(document.value)
    timedRevalidate()
  } catch (error) {
    saveFailure.value = describeFailure(error)
  }
}

async function onVersionCreated(version: number): Promise<void> {
  createOpen.value = false
  versionToast.value = `Version ${version} created`
  versionsRefresh.value += 1
  await refreshDraft()
}

/** Config refused the version and located why: list it on the page, not only in the dialog. */
function onVersionRefused(problems: ValidationIssue[]): void {
  serverTableProblems.value = problems
}

async function onReloadDraftFromCreate(): Promise<void> {
  createOpen.value = false
  await load()
}

/**
 * A row click in the history moves a two-ref selection.
 *
 * The pair is at most two, in insertion order, and clicking an already-selected
 * ref removes it. Selecting a third keeps the two most recent, which is what a
 * reader expects from "compare these": the newest click is the `to` side.
 */
function onSelectVersion(reference: string): void {
  const chosen = [from.value, to.value].filter((value): value is string => value !== null)
  const existing = chosen.indexOf(reference)
  if (existing >= 0) chosen.splice(existing, 1)
  else chosen.push(reference)
  const trimmed = chosen.slice(-2)
  from.value = trimmed[0] ?? null
  to.value = trimmed[1] ?? null
}

async function fetchDiff(): Promise<void> {
  if (tab.value !== 'versions' || namespace.value === '' || !comparing.value) {
    diff.value = null
    diffFailure.value = null
    return
  }
  diffLoading.value = true
  diffFailure.value = null
  try {
    diff.value = await getDiff(namespace.value, from.value ?? '', to.value ?? '')
  } catch (error) {
    diffFailure.value = describeFailure(error)
    diff.value = null
  } finally {
    diffLoading.value = false
  }
}

watch([tab, from, to, namespace], fetchDiff, { immediate: true })

/**
 * The tab and the compared refs are URL state, so a version diff is something a
 * colleague can be sent. `form` is the default and carries no parameter.
 */
watch([tab, from, to], () => {
  const next: Record<string, string> = {}
  if (tab.value !== 'form') next.tab = tab.value
  if (tab.value === 'versions' && from.value !== null) next.from = from.value
  if (tab.value === 'versions' && to.value !== null) next.to = to.value

  const current = route.query
  const same =
    (current.tab ?? undefined) === (next.tab ?? undefined) &&
    (current.from ?? undefined) === (next.from ?? undefined) &&
    (current.to ?? undefined) === (next.to ?? undefined)
  if (same) return
  void router.replace({ query: { ...route.query, ...next } })
})

onMounted(load)
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <!-- The way back is the breadcrumb, so there is no back arrow here. -->
        <IonMenuButton slot="start" />
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page">
        <PageHeader :title="form?.title ?? namespace">
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <!-- Every role can read the schema; only an admin can change it, so the
                 label says which this session will get. -->
            <IonButton fill="outline" data-testid="open-schema" @click="openSchema">
              {{ isAdmin ? 'Edit schema' : 'View schema' }}
            </IonButton>
            <RoleGate role="live_ops">
              <IonButton data-testid="save-draft" :disabled="!canSave" @click="save">
                <IonSpinner v-if="saving" name="dots" />
                <span v-else>Save draft</span>
              </IonButton>
              <IonButton fill="clear" color="medium" :disabled="!dirty || saving" @click="revert">
                Discard my changes
              </IonButton>
              <IonButton
                data-testid="create-version"
                :disabled="loading || failure !== null || saving"
                @click="openCreate"
              >
                Create version
              </IonButton>
            </RoleGate>
          </template>
        </PageHeader>

        <div v-if="loading" class="editor__busy">
          <IonSpinner name="dots" />
          <p>Loading {{ namespace }}...</p>
        </div>

        <ErrorPanel
          v-else-if="failure !== null"
          :message="failure.summary"
          :detail="failure.detail"
          :request-id="failure.reference"
          retry-label="Try again"
          @retry="load"
        />

        <template v-else>
          <!-- A normal tab bar under the title. The tabs switch what the page
               shows; the document in hand is shared between them. -->
          <div class="editor__tabs" role="tablist" aria-label="Editor view">
            <button
              v-for="candidate in TABS"
              :key="candidate.value"
              type="button"
              role="tab"
              class="editor__tab"
              :class="{ 'editor__tab--active': tab === candidate.value }"
              :aria-selected="tab === candidate.value"
              :data-testid="`tab-${candidate.value}`"
              @click="onTabChange(candidate.value)"
            >
              {{ candidate.label }}
            </button>
          </div>

          <Toolbar class="editor__status">
            <!-- Neutral when clean; when there is something to save, a prominent
                 counter (P6), in the accent colour because amber means Degraded. -->
            <span
              class="editor__chip"
              :class="{ 'editor__chip--pending': dirty }"
              data-testid="status-unsaved"
            >
              {{
                dirty
                  ? `${changes.length} pending ${changes.length === 1 ? 'change' : 'changes'}`
                  : 'No unsaved changes'
              }}
            </span>
            <span class="editor__chip" data-testid="status-revision">draft rev {{ revision }}</span>
            <span v-if="baseVersion > 0" class="editor__chip" data-testid="status-base">
              based on v{{ baseVersion }}
            </span>
            <span v-if="schema" class="editor__chip">schema v{{ schema.schemaVersion }}</span>
            <CopyableId :value="namespace" label="namespace" />
            <span v-if="updatedBy !== ''" class="editor__chip" data-testid="status-saved-by">
              saved by {{ updatedByName !== '' ? updatedByName : updatedBy }} at {{ updatedAt }}
            </span>
          </Toolbar>

          <p
            v-if="versionToast !== null"
            class="editor__success"
            role="status"
            data-testid="editor-toast"
          >
            {{ versionToast }}
          </p>

          <!-- A save that merged colleagues' work says so: nobody's view should go
               stale without their knowing (design/18 §2.5). -->
          <p
            v-if="mergedNotice !== null"
            class="editor__success"
            role="status"
            data-testid="editor-merged"
          >
            {{ mergedNotice }}
          </p>

          <p v-if="form?.fromEnvelope === false" class="editor__note">
            No presentation metadata for this namespace, so the form follows the schema's own
            property order and titles. Nothing is missing: a namespace without an envelope still
            edits fully.
          </p>
          <p v-else-if="form?.fromEnvelope === true" class="editor__note">
            An entry in the <code>ui.presentation</code> namespace is applied here. Whatever it does
            not name keeps the schema's own order and title.
          </p>

          <!-- Saved, but not yet a version: repeated keys and references that match
               no row (design/17 CFG-F2, CFG-F3). Shown on every tab, because it is
               why Create version will refuse. -->
          <Panel
            v-if="versionProblems.length > 0 && tab !== 'versions'"
            title="Fix these before creating a version"
            class="editor__section"
            data-testid="table-warnings"
          >
            <p
              v-for="issue in versionProblems"
              :key="issue.pointer + issue.message"
              class="editor__message editor__message--warn"
            >
              <code>{{ issue.pointer === '' ? '(document)' : issue.pointer }}</code>
              {{ issue.message }}
            </p>
          </Panel>

          <!-- The raw tab. A text that does not parse keeps the document at its
               last parseable state and says so, rather than emptying it. -->
          <template v-if="tab === 'raw'">
            <ErrorPanel v-if="rawProblem !== null" :message="rawProblem" class="editor__block" />
            <!-- The form tab places each issue on its field; here there are no fields,
                 so every outcome of a save is listed, or a save from this tab is silent. -->
            <Panel
              v-if="issues.length > 0"
              title="Problems to fix before saving"
              class="editor__section"
              data-testid="raw-issues"
            >
              <p
                v-for="issue in issues"
                :key="issue.pointer + issue.message"
                class="editor__message editor__message--danger"
              >
                <code>{{ issue.pointer === '' ? '(document)' : issue.pointer }}</code>
                {{ issue.message }}
              </p>
            </Panel>
            <ErrorPanel
              v-if="saveFailure !== null"
              :message="saveFailure.summary"
              :detail="saveFailure.detail"
              :request-id="saveFailure.reference"
              class="editor__block"
            />
            <p v-if="savedAt !== null" class="editor__success">Saved at {{ savedAt }}.</p>
            <RawJsonEditor
              :model-value="rawText"
              :readonly="!canEdit"
              :aria-label="`${namespace} document as JSON`"
              @update:model-value="onRawInput"
            />
          </template>

          <!-- The history tab. Readable by viewers; the diff is fetched from
               Config, and a row plus Draft is a valid pair. -->
          <template v-else-if="tab === 'versions'">
            <VersionsTab
              :key="`${namespace}:${versionsRefresh}`"
              :namespace="namespace"
              :from="from"
              :to="to"
              @select="onSelectVersion"
            />

            <Panel v-if="comparing" title="Differences" class="editor__diff">
              <p v-if="diffLoading" class="editor__hint">Loading the diff...</p>
              <ErrorPanel
                v-else-if="diffFailure !== null"
                :message="diffFailure.summary"
                :detail="diffFailure.detail"
                :request-id="diffFailure.reference"
              />
              <DiffView
                v-else-if="diff !== null"
                :changes="diff.changes"
                :from-ref="diff.from.ref"
                :to-ref="diff.to.ref"
                :from-document="diff.from.document"
                :to-document="diff.to.document"
              />
            </Panel>
            <p v-else class="editor__hint">
              Select two rows above, or a row and Draft, to see their differences.
            </p>
          </template>

          <template v-else>
            <EmptyState
              v-if="form !== null && form.sections.length === 0"
              title="This schema has no properties"
              detail="The document is edited as JSON."
            />
            <Panel
              v-for="(section, index) in form?.sections ?? []"
              :key="index"
              :title="section.label ?? undefined"
              class="editor__section"
            >
              <div class="editor__grid">
                <SchemaField
                  v-for="field in section.fields"
                  :key="field.name"
                  :field="field"
                  :pointer="`/${field.name}`"
                  :value="fieldOf(document, field.name)"
                  :issues="issues"
                  :tables="form?.tables ?? {}"
                  :namespace="namespace"
                  :changes="changes"
                  :disabled="saving || !canEdit"
                  compare
                  :baseline="fieldOf(baseline, field.name)"
                  @update:value="(value) => setField(field.name, value)"
                />
              </div>
            </Panel>

            <!-- Issues no field could show: a key the schema does not define, or
                 a complaint about the document as a whole. -->
            <Panel
              v-if="unclaimed.length > 0"
              title="Problems with the document as a whole"
              class="editor__section"
            >
              <p
                v-for="issue in unclaimed"
                :key="issue.pointer + issue.message"
                class="editor__message editor__message--danger"
              >
                <code>{{ issue.pointer === '' ? '(document)' : issue.pointer }}</code>
                {{ issue.message }}
              </p>
            </Panel>

            <p v-if="schemaUnavailable !== null" class="editor__note">
              This document was not checked locally ({{ schemaUnavailable }}), so the only
              validation is Config's, on save.
            </p>

            <ErrorPanel
              v-if="saveFailure !== null"
              :message="saveFailure.summary"
              :detail="saveFailure.detail"
              :request-id="saveFailure.reference"
              class="editor__block"
            />

            <p v-if="savedAt !== null" class="editor__success">Saved at {{ savedAt }}.</p>

            <!-- The local diff: what this editor is holding that the draft is not.
                 It is the same list the conflict dialog shows, because it is the
                 same question ("what am I about to save, or lose"). -->
            <Panel class="editor__changes">
              <button
                type="button"
                class="editor__changes-toggle"
                @click="showChanges = !showChanges"
              >
                <span v-if="dirty">
                  {{ changes.length }} pending {{ changes.length === 1 ? 'change' : 'changes' }}
                </span>
                <span v-else>No unsaved changes</span>
              </button>
              <ul v-if="showChanges && dirty" class="editor__change-list">
                <li v-for="change in changes" :key="`${change.kind}:${change.pointer}`">
                  <CopyableId :value="formatPointer(change.pointer)" label="pointer" />
                  <span class="editor__change-kind">{{ change.kind }}</span>
                </li>
              </ul>
            </Panel>

            <p v-if="rawProblem !== null" class="editor__hint">
              Saving is unavailable while the JSON does not parse: the text on screen is not a
              document yet.
            </p>
            <p v-else-if="!dirty" class="editor__hint">
              Save becomes available once something changes.
            </p>
          </template>
        </template>
      </div>
    </IonContent>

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
      :namespace="namespace"
      :revision="revision"
      :local-changes="changes"
      @created="onVersionCreated"
      @refused="onVersionRefused"
      @dismiss="createOpen = false"
      @reload-draft="onReloadDraftFromCreate"
    />
  </IonPage>
</template>

<style scoped>
.editor__busy {
  align-items: center;
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
  padding-top: var(--ds-space-6);
}

.editor__status {
  margin-bottom: var(--ds-space-4);
}

.editor__chip {
  align-items: center;
  background: var(--ds-neutral-soft);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text-muted);
  display: inline-flex;
  font-size: var(--ds-font-size-xs);
  padding: var(--ds-space-1) var(--ds-space-2);
}

.editor__chip--pending {
  background: var(--ds-gradient-brand);
  color: var(--ds-accent-contrast);
  font-family: var(--ds-font-heading);
  font-size: var(--ds-font-size-sm);
  font-weight: 800;
  padding: var(--ds-space-1) var(--ds-space-3);
}

.editor__tabs {
  border-bottom: 1px solid var(--ds-border);
  display: flex;
  gap: var(--ds-space-1);
  margin-bottom: var(--ds-space-4);
}

.editor__tab {
  background: none;
  border: 0;
  border-bottom: 3px solid transparent;
  color: var(--ds-text-muted);
  cursor: pointer;
  font-family: var(--ds-font-heading);
  font-size: var(--ds-font-size-md);
  font-weight: 700;
  margin-bottom: -1px;
  padding: var(--ds-space-2) var(--ds-space-4);
}

.editor__tab:hover {
  color: var(--ds-text);
}

.editor__tab:focus-visible {
  border-radius: var(--ds-radius-sm);
  box-shadow: var(--ds-focus-ring);
  outline: none;
}

.editor__tab--active {
  border-bottom-color: var(--ds-accent);
  color: var(--ds-accent);
}

.editor__grid {
  display: grid;
  gap: var(--ds-space-5) var(--ds-space-5);
  grid-template-columns: minmax(0, 1fr);
}

@media (min-width: 1100px) {
  .editor__grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

.editor__block {
  margin-top: var(--ds-space-4);
}

.editor__note,
.editor__hint {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.editor__section,
.editor__diff {
  margin-top: var(--ds-space-5);
}

.editor__message {
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-1) 0;
}

.editor__message--danger {
  color: var(--ds-danger);
}

.editor__message--warn {
  color: var(--ds-warn);
}

.editor__success {
  color: var(--ds-ok);
  font-size: var(--ds-font-size-sm);
}

.editor__changes {
  margin-top: var(--ds-space-5);
}

.editor__changes-toggle {
  background: none;
  border: 0;
  color: var(--ds-text);
  cursor: pointer;
  font-family: inherit;
  font-size: var(--ds-font-size-sm);
  padding: 0;
}

.editor__change-list {
  list-style: none;
  margin: var(--ds-space-2) 0 0;
  padding: 0;
}

.editor__change-list li {
  align-items: center;
  border-top: 1px solid var(--ds-border);
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  padding: var(--ds-space-2) 0;
}

.editor__change-kind {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
}
</style>
