<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onMounted, ref } from 'vue'

import ConfirmActionDialog from '@/admin/ConfirmActionDialog.vue'
import { describeFailure, type FailureMessage } from '@/api/messages'
import {
  GATE_MESSAGE_MAX,
  GATES_MAX,
  getOpsStatus,
  getUpdateGate,
  PLATFORM_MAX,
  saveUpdateGate,
  UPDATE_CHANNELS,
  type ChannelCacheRow,
  type UpdateGateDocument,
} from '@/api/ops'
import { hasRoleAtLeast } from '@/auth/roles'
import {
  Breadcrumbs,
  DataTable,
  Dialog,
  EmptyState,
  FormField,
  PageHeader,
  Panel,
  SelectInput,
  StatusBadge,
  TextArea,
  TextInput,
  ViewState,
} from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'
import { useApplyFeedback } from '@/composables/useApplyFeedback'
import { useToast } from '@/composables/useToast'
import ApplyStatusPanel from '@/liveops/ApplyStatusPanel.vue'
import {
  allErrors,
  blankRow,
  EDIT_LOCALE,
  errorsFor,
  gateLabel,
  gatesFrom,
  hasChanges,
  newlyEnforced,
  refusalSummary,
  rowsFrom,
  type GateErrors,
  type GateRow,
  type UpdateGateForm,
} from '@/liveops/updateGateForm'
import { preapproveNextChange } from '@/shell/mutationGate'
import { useLiveConfirm } from '@/shell/liveConfirm'
import { useSessionStore } from '@/stores/session'

/**
 * The update gate: which client builds each channel still accepts, and what an old one
 * is told (02-ops-gates OG-9).
 *
 * Two halves, and the page keeps them apart. The gates are the operator's policy and are
 * editable here; the channel list beside them is what the reconciler copied from each
 * channel's release, shown so a person can see whether the minimum they are about to
 * save agrees with the release it will be enforced beside.
 *
 * The list is the document: a save replaces it, so the page edits a copy, validates every
 * row, and sends all of it. Nothing is applied until Save, and a row that would start
 * refusing players this save did not refuse before asks first — closing the door on an
 * old build is the one part of this screen a player feels immediately.
 *
 * `ViewState` decides what is shown, in its fixed order. A 403 — from the read or from
 * the save — shows its own page and nothing else: not the release ids behind it, not the
 * service's wording, and no retry, because no retry can change a role.
 *
 * There is no game noun on this page. A platform is whatever the client reports, a
 * version is three numbers, and the URL is wherever that platform's players update from.
 */

const session = useSessionStore()
const toast = useToast()

const loading = ref(true)
const failure = ref<FailureMessage | null>(null)
const saving = ref(false)
const confirmOpen = ref(false)
/** On LIVE the confirmation asks for the word, because this reaches players. */
const { isLive: onLive, word: liveWord } = useLiveConfirm()

const gateDocument = ref<UpdateGateDocument | null>(null)
const cache = ref<ChannelCacheRow[]>([])
const form = ref<UpdateGateForm>({ gates: [], reason: '' })

/** Saving is a live_ops act; reading is a viewer's. */
const canEdit = computed(
  () => session.status === 'authenticated' && hasRoleAtLeast(session.roles, 'live_ops'),
)

const errors = computed(() => allErrors(form.value.gates))
const valid = computed(() => errors.value.size === 0 && form.value.gates.length <= GATES_MAX)
const dirty = computed(
  () => gateDocument.value !== null && hasChanges(form.value, gateDocument.value),
)
const refusal = computed(() => refusalSummary(errors.value, form.value))
const enforced = computed(() => form.value.gates.filter((row) => row.enforce))
const blocking = computed(() =>
  gateDocument.value === null ? [] : newlyEnforced(form.value, gateDocument.value),
)

const columns: DataTableColumn[] = [
  { key: 'channel', label: 'Channel', width: '6rem' },
  { key: 'platform', label: 'Platform', mono: true },
  { key: 'minVersion', label: 'Minimum version', mono: true },
  { key: 'enforce', label: 'Enforcement' },
  { key: 'storeUrl', label: 'Where players update' },
  { key: 'actions', label: '', align: 'end', width: '9rem' },
]

function rowKey(row: GateRow): string {
  return `${row.channel}/${row.platform}`
}

