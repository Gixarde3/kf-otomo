<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'

import ConfirmActionDialog from '@/admin/ConfirmActionDialog.vue'
import { ApiError } from '@/api/errors'
import { describeFailure, type FailureMessage } from '@/api/messages'
import {
  EDIT_LOCALE,
  getClasses,
  getMaintenance,
  getMaintenanceAudit,
  getOpsStatus,
  isExemptNeedsAdmin,
  isPreviewRequired,
  isStaleRevision,
  MESSAGE_MAX,
  previewMaintenance,
  saveMaintenance,
  TITLE_MAX,
  type MaintenanceAuditEntry,
  type MaintenancePreview,
  type MaintenanceState,
  type OpsStatus,
  type RouteClass,
} from '@/api/ops'
import { hasRoleAtLeast } from '@/auth/roles'
import {
  Breadcrumbs,
  FormField,
  PageHeader,
  Panel,
  SelectInput,
  StatusBadge,
  TextArea,
  TextInput,
  ViewState,
} from '@/components/ui'
import type { StatusKind } from '@/components/ui'
import { useApplyFeedback } from '@/composables/useApplyFeedback'
import { useToast } from '@/composables/useToast'
import ApplyStatusPanel from '@/liveops/ApplyStatusPanel.vue'
import MaintenanceHistory from '@/liveops/MaintenanceHistory.vue'
import MaintenancePreviewPanel, { type Moment } from '@/liveops/MaintenancePreviewPanel.vue'
import {
  browserZone,
  carriedFrom,
  closesMore,
  describeWindow,
  errorsFor,
  formFrom,
  hasChanges,
  newWriteExemptions,
  payloadFrom,
  toLocalIn,
  type MaintenanceCarried,
  type MaintenanceErrors,
  type MaintenanceForm,
} from '@/liveops/maintenanceForm'
import RouteClassPicker from '@/liveops/RouteClassPicker.vue'
import ScheduleFields from '@/liveops/ScheduleFields.vue'
import { preapproveNextChange } from '@/shell/mutationGate'
import { useLiveConfirm } from '@/shell/liveConfirm'
import { useSessionStore } from '@/stores/session'

/**
 * The maintenance gate: what the game tells players while it is closed, and the one
 * switch that closes it (02-ops-gates §7, OG-10).
 *
 * The state comes from `ops` and a save replaces it there, so nothing on this page is
 * a draft: Save is a live change that blocks players the moment it lands, which is
 * why turning the gate on asks for confirmation and a viewer cannot save at all.
 *
 * `ViewState` decides what is shown, in its fixed order. A 403 — from the read or from
 * the save — shows its own page and nothing else: not the record behind it, not the
 * service's wording, and no retry, because no retry can change a role.
 *
 * The record has more in it than this page edits (other locales, the notice id). Those
 * are carried through a save from the record that was loaded, so saving the message does
 * not quietly reset a field the page never showed.
 *
 * Before a save the page shows what the window would do, class by class, from the
 * service's own preview. A save that closes more of the game (off to warning or hard, or
 * new logins newly refused) carries the id of that preview, so it cannot go out unseen;
 * loosening needs none, so an incident is never slowed. After a save the page shows when
 * the window takes effect and the audit entry the save wrote.
 *
 * The registry that feeds the exemption picker, the preview, the status and the trail
 * are all secondary reads: if one fails the page still edits, and says what is missing.
 */

const session = useSessionStore()
const toast = useToast()

const loading = ref(true)
const failure = ref<FailureMessage | null>(null)
const saving = ref(false)
const attempted = ref(false)
const confirmOpen = ref(false)
/** On LIVE the confirmation asks for the word, because this reaches players. */
const { isLive: onLive, word: liveWord } = useLiveConfirm()

const state = ref<MaintenanceState | null>(null)
const carried = ref<MaintenanceCarried>({ title: {}, message: {}, noticeId: null })
const form = ref<MaintenanceForm>({
  mode: 'off',
  title: '',
  message: '',
  timeZone: browserZone(),
  startsAt: '',
  endsAt: '',
  blockLogin: false,
  warnLeadSeconds: 0,
  exemptions: [],
  reason: '',
})

