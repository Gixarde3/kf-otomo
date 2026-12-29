<script setup lang="ts">
import { useRouteParam } from '@/composables/useRouteParam'
import {
  IonBackButton,
  IonButton,
  IonButtons,
  IonContent,
  IonHeader,
  IonMenuButton,
  IonPage,
  IonSpinner,
  IonToolbar,
} from '@ionic/vue'
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { onBeforeRouteLeave, RouterLink } from 'vue-router'

import {
  conflictsFrom,
  createSchemaProposal,
  getSchema,
  isStaleSchema,
  listNamespaces,
  listProposals,
  patchSchema,
  schemaRefusalFrom,
  type ConflictDetails,
  type SchemaFinding,
  type SchemaRefusal,
  type SchemaSnapshot,
} from '@/api/config'
import { ApiError } from '@/api/errors'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { hasRoleAtLeast } from '@/auth/roles'
import { Breadcrumbs, FormField, PageHeader, TextArea } from '@/components/ui'
import RoleGate from '@/components/RoleGate.vue'
import MergeConflictDialog from '@/config/MergeConflictDialog.vue'
import RawJsonEditor from '@/config/RawJsonEditor.vue'
import VisualSchemaEditor from '@/config/VisualSchemaEditor.vue'
import { changeSet, resolveChangeSet, valueAtPath, type DraftChange } from '@/config/changeSet'
import { serialise } from '@/config/document'
import { proposesSchemaChange } from '@/config/proposals'
import { parseSchemaText } from '@/config/schemaDocument'
import { useProposalsStore } from '@/stores/proposals'
import { useSessionStore } from '@/stores/session'

/**
 * One namespace's schema: read-only for a viewer, saved directly by an admin, and
 * proposed by live_ops. A live_ops member edits it exactly as an admin does, but
 * "Propose change" sends the change set to Review instead of saving it, and an
 * admin approves it into the next version (design/02-config.md §5c). Config dry-runs the
 * proposal, so everything a save would refuse is refused here the same way, with
 * one exception: breaking existing data is recorded for the admin to accept.
 *
 * Saving writes an immutable new `schema_version` (CFG-B2), so the page treats
 * the loaded snapshot as fixed and sends what changed, not the document
 * (design/18 §2.6): a change set against the version this page loaded. Two admins
 * editing different keywords therefore both land, as consecutive versions; only
 * an element someone else changed since this page loaded is a conflict, and those
 * go to the merge editor.
 *
 * The editor's own text is the document. A syntax error is shown with its line
 * and Save does nothing; a schema Config refuses (400) keeps its message under
 * the editor and keeps the text, because the fix is in the text.
 *
 * The visual editor beside the JSON reads that same text and writes it back:
 * each visual edit is serialised into the text, and each keystroke in the JSON
 * that still parses redraws the visual side. There is no second model to drift.
 * While the text does not parse, the visual side shows the last version that
 * did and is locked, because an edit there would overwrite the typing.
 */

const session = useSessionStore()
const proposalsStore = useProposalsStore()

const namespace = useRouteParam('name')

const loading = ref(true)
const failure = ref<FailureMessage | null>(null)

const schema = ref<SchemaSnapshot | null>(null)
const text = ref('')
/** What the server last gave us: the baseline unsaved changes are against. */
const baseline = ref('')

const editing = ref(false)
const saving = ref(false)
const parseError = ref<{ message: string; line: number | null } | null>(null)
const serverError = ref<string | null>(null)
const toast = ref<string | null>(null)
/** The merge editor's state, non-null while a schema save is refused for real conflicts. */
const merge = ref<ConflictDetails | null>(null)
/** The change set that was refused, resent with each resolution's result. */
const mergeChangeSet = ref<DraftChange[] | null>(null)
/** "Merged with 1 save by Ana Ruiz", when a save took a colleague's work with it. */
const mergedNotice = ref<string | null>(null)
/**
 * A save Config refused with located findings: broken keys or references (fix the
 * schema), or data the schema would make invalid (fix the data, or save anyway).
 */