/** Where a row sits in the list, for the dialog and for removing it. */
function indexOf(row: GateRow): number {
  return form.value.gates.indexOf(row)
}

/* The add and edit dialog. */

const dialogOpen = ref(false)
/** The index being edited, or null for a new gate. */
const editing = ref<number | null>(null)
const draft = ref<GateRow>(blankRow())
const attempted = ref(false)

/** The list as it would be with this draft applied, for the duplicate check. */
const draftList = computed<GateRow[]>(() => {
  const next = [...form.value.gates]
  if (editing.value === null) next.push(draft.value)
  else next[editing.value] = draft.value
  return next
})

const draftIndex = computed(() =>
  editing.value === null ? form.value.gates.length : editing.value,
)
const draftErrors = computed<GateErrors>(() =>
  errorsFor(draft.value, draftList.value, draftIndex.value),
)
const draftValid = computed(() =>
  Object.values(draftErrors.value).every((problem) => problem === null || problem === undefined),
)

/**
 * `SelectInput` models strings, so the switch is proxied: the gate wants a boolean, and a
 * template that coerced it back would be the place it was last got wrong.
 */
const enforceChoice = computed<'yes' | 'no'>({
  get: () => (draft.value.enforce ? 'yes' : 'no'),
  set: (choice) => {
    draft.value = { ...draft.value, enforce: choice === 'yes' }
  },
})

/** An error is shown once the dialog has been submitted, not while someone is typing. */
function shown(problem: string | null | undefined): string | null {
  return attempted.value ? (problem ?? null) : null
}

function openNew(): void {
  editing.value = null
  draft.value = blankRow()
  attempted.value = false
  dialogOpen.value = true
}

function openEdit(index: number): void {
  const row = form.value.gates[index]
  if (row === undefined) return
  editing.value = index
  draft.value = { ...row, carriedMessage: { ...row.carriedMessage } }
  attempted.value = false
  dialogOpen.value = true
}

/** Applies the draft to the list. Nothing reaches the service until Save. */
function commitDraft(): void {
  attempted.value = true
  if (!draftValid.value) return
  const next = [...form.value.gates]
  if (editing.value === null) next.push(draft.value)
  else next[editing.value] = draft.value
  form.value = { ...form.value, gates: next }
  dialogOpen.value = false
}

/** Removes a gate from the list. The change is saved (or not) with the rest of it. */
function removeGate(index: number): void {
  form.value = { ...form.value, gates: form.value.gates.filter((_, at) => at !== index) }
}

function discard(): void {
  if (gateDocument.value === null) return
  form.value = { gates: rowsFrom(gateDocument.value), reason: '' }
}

function adopt(next: { document: UpdateGateDocument; cache: ChannelCacheRow[] }): void {
  gateDocument.value = next.document
  cache.value = next.cache
  form.value = { gates: rowsFrom(next.document), reason: '' }
  attempted.value = false
}

/** Follows a save until the enforcers hold it; silent until something is saved. */
const feedback = useApplyFeedback({ fetchStatus: (signal) => getOpsStatus(signal) })