/** Saving is a live_ops act; reading is a viewer's. */
const canEdit = computed(
  () => session.status === 'authenticated' && hasRoleAtLeast(session.roles, 'live_ops'),
)
/** Exempting a write class lets players change state during a window, which is an admin's call. */
const isAdmin = computed(
  () => session.status === 'authenticated' && hasRoleAtLeast(session.roles, 'admin'),
)

/**
 * `SelectInput` and `TextInput` model strings, so the two fields whose value is not
 * one are proxied: the record wants a boolean and a number, and a template that
 * coerced them back would be the place they were last got wrong.
 */
const blockLoginChoice = computed<'yes' | 'no'>({
  get: () => (form.value.blockLogin ? 'yes' : 'no'),
  set: (choice) => {
    form.value = { ...form.value, blockLogin: choice === 'yes' }
  },
})

const warnLeadText = computed<string>({
  get: () => String(form.value.warnLeadSeconds),
  // An empty or unparseable field is NaN rather than 0, so the validation says so
  // instead of quietly saving "no warning". Vue hands a `type="number"` input back as a
  // number, not the string this model is typed as, so the value is stringified before it
  // is trimmed.
  set: (text) => {
    const typed = String(text).trim()
    form.value = { ...form.value, warnLeadSeconds: typed === '' ? 0 : Number(typed) }
  },
})

const errors = computed<MaintenanceErrors>(() => errorsFor(form.value))
const valid = computed(() => Object.values(errors.value).every((problem) => problem === null))
const dirty = computed(() => (state.value === null ? false : hasChanges(form.value, state.value)))

const badge = computed<{ status: StatusKind; text: string }>(() => {
  if (state.value === null) return { status: 'neutral', text: 'Unknown' }
  const mode = state.value.mode
  if (mode === 'hard') return { status: 'danger', text: 'Maintenance is ON' }
  if (mode === 'warning') return { status: 'warn', text: 'Warning only' }
  return { status: 'ok', text: 'The game is open' }
})

/** Whether the pending save takes the gate from open (or warning) to blocking. */
const blocksPlayers = computed(
  () => form.value.mode === 'hard' && state.value !== null && state.value.mode !== 'hard',
)

/** Whether the pending save closes more of the game, which is what a preview guards. */
const needsPreview = computed(() => state.value !== null && closesMore(state.value, form.value))

/** An error is shown once a save has been tried, not while someone is still typing. */
function shown(problem: string | null | undefined): string | null {
  return attempted.value ? (problem ?? null) : null
}

// ---------------------------------------------------------------------------
// The route-class registry, the status and the trail: reads beside the record
// ---------------------------------------------------------------------------

/** Follows a save until the enforcers hold it; silent until something is saved. */
const feedback = useApplyFeedback({ fetchStatus: (signal) => getOpsStatus(signal) })

const classes = ref<RouteClass[]>([])
const classesFailed = ref(false)
const status = ref<OpsStatus | null>(null)
const audit = ref<MaintenanceAuditEntry[]>([])
const auditFailed = ref(false)

const writeClasses = computed(() =>
  classes.value.filter((entry) => entry.exemptNeedsAdmin).map((entry) => entry.name),
)

/** Write classes this save would newly exempt, which a non-admin may not do. */
const forbiddenExemptions = computed(() =>
  state.value === null || isAdmin.value
    ? []
    : newWriteExemptions(state.value, form.value, writeClasses.value),
)

async function loadSecondary(): Promise<void> {
  const [registry, now, trail] = await Promise.allSettled([
    getClasses(),
    getOpsStatus(),
    getMaintenanceAudit(10),
  ])
  classesFailed.value = registry.status === 'rejected'
  classes.value = registry.status === 'fulfilled' ? registry.value : []
  status.value = now.status === 'fulfilled' ? now.value : null
  auditFailed.value = trail.status === 'rejected'
  audit.value = trail.status === 'fulfilled' ? trail.value : []
}

// ---------------------------------------------------------------------------
// The preview
// ---------------------------------------------------------------------------

type PreviewView = 'idle' | 'loading' | 'ready' | 'refused'

const moment = ref('now')
const previewState = ref<PreviewView>('idle')
const preview = ref<MaintenancePreview | null>(null)
const previewRefusal = ref('')
/** The record and revision the held preview was made for; a save that closes more needs it to still hold. */
const previewKey = ref('')
let previewTimer: ReturnType<typeof setTimeout> | null = null
let previewAbort: AbortController | null = null
let previewSeq = 0