const refusal = ref<SchemaRefusal | null>(null)
/** The refused breaking save, resent as is when the admin accepts the breakage. */
const pendingBreaking = ref<{ changes: DraftChange[]; base: number } | null>(null)
/** What the last save warned about without refusing. */
const warnings = ref<SchemaFinding[]>([])

function clearRefusal(): void {
  refusal.value = null
  pendingBreaking.value = null
}

function findingText(finding: SchemaFinding): string {
  const at = finding.pointer === '' ? '/' : finding.pointer
  return `${finding.source} ${at}: ${finding.message}`
}

/** The text as a schema, or why it is not one yet. */
const live = computed(() => parseSchemaText(text.value))
/** The last text that parsed: what the visual editor draws while the JSON is mid-edit. */
const lastParsed = ref<unknown>(null)
watch(
  live,
  (outcome) => {
    if (outcome.kind === 'document') lastParsed.value = outcome.document
  },
  { immediate: true },
)
const liveError = computed(() => (live.value.kind === 'error' ? live.value : null))

/** Namespace names for a column's reference, best effort: an empty list just means typing it. */
const namespaceNames = ref<string[]>([])

async function loadNamespaceNames(): Promise<void> {
  try {
    const names = (await listNamespaces()).map((entry) => entry.name)
    namespaceNames.value = names.filter((name) => name !== namespace.value)
  } catch {
    namespaceNames.value = []
  }
}

function onVisualUpdate(next: unknown): void {
  if (!editing.value || liveError.value !== null) return
  onInput(serialise(next))
}

const isAdmin = computed(
  () => session.status === 'authenticated' && hasRoleAtLeast(session.roles, 'admin'),
)
/** live_ops but not admin: edits become proposals. */
const proposes = computed(
  () => session.status === 'authenticated' && proposesSchemaChange(session.roles),
)
const canEdit = computed(() => isAdmin.value || proposes.value)
const dirty = computed(() => text.value !== baseline.value)
const nextVersion = computed(() => (schema.value?.schemaVersion ?? 0) + 1)

/** What the proposer tells the reviewer the change is for. */
const proposalMessage = ref('')
/** Schema proposals for this namespace waiting for an admin, best effort. */
const pendingProposals = ref(0)

async function loadPendingProposals(): Promise<void> {
  try {
    const page = await listProposals({
      kind: 'schema',
      namespace: namespace.value,
      status: 'pending',
      limit: 50,
    })
    pendingProposals.value = page.proposals.length
    proposalsStore.adopt(page.pendingCount, page.approvalChannels)
  } catch {
    pendingProposals.value = 0
  }
}