async function load(): Promise<void> {
  loading.value = true
  failure.value = null
  try {
    adopt(await getUpdateGate())
    feedback.begin()
  } catch (error) {
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
}

async function apply(): Promise<void> {
  saving.value = true
  try {
    // Only the confirm dialog asked for the environment word (when the save blocks players). Any
    // other save on LIVE goes to the mutation gate, which asks for it: pre-approving it here
    // let a non-blocking gate change reach production without a single confirmation.
    if (onLive.value && confirmOpen.value) preapproveNextChange()
    const saved = await saveUpdateGate(gatesFrom(form.value), form.value.reason.trim() || undefined)
    confirmOpen.value = false
    adopt(saved)
    feedback.markSaved(saved.document.revision)
    const count = saved.document.gates.filter((gate) => gate.enforce).length
    toast.success(
      count === 0
        ? `Saved (revision ${saved.document.revision}). No gate refuses anyone.`
        : `Saved (revision ${saved.document.revision}). ${count} ${count === 1 ? 'gate refuses' : 'gates refuse'} old clients.`,
    )
  } catch (error) {
    const described = describeFailure(error)
    confirmOpen.value = false
    if (described.forbidden === true) {
      // A refused save is the same statement as a refused read: this session may not see
      // the document at all, so the page becomes the refusal rather than a list that
      // keeps offering a button which cannot work.
      failure.value = described
      return
    }
    toast.error(described.summary)
  } finally {
    saving.value = false
  }
}

function save(): void {
  if (!canEdit.value || gateDocument.value === null) return
  if (!valid.value) {
    if (refusal.value !== null) toast.warn(refusal.value)
    return
  }
  // Turning enforcement on, or raising a minimum that is already enforced, refuses
  // players the moment it saves, so it asks; anything else saves.
  if (blocking.value.length > 0) {
    confirmOpen.value = true
    return
  }
  void apply()
}

onMounted(() => {
  void load()
})
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <IonMenuButton slot="start" />
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page">
        <PageHeader
          title="Update gate"
          subtitle="Which client builds each channel accepts, and what an old one is told."
        >
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
        </PageHeader>

        <ViewState
          :loading="loading"
          :failure="failure"
          loading-label="Loading the update gate..."
          @retry="load"
        >
          <div class="gate">
            <Panel title="Policy">
              <div class="gate__row">
                <StatusBadge v-if="gateDocument !== null" status="neutral">
                  revision {{ gateDocument.revision }}
                </StatusBadge>
                <StatusBadge :status="form.gates.length === 0 ? 'neutral' : 'info'">
                  {{ form.gates.length }}
                  {{ form.gates.length === 1 ? 'gate' : 'gates' }}
                </StatusBadge>
                <StatusBadge :status="enforced.length === 0 ? 'ok' : 'warn'">
                  {{ enforced.length === 0 ? 'Nothing is refused' : `${enforced.length} enforced` }}
                </StatusBadge>
                <StatusBadge v-if="!canEdit" status="info">read-only for your role</StatusBadge>
              </div>
              <p v-if="gateDocument !== null" class="gate__note" data-testid="gate-updated">
                Last saved by {{ gateDocument.updatedBy || 'unknown' }} at
                {{ gateDocument.updatedAt || 'an unknown time' }}.
              </p>
              <p v-if="!canEdit" class="gate__note">
                Your role can read this screen but not change it. Editing needs the live_ops or
                admin role.
              </p>
              <p class="gate__note">
                These gates are your policy. The release each channel is serving is shown below
                them, and is changed by publishing a release, not here.
              </p>
              <div v-if="canEdit" class="gate__row">
                <IonButton
                  :disabled="form.gates.length >= GATES_MAX"
                  data-testid="gate-add"
                  @click="openNew"
                >
                  Add a gate
                </IonButton>
              </div>
            </Panel>

            <Panel title="Gates" :padding="false">
              <ViewState
                :empty="form.gates.length === 0"
                empty-title="No update gates yet"
                empty-detail="Every build is accepted on every channel until one is added."
              >
                <template #empty-actions>
                  <IonButton v-if="canEdit" data-testid="gate-add-first" @click="openNew">
                    Add the first gate
                  </IonButton>
                </template>

                <DataTable :columns="columns" :rows="form.gates" :row-key="rowKey">
                  <template #cell-enforce="{ row }">
                    <StatusBadge :status="row.enforce ? 'warn' : 'neutral'" small>
                      {{ row.enforce ? 'refuses old builds' : 'tells only' }}
                    </StatusBadge>
                  </template>
                  <template #cell-storeUrl="{ row }">
                    <span v-if="row.storeUrl === ''" class="gate__muted"
                      >nobody is sent anywhere</span
                    >
                    <a v-else :href="row.storeUrl" target="_blank" rel="noreferrer noopener">
                      {{ row.storeUrl }}
                    </a>
                  </template>
                  <template #cell-actions="{ row }">
                    <template v-if="canEdit">
                      <IonButton
                        size="small"
                        fill="clear"
                        :data-testid="`gate-edit-${row.channel}-${row.platform}`"
                        @click.stop="openEdit(indexOf(row))"
                      >
                        Edit
                      </IonButton>
                      <IonButton
                        size="small"
                        fill="clear"
                        color="danger"
                        :data-testid="`gate-remove-${row.channel}-${row.platform}`"
                        @click.stop="removeGate(indexOf(row))"
                      >
                        Remove
                      </IonButton>
                    </template>
                  </template>
                </DataTable>
              </ViewState>
            </Panel>

            <Panel v-if="enforced.length > 0" title="What an old client sees">
              <div class="gate__previews" data-testid="gate-preview">
                <div v-for="row in enforced" :key="rowKey(row)" class="preview">
                  <p class="preview__title">
                    {{ gateLabel(row, 0) }}: update to {{ row.minVersion }} or newer
                  </p>
                  <p class="preview__message">
                    {{ row.message || 'The message players read goes here.' }}
                  </p>
                  <p v-if="row.storeUrl !== ''" class="preview__when">{{ row.storeUrl }}</p>
                </div>
              </div>
            </Panel>

            <Panel title="What each channel's release says">
              <EmptyState
                v-if="cache.length === 0"
                title="No release is cached yet"
                detail="The reconciler copies each channel's release here; until it has, only the gates above apply."
              />
              <table v-else class="cache">
                <thead>
                  <tr>
                    <th scope="col">Channel</th>
                    <th scope="col">Release</th>
                    <th scope="col">Release's minimum</th>
                    <th scope="col">Copied</th>
                  </tr>
                </thead>
                <tbody>
                  <tr
                    v-for="row in cache"
                    :key="row.channel"
                    :data-testid="`gate-cache-${row.channel}`"
                  >
                    <td>{{ row.channel }}</td>
                    <td class="cache__mono">{{ row.releaseId }}</td>
                    <td class="cache__mono">{{ row.minClientVersion }}</td>
                    <td class="cache__mono">{{ row.syncedAt }}</td>
                  </tr>
                </tbody>
              </table>
              <p class="gate__note">
                Read-only: this is what the release says. A gate above is a policy of your own, and
                the enforcer takes the stricter of the two.
              </p>
            </Panel>

            <ApplyStatusPanel :feedback="feedback" subject="The update gate" />

            <Panel v-if="canEdit" title="Save">
              <div class="gate__save">
                <FormField
                  v-slot="{ id, describedBy }"
                  label="Note for the audit trail"
                  hint="Why this change was made. Optional, and never shown to players."
                >
                  <TextInput
                    :id="id"
                    v-model="form.reason"
                    :aria-describedby="describedBy"
                    data-testid="gate-reason"
                  />
                </FormField>
                <p v-if="refusal !== null" class="gate__refusal" data-testid="gate-refusal">
                  {{ refusal }}
                </p>
                <div class="gate__row">
                  <IonButton
                    fill="clear"
                    color="medium"
                    :disabled="saving || !dirty"
                    data-testid="gate-discard"
                    @click="discard"
                  >
                    Discard changes
                  </IonButton>
                  <IonButton :disabled="saving || !dirty" data-testid="gate-save" @click="save">
                    {{ saving ? 'Saving...' : 'Save' }}
                  </IonButton>
                </div>
              </div>
            </Panel>

            <Dialog
              :open="dialogOpen"
              :title="editing === null ? 'Add a gate' : 'Edit a gate'"
              :busy="saving"
              @close="dialogOpen = false"
            >
              <form class="gate__form" novalidate @submit.prevent="commitDraft">
                <FormField v-slot="{ id, describedBy }" label="Channel">
                  <SelectInput
                    :id="id"
                    v-model="draft.channel"
                    :aria-describedby="describedBy"
                    data-testid="gate-channel"
                  >
                    <option v-for="channel in UPDATE_CHANNELS" :key="channel" :value="channel">
                      {{ channel }}
                    </option>
                  </SelectInput>
                </FormField>

                <FormField
                  v-slot="{ id, describedBy, invalid }"
                  label="Platform"
                  :hint="`What the client reports as its platform, lower case: android, ios, windows. At most ${PLATFORM_MAX} characters.`"
                  :error="shown(draftErrors.platform ?? draftErrors.pair)"
                >
                  <TextInput
                    :id="id"
                    v-model="draft.platform"
                    :maxlength="PLATFORM_MAX"
                    :aria-describedby="describedBy"
                    :aria-invalid="invalid"
                    data-testid="gate-platform"
                  />
                </FormField>

                <FormField
                  v-slot="{ id, describedBy, invalid }"
                  label="Oldest version this channel accepts"
                  hint="Three numbers separated by dots. A build below it is old."
                  :error="shown(draftErrors.minVersion)"
                  required
                >
                  <TextInput
                    :id="id"
                    v-model="draft.minVersion"
                    :aria-describedby="describedBy"
                    :aria-invalid="invalid"
                    data-testid="gate-min-version"
                  />
                </FormField>

                <FormField
                  v-slot="{ id, describedBy, invalid }"
                  label="Where players update"
                  hint="Optional, and https. Leave it empty for a launcher that updates itself."
                  :error="shown(draftErrors.storeUrl)"
                >
                  <TextInput
                    :id="id"
                    v-model="draft.storeUrl"
                    :aria-describedby="describedBy"
                    :aria-invalid="invalid"
                    data-testid="gate-store-url"
                  />
                </FormField>

                <FormField
                  v-slot="{ id, describedBy, invalid }"
                  :label="`Message (${EDIT_LOCALE})`"
                  :hint="`${draft.message.length} of ${GATE_MESSAGE_MAX} characters. Other languages are kept as they are.`"
                  :error="shown(draftErrors.message)"
                  :required="draft.enforce"
                >
                  <TextArea
                    :id="id"
                    v-model="draft.message"
                    rows="3"
                    :aria-describedby="describedBy"
                    :aria-invalid="invalid"
                    data-testid="gate-message"
                  />
                </FormField>

                <FormField
                  v-slot="{ id, describedBy }"
                  label="Enforcement"
                  hint="Telling only records the minimum and the message; refusing also blocks the build."
                >
                  <SelectInput
                    :id="id"
                    v-model="enforceChoice"
                    :aria-describedby="describedBy"
                    data-testid="gate-enforce"
                  >
                    <option value="no">Tell them, and let them play</option>
                    <option value="yes">Refuse a build below the minimum</option>
                  </SelectInput>
                </FormField>

                <div class="gate__row gate__row--end">
                  <IonButton fill="clear" color="medium" @click="dialogOpen = false">
                    Cancel
                  </IonButton>
                  <IonButton type="submit" data-testid="gate-dialog-save">
                    {{ editing === null ? 'Add to the list' : 'Update the list' }}
                  </IonButton>
                </div>
                <p class="gate__note">
                  This changes the list on this page. Nothing is saved until you press Save.
                </p>
              </form>
            </Dialog>

            <ConfirmActionDialog
              :is-open="confirmOpen"
              title="Start refusing old clients?"
              confirm-label="Refuse them"
              confirm-test-id="gate-confirm"
              danger
              :pending="saving"
              :require-text="onLive ? liveWord : undefined"
              @confirm="apply"
              @cancel="confirmOpen = false"
            >
              <p>
                {{ blocking.length }}
                {{ blocking.length === 1 ? 'gate' : 'gates' }}
                will refuse a build below its minimum as soon as this saves:
              </p>
              <ul class="gate__list" data-testid="gate-confirm-list">
                <li v-for="row in blocking" :key="rowKey(row)">
                  {{ gateLabel(row, 0) }}: below {{ row.minVersion }}
                </li>
              </ul>
              <p>Those players are shown the gate's message, with the link if it has one.</p>
            </ConfirmActionDialog>
          </div>
        </ViewState>
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.gate {
  display: grid;
  gap: var(--ds-space-4);
}

.gate__row {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
}

.gate__row--end {
  justify-content: flex-end;
}

.gate__note {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-2) 0 0;
}

.gate__muted {
  color: var(--ds-text-muted);
}

.gate__form,
.gate__save {
  display: grid;
  gap: var(--ds-space-3);
}

.gate__refusal {
  color: var(--ds-danger, var(--ds-text));
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.gate__previews {
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 18rem), 1fr));
}

.gate__list {
  margin: var(--ds-space-2) 0;
  padding-left: var(--ds-space-4);
}

.preview {
  background: var(--ds-bg);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-md);
  padding: var(--ds-space-4);
}

.preview__title {
  font-weight: 600;
  margin: 0 0 var(--ds-space-2);
}

.preview__message {
  color: var(--ds-text-muted);
  margin: 0;
  overflow-wrap: anywhere;
}

.preview__when {
  color: var(--ds-text-muted);
  font-family: var(--ds-font-mono);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-2) 0 0;
  overflow-wrap: anywhere;
}

.cache {
  border-collapse: collapse;
  width: 100%;
}

.cache th,
.cache td {
  border-bottom: 1px solid var(--ds-border);
  padding: var(--ds-space-2) var(--ds-space-3);
  text-align: left;
}

.cache th {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
}

.cache__mono {
  font-family: var(--ds-font-mono);
}
</style>