/** What a preview id names: exactly this record, against exactly this revision. */
const currentKey = computed(() => {
  if (state.value === null || !valid.value) return ''
  return `${JSON.stringify(payloadFrom(form.value, carried.value))}@${state.value.revision}`
})

const previewHolds = computed(
  () =>
    previewState.value === 'ready' &&
    previewKey.value !== '' &&
    previewKey.value === currentKey.value,
)

/** The moments worth looking at: a scheduled window is mostly not in force, so "now" alone misleads. */
const moments = computed<Moment[]>(() => {
  const list: Moment[] = [{ value: 'now', label: 'Right now' }]
  if (!valid.value || form.value.startsAt === '' || form.value.endsAt === '') return list
  const body = payloadFrom(form.value, carried.value)
  if (body.startsAt === null || body.endsAt === null) return list
  if (form.value.mode === 'hard' && form.value.warnLeadSeconds > 0) {
    list.push({ value: 'warn', label: 'When the warning begins' })
  }
  list.push({ value: 'start', label: 'While the window is on' })
  list.push({ value: 'end', label: 'Just after it ends' })
  return list
})

/** The instant a moment names, or undefined for "now" (the service reads its own clock). */
function instantFor(choice: string): string | undefined {
  const body = payloadFrom(form.value, carried.value)
  if (body.startsAt === null || body.endsAt === null) return undefined
  const start = new Date(body.startsAt).getTime()
  switch (choice) {
    case 'warn':
      return new Date(start - form.value.warnLeadSeconds * 1000).toISOString()
    case 'start':
      return new Date(start).toISOString()
    case 'end':
      return new Date(body.endsAt).toISOString()
    default:
      return undefined
  }
}

async function runPreview(): Promise<void> {
  if (state.value === null || !valid.value) return
  previewAbort?.abort()
  previewAbort = new AbortController()
  previewSeq += 1
  const seq = previewSeq
  const forKey = currentKey.value
  previewState.value = 'loading'
  try {
    const answer = await previewMaintenance(
      payloadFrom(form.value, carried.value),
      { at: instantFor(moment.value) },
      previewAbort.signal,
    )
    if (seq !== previewSeq) return
    preview.value = answer
    previewKey.value = forKey
    previewState.value = 'ready'
  } catch (error) {
    if (seq !== previewSeq || (error instanceof DOMException && error.name === 'AbortError')) return
    preview.value = null
    previewKey.value = ''
    previewRefusal.value = describeFailure(error).summary
    previewState.value = 'refused'
  }
}

function schedulePreview(): void {
  if (previewTimer !== null) clearTimeout(previewTimer)
  if (state.value === null) return
  if (!valid.value) {
    previewAbort?.abort()
    previewSeq += 1
    previewState.value = 'idle'
    previewKey.value = ''
    return
  }
  // Until it lands the panel says it is working, rather than briefly claiming the form is invalid.
  if (previewState.value === 'idle') previewState.value = 'loading'
  previewTimer = setTimeout(() => void runPreview(), 350)
}

watch([currentKey, moment], schedulePreview)
// A moment that no longer exists (the schedule was cleared) falls back to "now".
watch(moments, (list) => {
  if (!list.some((option) => option.value === moment.value)) moment.value = 'now'
})

// ---------------------------------------------------------------------------
// Loading and saving
// ---------------------------------------------------------------------------

const stale = ref(false)
/** The audit entry the last save wrote, and the effective-start lines for it. */
const savedEntry = ref<number | null>(null)
const savedLines = ref<string[]>([])

function adopt(next: MaintenanceState): void {
  state.value = next
  carried.value = carriedFrom(next)
  form.value = formFrom(next, form.value.timeZone)
  attempted.value = false
  stale.value = false
}