async function load(): Promise<void> {
  loading.value = true
  failure.value = null
  try {
    const snapshot = await getSchema(namespace.value)
    schema.value = snapshot
    text.value = serialise(snapshot.schema)
    baseline.value = text.value
    editing.value = false
    parseError.value = null
    serverError.value = null
    toast.value = null
    merge.value = null
    mergeChangeSet.value = null
    mergedNotice.value = null
    clearRefusal()
    warnings.value = []
  } catch (error) {
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
}

function onInput(value: string): void {
  // An update that does not change the text is the editor echoing a re-render
  // after a save normalised the document, not a person typing. Clearing the
  // toast here would erase the sentence that says the save landed.
  if (value === text.value) return
  text.value = value
  parseError.value = null
  toast.value = null
  // The refusal was about the text that was sent; this is a different text.
  clearRefusal()
}

function beginEdit(): void {
  if (!canEdit.value) return
  serverError.value = null
  toast.value = null
  editing.value = true
}

function cancelEdit(): void {
  text.value = baseline.value
  parseError.value = null
  serverError.value = null
  proposalMessage.value = ''
  clearRefusal()
  editing.value = false
}

/**
 * A live_ops member's save: the same change set, sent to Review. The schema on
 * screen goes back to the version it was loaded at, because nothing was saved;
 * the change now lives in the proposal.
 */
async function proposeChanges(changes: DraftChange[], baseVersion: number): Promise<void> {
  const proposal = await createSchemaProposal(
    namespace.value,
    baseVersion,
    changes,
    proposalMessage.value,
  )
  text.value = baseline.value
  editing.value = false
  parseError.value = null
  serverError.value = null
  merge.value = null
  mergeChangeSet.value = null
  proposalMessage.value = ''
  const breaks = proposal.schemaSummary?.breaking.length ?? 0
  toast.value =
    `Proposal ${proposal.id} sent to Review. An admin approves it into the next schema version.` +
    (breaks > 0
      ? ` It would break ${breaks} existing value${breaks === 1 ? '' : 's'}; the admin sees which.`
      : '')
  warnings.value = proposal.schemaSummary?.warnings ?? []
  void loadPendingProposals()
}

function readDocument(): unknown | null {
  const parsed = parseSchemaText(text.value)
  if (parsed.kind === 'error') {
    parseError.value = { message: parsed.message, line: parsed.line }
    return null
  }
  parseError.value = null
  return parsed.document
}

/**
 * The write itself: a change set against the version this page loaded, which
 * Config appends as the next schema version when every change holds (§2.6).
 *
 * The outcomes are the draft save's: 200 adopts the version that came back (and
 * says what it merged with), `409 conflicts` opens the merge editor with only the
 * elements that collided, and `409 stale_schema` means the base is ahead of the
 * server, which is a reload.
 */
async function sendChanges(
  changes: DraftChange[],
  baseVersion: number,
  acceptBreaking = false,
): Promise<void> {
  clearRefusal()
  try {
    if (proposes.value) {
      await proposeChanges(changes, baseVersion)
      return
    }
    const saved = await patchSchema(namespace.value, baseVersion, changes, { acceptBreaking })
    adoptSchema(saved.schema)
    mergedNotice.value = mergedMessage(saved.saves)
    warnings.value = saved.warnings
  } catch (error) {
    const details = conflictsFrom(error, { schema: true })
    if (details !== null) {
      merge.value = details
      mergeChangeSet.value = changes
      return
    }
    if (isStaleSchema(error)) {
      await reloadSchema()
      return
    }
    // Located refusals list each place. A breaking change keeps what was sent, so
    // "Save anyway" resends exactly what the admin was warned about.
    const refused = schemaRefusalFrom(error)
    if (refused !== null) {
      refusal.value = refused
      if (refused.kind === 'breaking') pendingBreaking.value = { changes, base: baseVersion }
      else serverError.value = refused.message
      return
    }
    // A 400 names a place in the schema and is worth showing verbatim. Anything
    // else (403, 500, offline) is not about the text, so it gets the mapped
    // sentence. The text is never touched: the admin's work stays on screen.
    serverError.value =
      error instanceof ApiError && error.code === 'validation_failed'
        ? error.message
        : describeFailure(error).summary
  }
}

/** Take the version the server wrote as what is on screen and what it is measured against. */
function adoptSchema(next: SchemaSnapshot): void {
  schema.value = next
  text.value = serialise(next.schema)
  baseline.value = text.value
  editing.value = false
  parseError.value = null
  serverError.value = null
  merge.value = null
  mergeChangeSet.value = null
  toast.value = `Schema v${next.schemaVersion} saved`
}

function mergedMessage(saves: { actor: string }[]): string | null {
  if (saves.length === 0) return null
  const names = [...new Set(saves.map((save) => (save.actor === '' ? 'someone else' : save.actor)))]
  const who =
    names.length === 1
      ? names[0]
      : `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}`
  return `Merged with ${saves.length} save${saves.length === 1 ? '' : 's'} by ${who}`
}

/** Resend the refused breaking save, accepting that the listed data needs fixing. */
async function saveAnyway(): Promise<void> {
  const pending = pendingBreaking.value
  if (saving.value || pending === null) return
  saving.value = true
  try {
    await sendChanges(pending.changes, pending.base, true)
  } catch (error) {
    serverError.value = describeFailure(error).summary
  } finally {
    saving.value = false
  }
}

async function save(): Promise<void> {
  if (saving.value) return
  serverError.value = null
  warnings.value = []
  const document = readDocument()
  if (document === null || schema.value === null) return

  const changes = changeSet(schema.value.schema, document)
  if (changes.length === 0) {
    editing.value = false
    return
  }

  saving.value = true
  try {
    await sendChanges(changes, schema.value.schemaVersion)
  } catch (error) {
    serverError.value = describeFailure(error).summary
  } finally {
    saving.value = false
  }
}

/** What this admin wants at each conflicted element. */
const mergeMine = computed<Record<number, unknown>>(() => {
  const mine: Record<number, unknown> = {}
  const edited = merge.value === null ? null : safeParse(text.value)
  for (const conflict of merge.value?.conflicts ?? []) {
    mine[conflict.change] = valueAtPath(edited, conflict.path)
  }
  return mine
})

const mergeOthers = computed(() =>
  Math.max(0, (mergeChangeSet.value?.length ?? 0) - (merge.value?.conflicts.length ?? 0)),
)

function safeParse(value: string): unknown {
  try {
    return JSON.parse(value)
  } catch {
    return null
  }
}

/** Resend the change set with each conflict's result filling its element (§2.5). */
async function onMergeSubmit(results: Map<number, unknown>): Promise<void> {
  const details = merge.value
  const refused = mergeChangeSet.value
  if (details === null || refused === null || schema.value === null) return

  const resolved = resolveChangeSet(refused, details.conflicts, results)
  const base = schema.value.schemaVersion
  saving.value = true
  try {
    await sendChanges(resolved, base)
  } catch (error) {
    merge.value = null
    mergeChangeSet.value = null
    serverError.value = describeFailure(error).summary
  } finally {
    saving.value = false
  }
}

/** Give up this admin's edits and take the schema as the refused save left it. */
async function onMergeDiscard(): Promise<void> {
  merge.value = null
  mergeChangeSet.value = null
  await reloadSchema()
}

async function reloadSchema(): Promise<void> {
  try {
    const fresh = await getSchema(namespace.value)
    schema.value = fresh
    text.value = serialise(fresh.schema)
    baseline.value = text.value
    editing.value = false
    parseError.value = null
    serverError.value = null
  } catch (reloadError) {
    serverError.value = describeFailure(reloadError).summary
  }
}

/**
 * The two guards out of a page with unsaved edits: the router one for in-app
 * navigation and `beforeunload` for a tab close or reload, which the router
 * never sees.
 */
function onBeforeUnload(event: BeforeUnloadEvent): void {
  if (!dirty.value) return
  event.preventDefault()
  // Older browsers require returnValue to be set for the prompt to appear.
  event.returnValue = ''
}

onBeforeRouteLeave(() => {
  if (!dirty.value || saving.value) return true
  return window.confirm('You have unsaved schema changes. Leave without saving?')
})

onMounted(() => {
  window.addEventListener('beforeunload', onBeforeUnload)
  void load()
  void loadNamespaceNames()
  void loadPendingProposals()
})

onBeforeUnmount(() => window.removeEventListener('beforeunload', onBeforeUnload))
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <IonButtons slot="start">
          <IonMenuButton />
          <IonBackButton default-href="/config" />
        </IonButtons>
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page">
        <PageHeader :title="`${namespace} schema`">
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <RoleGate role="live_ops">
              <template v-if="!editing">
                <IonButton
                  data-testid="schema-edit"
                  :disabled="loading || failure !== null"
                  @click="beginEdit"
                >
                  Edit
                </IonButton>
              </template>
              <template v-else>
                <IonButton data-testid="schema-save" :disabled="!dirty || saving" @click="save">
                  <IonSpinner v-if="saving" name="dots" />
                  <span v-else-if="proposes">Propose change</span>
                  <span v-else>Save as version {{ nextVersion }}</span>
                </IonButton>
                <IonButton fill="clear" color="medium" :disabled="saving" @click="cancelEdit">
                  Cancel
                </IonButton>
              </template>
            </RoleGate>
          </template>
        </PageHeader>

        <div v-if="loading" class="schema__busy">
          <IonSpinner name="dots" />
          <p>Loading {{ namespace }} schema...</p>
        </div>

        <p v-else-if="failure !== null" class="schema__error" role="alert">
          {{ failure.summary }} {{ failure.detail }}
        </p>

        <template v-else>
          <p class="schema__meta">
            <span class="schema__namespace">{{ namespace }}</span>
            &middot; schema v{{ schema?.schemaVersion }}
            <span v-if="schema !== null && schema.createdBy !== ''">
              &middot; saved by
              {{ schema.createdByName !== '' ? schema.createdByName : schema.createdBy }} at
              {{ schema.createdAt }}
            </span>
          </p>

          <p v-if="pendingProposals > 0" class="schema__pending" data-testid="schema-pending">
            {{ pendingProposals }} proposed
            {{ pendingProposals === 1 ? 'change waits' : 'changes wait' }} for an admin.
            <RouterLink to="/config/proposals">Open Review</RouterLink>
          </p>

          <p v-if="editing && proposes" class="schema__hint" data-testid="schema-proposes">
            Saving a schema is an admin's. Your change goes to Review, and an admin approves it into
            the next version.
          </p>
          <FormField v-if="editing && proposes" label="What is this change for? (optional)">
            <TextArea
              v-model="proposalMessage"
              rows="2"
              maxlength="500"
              data-testid="schema-proposal-message"
            />
          </FormField>

          <!-- Every outcome of a save sits above the editors, where the Save button
               is: below a long schema it would be off screen. -->
          <p
            v-if="parseError !== null"
            class="schema__error"
            role="alert"
            data-testid="schema-parse-error"
          >
            <span v-if="parseError.line !== null">Line {{ parseError.line }}: </span>
            {{ parseError.message }}
          </p>

          <p
            v-if="serverError !== null"
            class="schema__error"
            role="alert"
            data-testid="schema-server-error"
          >
            {{ serverError }}
          </p>

          <ul
            v-if="refusal !== null && refusal.kind === 'refused'"
            class="schema__findings"
            data-testid="schema-findings"
          >
            <li v-for="(finding, index) in refusal.findings" :key="index">
              {{ findingText(finding) }}
            </li>
          </ul>

          <section
            v-if="refusal !== null && refusal.kind === 'breaking'"
            class="schema__breaking"
            role="alert"
            data-testid="schema-breaking"
          >
            <p class="schema__breaking-title">This change breaks existing data</p>
            <p>
              Under this schema, {{ refusal.findings.length }}
              {{ refusal.findings.length === 1 ? 'value' : 'values' }} that are valid now would not
              be. Fix the data first, or save anyway and fix it before the next version.
            </p>
            <ul class="schema__findings">
              <li v-for="(finding, index) in refusal.findings" :key="index">
                {{ findingText(finding) }}
              </li>
            </ul>
            <RoleGate role="admin">
              <div class="schema__actions">
                <IonButton
                  color="danger"
                  data-testid="schema-save-anyway"
                  :disabled="saving || pendingBreaking === null"
                  @click="saveAnyway"
                >
                  Save anyway
                </IonButton>
                <IonButton fill="clear" color="medium" :disabled="saving" @click="clearRefusal">
                  Keep editing
                </IonButton>
              </div>
            </RoleGate>
          </section>

          <p v-if="toast !== null" class="schema__toast" role="status" data-testid="schema-toast">
            {{ toast }}
          </p>

          <p v-if="mergedNotice !== null" class="schema__toast" role="status">
            {{ mergedNotice }}
          </p>

          <section
            v-if="warnings.length > 0"
            class="schema__warnings"
            role="status"
            data-testid="schema-warnings"
          >
            <p class="schema__breaking-title">
              {{ proposes ? 'Proposed with warnings' : 'Saved with warnings' }}
            </p>
            <ul class="schema__findings">
              <li v-for="(finding, index) in warnings" :key="index">
                {{ findingText(finding) }}
              </li>
            </ul>
          </section>

          <div class="schema__split">
            <section class="schema__pane" aria-labelledby="schema-visual-heading">
              <h2 id="schema-visual-heading" class="schema__pane-title">Fields</h2>
              <p
                v-if="editing && liveError !== null"
                class="schema__locked"
                role="status"
                data-testid="schema-visual-locked"
              >
                Fix the JSON<template v-if="liveError.line !== null">
                  on line {{ liveError.line }}</template
                >
                to keep editing here.
              </p>
              <VisualSchemaEditor
                :schema="lastParsed"
                :readonly="!editing || liveError !== null"
                :namespaces="namespaceNames"
                @update="onVisualUpdate"
              />
            </section>

            <section class="schema__pane schema__pane--json" aria-labelledby="schema-json-heading">
              <h2 id="schema-json-heading" class="schema__pane-title">JSON</h2>
              <RawJsonEditor
                :model-value="text"
                :readonly="!editing"
                :aria-label="`${namespace} schema as JSON`"
                @update:model-value="onInput"
              />
            </section>
          </div>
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
      subject="schema"
      @dismiss="merge = null"
      @submit="onMergeSubmit"
      @discard="onMergeDiscard"
    />
  </IonPage>
</template>

<style scoped>
.schema__busy {
  align-items: center;
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
  padding-top: var(--ds-space-6);
}

.schema__meta {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.schema__namespace {
  color: var(--ds-text);
  font-family: var(--ds-font-mono);
}

.schema__split {
  align-items: start;
  display: grid;
  gap: var(--ds-space-5);
  grid-template-columns: minmax(0, 1fr);
  margin-top: var(--ds-space-4);
}

/* Side by side once both halves have room: the visual editor needs about 34rem
   for a field's controls on one line, the JSON about 28rem for its nesting. */
@media (min-width: 1100px) {
  .schema__split {
    grid-template-columns: minmax(0, 1.15fr) minmax(0, 1fr);
  }

  /* The JSON stays in view while a long field list scrolls, so an edit on the
     left can be seen landing on the right. */
  .schema__pane--json {
    --raw-editor-height: calc(100vh - 16rem);
    position: sticky;
    top: var(--ds-space-4);
  }
}

.schema__pane {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
  min-width: 0;
}

.schema__pane-title {
  font-size: var(--ds-font-size-lg);
  margin: 0;
}

.schema__locked {
  background: var(--ds-warn-soft);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text);
  font-size: var(--ds-font-size-sm);
  margin: 0;
  padding: var(--ds-space-2) var(--ds-space-3);
}

.schema__error {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-sm);
}

.schema__pending,
.schema__hint {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.schema__toast {
  color: var(--ds-ok);
  font-size: var(--ds-font-size-sm);
}

.schema__findings {
  font-family: var(--ds-font-mono);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-2) 0;
  padding-left: var(--ds-space-5);
}

.schema__breaking,
.schema__warnings {
  background: var(--ds-warn-soft);
  border-radius: var(--ds-radius-sm);
  font-size: var(--ds-font-size-sm);
  margin-top: var(--ds-space-3);
  padding: var(--ds-space-3);
}

.schema__breaking-title {
  font-weight: 600;
  margin: 0 0 var(--ds-space-1);
}

.schema__block {
  margin-top: var(--ds-space-5);
}

.schema__actions {
  display: flex;
  gap: var(--ds-space-2);
}
</style>