async function load(): Promise<void> {
  loading.value = true
  failure.value = null
  savedEntry.value = null
  savedLines.value = []
  try {
    adopt(await getMaintenance())
    await loadSecondary()
    feedback.begin()
  } catch (error) {
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
  schedulePreview()
}

async function apply(): Promise<void> {
  if (state.value === null) return
  saving.value = true
  try {
    const body = payloadFrom(form.value, carried.value)
    if (needsPreview.value && previewHolds.value && preview.value !== null) {
      body.previewId = preview.value.previewId
    }
    // Only the confirm dialog (a window that blocks players) asked for the environment word; any
    // other save on LIVE is left to the mutation gate, which asks for it.
    if (onLive.value && confirmOpen.value) preapproveNextChange()
    const saved = await saveMaintenance(body, undefined, state.value.revision)
    confirmOpen.value = false
    adopt(saved)
    toast.success(
      saved.mode === 'hard'
        ? `Maintenance is on. Players are blocked (revision ${saved.revision}).`
        : saved.mode === 'warning'
          ? `Players are being warned (revision ${saved.revision}).`
          : `The game is open (revision ${saved.revision}).`,
    )
    feedback.markSaved(saved.revision)
    await afterSave(saved)
    schedulePreview()
  } catch (error) {
    refused(error)
  } finally {
    saving.value = false
  }
}

/** Show when the save takes effect and the audit entry it wrote, read back from the service. */
async function afterSave(saved: MaintenanceState): Promise<void> {
  const lines = describeWindow(saved, form.value.timeZone)
  await loadSecondary()
  if (status.value !== null && status.value.effectiveMode !== saved.mode) {
    // A scheduled window is saved as `hard` yet not in force until it starts, which is the
    // service's reading of the clock, not ours.
    const until =
      status.value.effectiveUntil === null
        ? ''
        : ` It changes at ${toLocalIn(status.value.effectiveUntil, form.value.timeZone).replace('T', ' ')} ${form.value.timeZone}.`
    lines.push(`Right now the enforcers apply: ${status.value.effectiveMode}.${until}`)
  }
  savedLines.value = lines
  savedEntry.value = audit.value[0]?.id ?? null
}

/** Every way the service can answer no, each put where the person will see it. */
function refused(error: unknown): void {
  confirmOpen.value = false
  if (isStaleRevision(error)) {
    stale.value = true
    toast.warn('Someone saved the maintenance record first. Reload to see their change.')
    return
  }
  if (isPreviewRequired(error)) {
    toast.warn('The preview no longer matches what is being saved. It has been refreshed.')
    previewState.value = 'idle'
    previewKey.value = ''
    void runPreview()
    return
  }
  if (isExemptNeedsAdmin(error)) {
    toast.error('Keeping a write class open needs the admin role.')
    return
  }
  const described = describeFailure(error)
  if (described.forbidden === true) {
    // A refused save is the same statement as a refused read: this session may not
    // see the record at all, so the page becomes the refusal rather than a form
    // that keeps offering a button which cannot work.
    failure.value = described
    return
  }
  toast.error(error instanceof ApiError ? described.summary : 'The save did not go through.')
}

const saveHint = computed(() => {
  if (!canEdit.value) return ''
  if (stale.value) return 'The record has moved. Reload to continue.'
  if (!dirty.value) return ''
  if (forbiddenExemptions.value.length > 0) {
    return `Keeping ${forbiddenExemptions.value.join(', ')} open needs the admin role.`
  }
  if (valid.value && needsPreview.value && !previewHolds.value) {
    return previewState.value === 'refused'
      ? 'The preview failed, so this cannot be saved yet.'
      : 'Waiting for the preview of this window.'
  }
  return ''
})

const canSave = computed(
  () => canEdit.value && dirty.value && !saving.value && !stale.value && saveHint.value === '',
)

function save(): void {
  attempted.value = true
  if (!canEdit.value || state.value === null) return
  if (!valid.value) {
    toast.warn('Fix the highlighted fields first.')
    return
  }
  if (!canSave.value) return
  // Closing the game blocks every player at once, so it asks; anything else saves.
  if (blocksPlayers.value) {
    confirmOpen.value = true
    return
  }
  void apply()
}

onMounted(() => {
  void load()
})
onBeforeUnmount(() => {
  if (previewTimer !== null) clearTimeout(previewTimer)
  previewAbort?.abort()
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
        <PageHeader title="Maintenance" subtitle="The gate that closes the game to players.">
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
        </PageHeader>

        <ViewState
          :loading="loading"
          :failure="failure"
          loading-label="Loading the maintenance state..."
          @retry="load"
        >
          <div class="maintenance">
            <Panel title="Current state">
              <div class="maintenance__row">
                <StatusBadge :status="badge.status">{{ badge.text }}</StatusBadge>
                <StatusBadge v-if="state !== null" status="neutral">
                  revision {{ state.revision }}
                </StatusBadge>
                <StatusBadge
                  v-if="state?.noticeId"
                  status="neutral"
                  data-testid="maintenance-notice-id"
                >
                  notice {{ state.noticeId }}
                </StatusBadge>
                <StatusBadge v-if="!canEdit" status="info">read-only for your role</StatusBadge>
                <StatusBadge v-if="stale" status="warn" data-testid="maintenance-stale">
                  record moved
                </StatusBadge>
              </div>
              <p v-if="state !== null" class="maintenance__note" data-testid="maintenance-updated">
                Last saved by {{ state.updatedBy || 'unknown' }} at
                {{ state.updatedAt || 'an unknown time' }}.
              </p>
              <p
                v-if="status !== null && state !== null && status.effectiveMode !== state.mode"
                class="maintenance__note"
                data-testid="maintenance-effective"
              >
                Saved as {{ state.mode }}, but the enforcers apply
                <strong>{{ status.effectiveMode }}</strong> right now, because the window is
                scheduled.
              </p>
              <p v-if="!canEdit" class="maintenance__note">
                Your role can read this screen but not change it. Editing needs the live_ops or
                admin role.
              </p>
              <div v-if="stale" class="maintenance__stale" role="alert">
                <p>Someone saved the record since you opened it, so this page is out of date.</p>
                <IonButton size="small" data-testid="maintenance-reload" @click="load">
                  Reload (discards edits)
                </IonButton>
              </div>
            </Panel>

            <div class="maintenance__columns">
              <Panel title="Settings">
                <form class="maintenance__form" novalidate @submit.prevent="save">
                  <FormField v-slot="{ id, describedBy }" label="Gate">
                    <SelectInput
                      :id="id"
                      v-model="form.mode"
                      :disabled="!canEdit"
                      :aria-describedby="describedBy"
                      data-testid="maintenance-mode"
                    >
                      <option value="off">Off: the game is open</option>
                      <option value="warning">Warning: players are told, nothing is blocked</option>
                      <option value="hard">On: players are blocked</option>
                    </SelectInput>
                  </FormField>

                  <FormField
                    v-slot="{ id, describedBy, invalid }"
                    label="Title"
                    hint="The heading on the notice players see."
                    :error="shown(errors.title)"
                  >
                    <TextInput
                      :id="id"
                      v-model="form.title"
                      :maxlength="TITLE_MAX"
                      :disabled="!canEdit"
                      :aria-describedby="describedBy"
                      :aria-invalid="invalid"
                      data-testid="maintenance-title"
                    />
                  </FormField>

                  <FormField
                    v-slot="{ id, describedBy, invalid }"
                    :label="`Message (${EDIT_LOCALE})`"
                    :hint="`${form.message.length} of ${MESSAGE_MAX} characters. Other languages are kept as they are.`"
                    :error="shown(errors.message)"
                    :required="form.mode !== 'off'"
                  >
                    <TextArea
                      :id="id"
                      v-model="form.message"
                      rows="3"
                      :disabled="!canEdit"
                      :aria-describedby="describedBy"
                      :aria-invalid="invalid"
                      data-testid="maintenance-message"
                    />
                  </FormField>

                  <ScheduleFields
                    v-model="form"
                    :error="shown(errors.schedule)"
                    :disabled="!canEdit"
                  />

                  <FormField
                    v-slot="{ id, describedBy }"
                    label="Block new logins too"
                    hint="Players already in a match are never kicked. With this off, only matchmaking is refused."
                  >
                    <SelectInput
                      :id="id"
                      v-model="blockLoginChoice"
                      :disabled="!canEdit"
                      :aria-describedby="describedBy"
                      data-testid="maintenance-block-login"
                    >
                      <option value="no">No: only block matchmaking</option>
                      <option value="yes">Yes: block new logins as well</option>
                    </SelectInput>
                  </FormField>

                  <div data-testid="maintenance-exemptions">
                    <p
                      v-if="classesFailed"
                      class="maintenance__refused"
                      role="alert"
                      data-testid="maintenance-classes-failed"
                    >
                      The list of route classes could not be loaded, so exemptions cannot be changed
                      right now. The ones already on the record are kept.
                    </p>
                    <RouteClassPicker
                      v-else
                      v-model="form.exemptions"
                      :classes="classes"
                      :can-exempt-writes="isAdmin"
                      :disabled="!canEdit"
                    />
                    <p v-if="shown(errors.exemptions)" class="maintenance__refused" role="alert">
                      {{ errors.exemptions }}
                    </p>
                  </div>

                  <FormField
                    v-slot="{ id, describedBy, invalid }"
                    label="Warning lead (seconds)"
                    hint="How long before a scheduled window players are told."
                    :error="shown(errors.warnLeadSeconds)"
                  >
                    <TextInput
                      :id="id"
                      v-model="warnLeadText"
                      type="number"
                      min="0"
                      max="3600"
                      :disabled="!canEdit"
                      :aria-describedby="describedBy"
                      :aria-invalid="invalid"
                      data-testid="maintenance-warn-lead"
                    />
                  </FormField>

                  <FormField
                    v-slot="{ id, describedBy, invalid }"
                    label="Note for the audit trail"
                    hint="Why this change was made. Optional, and never shown to players."
                    :error="shown(errors.reason)"
                  >
                    <TextInput
                      :id="id"
                      v-model="form.reason"
                      :disabled="!canEdit"
                      :aria-describedby="describedBy"
                      :aria-invalid="invalid"
                      data-testid="maintenance-reason"
                    />
                  </FormField>

                  <p v-if="saveHint" class="maintenance__note" data-testid="maintenance-save-hint">
                    {{ saveHint }}
                  </p>
                  <div v-if="canEdit" class="maintenance__actions">
                    <IonButton
                      type="submit"
                      :disabled="saving || !dirty || saveHint !== ''"
                      data-testid="maintenance-save"
                    >
                      {{ saving ? 'Saving...' : 'Save' }}
                    </IonButton>
                  </div>
                </form>
              </Panel>

              <div class="maintenance__side">
                <Panel title="What would happen">
                  <MaintenancePreviewPanel
                    v-model:moment="moment"
                    :state="previewState"
                    :preview="preview"
                    :refusal="previewRefusal"
                    :moments="moments"
                    :title="form.title"
                    :message="form.message"
                  />
                </Panel>

                <Panel v-if="savedLines.length > 0" title="Saved">
                  <div role="status" data-testid="maintenance-saved">
                    <p v-for="line in savedLines" :key="line" class="maintenance__saved">
                      {{ line }}
                    </p>
                  </div>
                </Panel>

                <ApplyStatusPanel :feedback="feedback" subject="Maintenance" />

                <Panel title="Change history">
                  <p
                    v-if="auditFailed"
                    class="maintenance__refused"
                    role="alert"
                    data-testid="maintenance-audit-failed"
                  >
                    The change history could not be loaded.
                  </p>
                  <MaintenanceHistory
                    v-else
                    :entries="audit"
                    :highlight="savedEntry"
                    :zone="form.timeZone"
                  />
                </Panel>
              </div>
            </div>

            <ConfirmActionDialog
              :is-open="confirmOpen"
              title="Close the game to players?"
              confirm-label="Close the game"
              confirm-test-id="maintenance-confirm"
              danger
              :pending="saving"
              :require-text="onLive ? liveWord : undefined"
              @confirm="apply"
              @cancel="confirmOpen = false"
            >
              <p>
                Every player is blocked as soon as this saves, except the route classes listed as
                exempt. While it runs the dialog cannot be dismissed.
              </p>
            </ConfirmActionDialog>
          </div>
        </ViewState>
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.maintenance {
  display: grid;
  gap: var(--ds-space-4);
}

.maintenance__columns {
  align-items: start;
  display: grid;
  gap: var(--ds-space-4);
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 22rem), 1fr));
}

.maintenance__side {
  display: grid;
  gap: var(--ds-space-4);
}

.maintenance__row {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
}

.maintenance__note {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-2) 0 0;
}

.maintenance__refused {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-1) 0;
}

.maintenance__saved {
  margin: 0 0 var(--ds-space-1);
}

.maintenance__stale {
  background: var(--ds-warn-soft);
  border: 1px solid var(--ds-warn);
  border-radius: var(--ds-radius-md);
  margin-top: var(--ds-space-3);
  padding: var(--ds-space-2) var(--ds-space-3);
}

.maintenance__stale p {
  margin: 0 0 var(--ds-space-1);
}

.maintenance__form {
  display: grid;
  gap: var(--ds-space-3);
}

.maintenance__actions {
  display: flex;
  justify-content: flex-end;
}
</style>
