<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'

import ConfirmActionDialog from '@/admin/ConfirmActionDialog.vue'
import {
  getHeadGate,
  getPreviousGate,
  isPreviewRequired,
  isVersionsAdminOnly,
  previewClientUpdate,
  publishClientUpdate,
  type GateRelease,
  type PreviewClient,
  type PreviewResult,
} from '@/api/clientUpdate'
import { isNoChanges, isStaleRelease, rollbackRelease } from '@/api/config'
import { ApiError } from '@/api/errors'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { UPDATE_CHANNELS } from '@/api/ops'
import { hasRoleAtLeast } from '@/auth/roles'
import {
  Breadcrumbs,
  EmptyState,
  FormField,
  PageHeader,
  Panel,
  SelectInput,
  StatusBadge,
  TextInput,
  ViewState,
} from '@/components/ui'
import { useToast } from '@/composables/useToast'
import { cardFrom } from '@/liveops/blockedClient'
import BlockedClientCard from '@/liveops/BlockedClientCard.vue'
import {
  blankForm,
  blockFrom,
  canonicalBlock,
  changesVersions,
  effectiveMinimum,
  fieldOf,
  formFrom,
  justBelow,
  LAUNCHERS,
  PLATFORMS,
  raisesMinimum,
  validateForm,
  type ClientUpdateForm,
  type FormErrors,
} from '@/liveops/clientUpdate'
import ClientUpdateFields from '@/liveops/ClientUpdateFields.vue'
import { useSessionStore } from '@/stores/session'

/**
 * The client update: the minimum build each platform must run on a channel, and what a
 * player below it is told (design/23-update-gate.md UG-5).
 *
 * It lives on the release, not beside it, so it versions and rolls back with the release.
 * That shapes every control on the page. Reading is reading the channel's head release.
 * Publishing republishes that head with a new block and nothing else changed. Rolling back
 * moves the whole channel to the release below, which restores that release's gate along
 * with everything else in it, and the page says so rather than implying it undoes only
 * this.
 *
 * This is not the Update gate page. That one edits Ops' per-platform policy; this one edits
 * what a release carries and shows what a blocked client receives.
 *
 * The preview is the server's: the exact 426 a client like the sample would get, rendered
 * by the code the enforcers answer with. It also mints the token a publish that RAISES a
 * minimum must return, so a raise cannot go out unpreviewed (R15). Lowering a minimum or
 * removing the gate needs no preview, so an incident is never slowed by one.
 *
 * Who may do what mirrors the server (R14): live_ops may change the wording, the links and
 * the button; the latest version and every minimum need admin, and so does adding the first
 * gate or removing it. The page locks what the role cannot change instead of letting it
 * try, and treats the server's refusal as the final word.
 */

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const toast = useToast()

const onLive = (channel: string): boolean => channel === 'live'

/* ---------------------------------------------------------------- the channel */

const DEFAULT_CHANNEL = 'dev'

const channel = computed(() => {
  const asked = Array.isArray(route.query.channel) ? route.query.channel[0] : route.query.channel
  return (UPDATE_CHANNELS as readonly string[]).includes(asked ?? '')
    ? (asked as string)
    : DEFAULT_CHANNEL
})

/** The channel the person asked for while edits were unsaved, until they say what to do. */
const pendingChannel = ref<string | null>(null)

function goToChannel(next: string): void {
  pendingChannel.value = null
  void router.replace({ query: { ...route.query, channel: next } })
}

function chooseChannel(next: string): void {
  if (next === channel.value) return
  // Edits are held in this page only, and a channel is a different release: switching would
  // throw them away without a word, so it asks first.
  if (dirty.value || note.value.trim() !== '') {
    pendingChannel.value = next
    return
  }
  goToChannel(next)
}

/* ---------------------------------------------------------------- who may do what */

const roles = computed(() => (session.status === 'authenticated' ? session.roles : []))
const canWrite = computed(() => hasRoleAtLeast(roles.value, 'live_ops'))
const isAdmin = computed(() => hasRoleAtLeast(roles.value, 'admin'))

/* ---------------------------------------------------------------- loaded state */

const loading = ref(true)
const failure = ref<FailureMessage | null>(null)
const head = ref<GateRelease | null>(null)
const previous = ref<GateRelease | null>(null)
const stale = ref(false)

const form = ref<ClientUpdateForm>(blankForm(''))
/** The form as loaded, in canonical text, to tell an edit from no edit. */
const pristine = ref('')
const note = ref('')
const attempted = ref(false)
/** Refusals only the server could make, keyed by the path it named. */
const serverErrors = ref<FormErrors>({})
const published = ref<GateRelease | null>(null)

const hasGate = computed(() => head.value?.clientUpdate != null)

/**
 * A session below admin cannot add the first gate, because adding one sets the minimums,
 * which the server reserves to an admin. The form is then a look, not an edit.
 */
const locked = computed(
  () => !canWrite.value || (head.value !== null && !hasGate.value && !isAdmin.value),
)
const versionsLocked = computed(() => !isAdmin.value)

const block = computed(() => blockFrom(form.value))
const clientErrors = computed(() => validateForm(form.value))
const errors = computed<FormErrors>(() => ({ ...clientErrors.value, ...serverErrors.value }))
const valid = computed(() => Object.keys(clientErrors.value).length === 0)
const dirty = computed(() => canonicalBlock(block.value) !== pristine.value)
const showErrors = computed(() => dirty.value || attempted.value)

const raises = computed(
  () =>
    head.value !== null &&
    valid.value &&
    raisesMinimum(
      head.value.clientUpdate,
      head.value.minClientVersion,
      block.value,
      block.value.min_version.default,
    ),
)
const changesVers = computed(
  () => head.value !== null && changesVersions(head.value.clientUpdate, block.value),
)

/** Where the page is told what it is changing, line by line. */
const changeLines = computed<string[]>(() => {
  const current = head.value
  if (current === null || !dirty.value || !valid.value) return []
  const before = current.clientUpdate
  const after = block.value
  const lines: string[] = []
  for (const platform of PLATFORMS) {
    const was = effectiveMinimum(before, current.minClientVersion, platform)
    const now = effectiveMinimum(after, after.min_version.default, platform)
    if (
      was !== now &&
      (platform === 'default' ||
        platform in after.min_version ||
        before?.min_version[platform] !== undefined)
    ) {
      lines.push(
        `${platform === 'default' ? 'Minimum' : `Minimum on ${platform}`}: ${was || 'none'} → ${now}`,
      )
    }
  }
  if ((before?.latest_version ?? '') !== after.latest_version) {
    lines.push(`Latest version: ${before?.latest_version || 'none'} → ${after.latest_version}`)
  }
  if (
    (before?.action.type ?? 'none') !== after.action.type ||
    before?.action.url !== after.action.url
  ) {
    lines.push(`Button: ${before?.action.type ?? 'none'} → ${after.action.type}`)
  }
  if (JSON.stringify(before?.message ?? {}) !== JSON.stringify(after.message)) {
    lines.push('The message was reworded')
  }
  return lines.length > 0 ? lines : ['Other details of the block changed']
})

/* ---------------------------------------------------------------- loading */

function adopt(release: GateRelease): void {
  head.value = release
  form.value = formFrom(release.clientUpdate, release.minClientVersion)
  pristine.value = canonicalBlock(blockFrom(form.value))
  note.value = ''
  attempted.value = false
  serverErrors.value = {}
  sample.value = {
    ...sample.value,
    version: justBelow(release.clientUpdate?.min_version.default ?? release.minClientVersion),
  }
}

async function load(): Promise<void> {
  loading.value = true
  failure.value = null
  stale.value = false
  published.value = null
  head.value = null
  previous.value = null
  preview.value = { status: 'idle' }
  try {
    const found = await getHeadGate(channel.value)
    if (found !== null) {
      adopt(found)
      previous.value = await getPreviousGate(channel.value, found.releaseId).catch(() => null)
    }
  } catch (error) {
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
}

/* ---------------------------------------------------------------- the preview */

/** The sample client the preview is rendered for. */
const sample = ref<PreviewClient>({ platform: 'windows', version: '', launcher: '', locale: '' })

interface PreviewState {
  status: 'idle' | 'loading' | 'ready' | 'refused'
  result?: PreviewResult
  /** The block and base release the token was minted for; a publish that raises needs it to still hold. */
  tokenKey?: string
  refusal?: FailureMessage
}

const preview = ref<PreviewState>({ status: 'idle' })
let previewTimer: ReturnType<typeof setTimeout> | null = null
let previewAbort: AbortController | null = null
let previewSeq = 0

/** What a preview token is for: exactly this block against exactly this base release. */
const tokenKey = computed(() =>
  head.value === null ? '' : `${canonicalBlock(block.value)}|${head.value.releaseId}`,
)

async function runPreview(): Promise<void> {
  const current = head.value
  if (current === null || !valid.value) return
  previewAbort?.abort()
  previewAbort = new AbortController()
  previewSeq += 1
  const seq = previewSeq
  const forKey = tokenKey.value
  preview.value = { status: 'loading' }
  try {
    const result = await previewClientUpdate(
      channel.value,
      {
        baseReleaseId: current.releaseId,
        minClientVersion: block.value.min_version.default,
        block: block.value,
        client: sample.value,
      },
      previewAbort.signal,
    )
    if (seq !== previewSeq) return
    preview.value = { status: 'ready', result, tokenKey: forKey }
  } catch (error) {
    if (seq !== previewSeq || (error instanceof DOMException && error.name === 'AbortError')) return
    preview.value = { status: 'refused', refusal: describeFailure(error) }
    if (error instanceof ApiError && error.code === 'invalid_client_update') {
      serverErrors.value = { [fieldOf(error) ?? 'client_update']: error.message }
    }
  }
}

function schedulePreview(): void {
  if (previewTimer !== null) clearTimeout(previewTimer)
  if (head.value === null) return
  if (!valid.value) {
    previewAbort?.abort()
    previewSeq += 1
    preview.value = { status: 'idle' }
    return
  }
  previewTimer = setTimeout(() => void runPreview(), 350)
}

const previewHolds = computed(
  () => preview.value.status === 'ready' && preview.value.tokenKey === tokenKey.value,
)

const card = computed(() => {
  const result = preview.value.result
  if (preview.value.status !== 'ready' || result === undefined) return null
  if (result.decision !== 'block' || result.details === null) return null
  return cardFrom(result.details, result.message, block.value)
})

/* ---------------------------------------------------------------- publishing */

const publishing = ref(false)
const confirmOpen = ref(false)
const removeOpen = ref(false)

/** The word typed to confirm: a raised minimum is the one change that locks players out. */
const requireText = computed(() => {
  if (raises.value) return 'raise'
  return onLive(channel.value) ? 'live' : undefined
})

const publishHint = computed(() => {
  if (locked.value) return ''
  if (stale.value) return 'This channel has moved. Reload to continue.'
  if (!valid.value) return 'Fix the highlighted fields first.'
  if (!dirty.value) return 'There is nothing to publish: the form matches the release.'
  if (raises.value && !previewHolds.value) return 'Waiting for the preview of this minimum.'
  if (changesVers.value && !isAdmin.value)
    return 'Changing a minimum or the latest version needs the admin role.'
  return ''
})

const canPublish = computed(() => !locked.value && !publishing.value && publishHint.value === '')

function askToPublish(): void {
  attempted.value = true
  if (!canPublish.value) return
  confirmOpen.value = true
}

async function send(next: typeof block.value | null): Promise<void> {
  const current = head.value
  if (current === null) return
  publishing.value = true
  serverErrors.value = {}
  try {
    const result = await publishClientUpdate(channel.value, {
      baseReleaseId: current.releaseId,
      block: next,
      previewId:
        next !== null && raises.value && preview.value.result !== undefined
          ? preview.value.result.previewId
          : undefined,
      message: note.value.trim(),
    })
    confirmOpen.value = false
    removeOpen.value = false
    adopt(result)
    published.value = result
    previous.value = await getPreviousGate(channel.value, result.releaseId).catch(() => null)
    toast.success(
      next === null
        ? `Removed the gate. ${channel.value} is now release ${result.releaseId}.`
        : `Published. ${channel.value} is now release ${result.releaseId}.`,
    )
    schedulePreview()
  } catch (error) {
    refused(error)
  } finally {
    publishing.value = false
  }
}

/** Every way the server can answer no, each put where the person will see it. */
function refused(error: unknown): void {
  confirmOpen.value = false
  removeOpen.value = false
  if (isStaleRelease(error)) {
    stale.value = true
    toast.warn('Someone published to this channel first. Reload to see the new release.')
    return
  }
  if (isPreviewRequired(error)) {
    toast.warn('The preview no longer matches what is being published. It has been refreshed.')
    preview.value = { status: 'idle' }
    void runPreview()
    return
  }
  if (isVersionsAdminOnly(error)) {
    toast.error('Changing a minimum or the latest version needs the admin role.')
    serverErrors.value = { 'client_update.min_version': (error as ApiError).message }
    return
  }
  if (error instanceof ApiError && error.code === 'invalid_client_update') {
    serverErrors.value = { [fieldOf(error) ?? 'client_update']: error.message }
    attempted.value = true
    toast.warn('The server refused one of the fields. It is marked on the form.')
    return
  }
  const described = describeFailure(error)
  if (described.forbidden === true) {
    // The same statement as a refused read: this session may not do this at all, so the
    // page becomes the refusal rather than a form that keeps offering a button which cannot work.
    failure.value = described
    return
  }
  toast.error(described.summary)
}

/** Facts for the confirmation. */
const confirmMessage = computed(() => {
  const current = head.value
  if (current === null) return ''
  const next = current.releaseId + 1
  const lines = changeLines.value
  return `This republishes ${channel.value} release ${current.releaseId} as a new release with this client update, and nothing else changed. ${
    raises.value ? 'It raises a minimum: players below it are refused the moment it lands. ' : ''
  }${lines.length > 0 ? `Changes: ${lines.join('; ')}.` : ''} (The new release is not ${next} until the server says so.)`
})

/* ---------------------------------------------------------------- rolling back */

const rollbackOpen = ref(false)
const rolling = ref(false)

const canRollback = computed(
  () => isAdmin.value && previous.value !== null && head.value !== null && !stale.value,
)

async function rollBack(): Promise<void> {
  const current = head.value
  const target = previous.value
  if (current === null || target === null) return
  rolling.value = true
  try {
    await rollbackRelease(channel.value, {
      release_id: target.releaseId,
      base_release_id: current.releaseId,
    })
    rollbackOpen.value = false
    toast.success(`Rolled ${channel.value} back to release ${target.releaseId}.`)
    await load()
  } catch (error) {
    rollbackOpen.value = false
    if (isStaleRelease(error)) {
      stale.value = true
      toast.warn('Someone published to this channel first. Reload to see the new release.')
    } else if (isNoChanges(error)) {
      toast.info('The channel is already on that release.')
    } else {
      const described = describeFailure(error)
      if (described.forbidden === true) failure.value = described
      else toast.error(described.summary)
    }
  } finally {
    rolling.value = false
  }
}

const restoreSummary = computed(() => {
  const target = previous.value
  if (target === null) return ''
  const gate = target.clientUpdate
  return gate === null
    ? 'It has no client update, so the gate is removed.'
    : `Its client update: minimum ${gate.min_version.default}, latest ${gate.latest_version}.`
})

/* ---------------------------------------------------------------- wiring */

function discard(): void {
  if (head.value !== null) adopt(head.value)
  schedulePreview()
}

watch([() => canonicalBlock(block.value), sample, () => head.value?.releaseId], schedulePreview, {
  deep: true,
})
watch(
  form,
  () => {
    if (Object.keys(serverErrors.value).length > 0) serverErrors.value = {}
  },
  { deep: true },
)
watch(channel, () => void load())

onMounted(() => void load())
onBeforeUnmount(() => {
  if (previewTimer !== null) clearTimeout(previewTimer)
  previewAbort?.abort()
})

const platformsForSample = PLATFORMS.filter((platform) => platform !== 'default')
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
          title="Client update"
          subtitle="The build each platform must run, and what a player below it is told. It is published with the release."
        >
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <FormField v-slot="{ id }" label="Channel">
              <SelectInput
                :id="id"
                :model-value="channel"
                data-testid="cu-channel"
                @update:model-value="chooseChannel"
              >
                <option v-for="name in UPDATE_CHANNELS" :key="name" :value="name">
                  {{ name }}
                </option>
              </SelectInput>
            </FormField>
          </template>
        </PageHeader>

        <ViewState
          :loading="loading"
          :failure="failure"
          loading-label="Loading the channel's release..."
          @retry="load"
        >
          <EmptyState
            v-if="head === null"
            :title="`${channel} has no release yet`"
            detail="A client update is published with a release, so there is nothing to attach it to."
          >
            <template v-if="isAdmin || canWrite" #empty-actions>
              <RouterLink :to="`/config/releases/${channel}/compose`"
                >Compose the first release</RouterLink
              >
            </template>
          </EmptyState>

          <div v-else class="cu">
            <Panel title="This release">
              <div class="cu__row">
                <StatusBadge status="neutral">release {{ head.releaseId }}</StatusBadge>
                <StatusBadge :status="hasGate ? 'info' : 'neutral'">
                  {{ hasGate ? 'has a client update' : 'no client update' }}
                </StatusBadge>
                <StatusBadge v-if="locked" status="info" data-testid="cu-readonly">
                  read-only for your role
                </StatusBadge>
                <StatusBadge v-if="stale" status="warn" data-testid="cu-stale"
                  >channel moved</StatusBadge
                >
              </div>
              <p class="cu__note">
                Published by {{ head.createdBy || 'unknown' }} at
                {{ head.createdAt || 'an unknown time' }}: “{{ head.message || 'no message' }}”.
              </p>
              <p v-if="!canWrite" class="cu__note">
                Your role can read this screen but not change it. Editing needs the live_ops or
                admin role.
              </p>
              <p v-else-if="locked" class="cu__note" data-testid="cu-first-gate">
                This release has no client update. Adding the first one sets the minimums, which
                needs the admin role.
              </p>
              <div v-if="stale" class="cu__stale" role="alert">
                <p>
                  Someone published to this channel since you opened it, so this page is out of
                  date.
                </p>
                <IonButton size="small" data-testid="cu-reload" @click="load"
                  >Reload (discards edits)</IonButton
                >
              </div>
              <div
                v-if="published !== null"
                class="cu__published"
                role="status"
                data-testid="cu-published"
              >
                <p>
                  Published as release <strong>{{ published.releaseId }}</strong
                  >.
                </p>
                <p class="cu__links">
                  <RouterLink
                    :to="{ path: '/dashboard/audit', query: { source: 'config' } }"
                    data-testid="cu-audit-link"
                  >
                    See it in the audit log
                  </RouterLink>
                  <RouterLink
                    :to="`/config/releases/${channel}/${published.releaseId}`"
                    data-testid="cu-release-link"
                  >
                    See the release
                  </RouterLink>
                </p>
              </div>
            </Panel>

            <div class="cu__layout">
              <ClientUpdateFields
                v-model="form"
                :errors="errors"
                :show-errors="showErrors"
                :locked="locked"
                :versions-locked="versionsLocked"
              />

              <div class="cu__side">
                <Panel title="What a blocked player sees">
                  <div class="cu__sample">
                    <FormField v-slot="{ id }" label="Platform">
                      <SelectInput
                        :id="id"
                        :model-value="sample.platform"
                        data-testid="cu-sample-platform"
                        @update:model-value="sample = { ...sample, platform: $event }"
                      >
                        <option
                          v-for="platform in platformsForSample"
                          :key="platform"
                          :value="platform"
                        >
                          {{ platform }}
                        </option>
                      </SelectInput>
                    </FormField>
                    <FormField v-slot="{ id }" label="Their build">
                      <TextInput
                        :id="id"
                        :model-value="sample.version"
                        placeholder="1.3.0"
                        data-testid="cu-sample-version"
                        @update:model-value="sample = { ...sample, version: $event }"
                      />
                    </FormField>
                    <FormField v-slot="{ id }" label="Launcher">
                      <SelectInput
                        :id="id"
                        :model-value="sample.launcher"
                        @update:model-value="sample = { ...sample, launcher: $event }"
                      >
                        <option value="">not sent</option>
                        <option v-for="launcher in LAUNCHERS" :key="launcher" :value="launcher">
                          {{ launcher }}
                        </option>
                      </SelectInput>
                    </FormField>
                    <FormField v-slot="{ id }" label="Language">
                      <TextInput
                        :id="id"
                        :model-value="sample.locale"
                        placeholder="ja-JP,ja;q=0.9"
                        data-testid="cu-sample-locale"
                        @update:model-value="sample = { ...sample, locale: $event }"
                      />
                    </FormField>
                  </div>

                  <p v-if="!valid" class="cu__note" data-testid="cu-preview-invalid">
                    Fix the highlighted fields to see the preview.
                  </p>
                  <p
                    v-else-if="preview.status === 'loading'"
                    class="cu__note"
                    aria-live="polite"
                    data-testid="cu-preview-loading"
                  >
                    Rendering the preview...
                  </p>
                  <p
                    v-else-if="preview.status === 'refused'"
                    class="cu__refused"
                    role="alert"
                    data-testid="cu-preview-refused"
                  >
                    {{ preview.refusal?.summary }}
                  </p>
                  <template v-else-if="preview.status === 'ready'">
                    <BlockedClientCard v-if="card !== null" :card="card" />
                    <div v-else class="cu__allowed" data-testid="cu-preview-allowed">
                      <StatusBadge status="ok">not blocked</StatusBadge>
                      <p class="cu__note">
                        A client like this one meets the minimum for {{ sample.platform }} and is
                        let through. Try a lower build to see the card.
                      </p>
                    </div>
                  </template>
                </Panel>

                <Panel v-if="canWrite" title="Publish">
                  <ul v-if="changeLines.length > 0" class="cu__changes" data-testid="cu-changes">
                    <li v-for="line in changeLines" :key="line">{{ line }}</li>
                  </ul>
                  <p v-if="errors['client_update']" class="cu__refused" role="alert">
                    {{ errors['client_update'] }}
                  </p>
                  <FormField
                    v-slot="{ id, describedBy }"
                    label="Note for the audit trail"
                    hint="Why this changed. It becomes the release's message."
                  >
                    <TextInput
                      :id="id"
                      v-model="note"
                      :disabled="locked"
                      :aria-describedby="describedBy"
                      data-testid="cu-note"
                    />
                  </FormField>
                  <p v-if="publishHint" class="cu__note" data-testid="cu-publish-hint">
                    {{ publishHint }}
                  </p>
                  <div class="cu__row cu__row--end">
                    <IonButton
                      fill="clear"
                      color="medium"
                      :disabled="!dirty || publishing"
                      data-testid="cu-discard"
                      @click="discard"
                    >
                      Discard changes
                    </IonButton>
                    <IonButton
                      :disabled="!canPublish"
                      data-testid="cu-publish"
                      @click="askToPublish"
                    >
                      {{ publishing ? 'Publishing...' : 'Publish' }}
                    </IonButton>
                  </div>
                  <div v-if="isAdmin && hasGate" class="cu__row cu__row--end">
                    <IonButton
                      fill="outline"
                      color="danger"
                      size="small"
                      data-testid="cu-remove"
                      @click="removeOpen = true"
                    >
                      Remove the client update
                    </IonButton>
                  </div>
                </Panel>

                <Panel v-if="previous !== null" title="Roll back">
                  <p class="cu__note">
                    Release {{ previous.releaseId }} came before this one: “{{
                      previous.message || 'no message'
                    }}”. {{ restoreSummary }}
                  </p>
                  <p class="cu__warning">
                    A rollback moves the whole channel back to that release, content and packs
                    included, not only this client update.
                  </p>
                  <p v-if="!isAdmin" class="cu__note">Rolling back needs the admin role.</p>
                  <div class="cu__row cu__row--end">
                    <IonButton
                      fill="outline"
                      color="danger"
                      :disabled="!canRollback"
                      data-testid="cu-rollback"
                      @click="rollbackOpen = true"
                    >
                      Roll back to release {{ previous.releaseId }}
                    </IonButton>
                  </div>
                </Panel>
              </div>
            </div>
          </div>
        </ViewState>
      </div>
    </IonContent>

    <ConfirmActionDialog
      :is-open="pendingChannel !== null"
      title="Discard your edits?"
      :message="`You have unsaved edits to the ${channel} client update. Switching to ${pendingChannel ?? ''} discards them.`"
      confirm-label="Discard and switch"
      danger
      confirm-test-id="cu-confirm-switch"
      @confirm="goToChannel(pendingChannel ?? channel)"
      @cancel="pendingChannel = null"
    />
    <ConfirmActionDialog
      :is-open="confirmOpen"
      title="Publish this client update?"
      :message="confirmMessage"
      confirm-label="Publish"
      :danger="raises"
      :pending="publishing"
      :require-text="requireText"
      confirm-test-id="cu-confirm-publish"
      @confirm="send(block)"
      @cancel="confirmOpen = false"
    />
    <ConfirmActionDialog
      :is-open="removeOpen"
      title="Remove the client update?"
      :message="`This republishes ${channel} release ${head?.releaseId ?? ''} with no client update. Players are then gated only by the release's own minimum.`"
      confirm-label="Remove"
      danger
      :pending="publishing"
      :require-text="onLive(channel) ? 'live' : undefined"
      confirm-test-id="cu-confirm-remove"
      @confirm="send(null)"
      @cancel="removeOpen = false"
    />
    <ConfirmActionDialog
      :is-open="rollbackOpen"
      :title="`Roll ${channel} back to release ${previous?.releaseId ?? ''}?`"
      :message="`The whole channel returns to release ${previous?.releaseId ?? ''}: its content, its packs and its client update. ${restoreSummary}`"
      confirm-label="Roll back"
      danger
      :pending="rolling"
      :require-text="onLive(channel) ? 'live' : undefined"
      confirm-test-id="cu-confirm-rollback"
      @confirm="rollBack"
      @cancel="rollbackOpen = false"
    />
  </IonPage>
</template>

<style scoped>
.cu {
  display: grid;
  gap: var(--ds-space-4);
}

.cu__layout {
  align-items: start;
  display: grid;
  gap: var(--ds-space-4);
  grid-template-columns: minmax(0, 1fr);
}

@media (min-width: 1100px) {
  .cu__layout {
    grid-template-columns: minmax(0, 1fr) minmax(18rem, 26rem);
  }

  .cu__side {
    position: sticky;
    top: var(--ds-space-4);
  }
}

.cu__side {
  display: grid;
  gap: var(--ds-space-4);
}

.cu__row {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
}

.cu__row--end {
  justify-content: flex-end;
  margin-top: var(--ds-space-2);
}

.cu__sample {
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 9rem), 1fr));
  margin-bottom: var(--ds-space-3);
}

.cu__note {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-2) 0 0;
}

.cu__warning {
  background: var(--ds-warn-soft);
  border: 1px solid var(--ds-warn);
  border-radius: var(--ds-radius-md);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-2) 0;
  padding: var(--ds-space-2) var(--ds-space-3);
}

.cu__refused {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-2) 0;
}

.cu__stale,
.cu__published {
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-md);
  margin-top: var(--ds-space-3);
  padding: var(--ds-space-2) var(--ds-space-3);
}

.cu__stale {
  background: var(--ds-warn-soft);
  border-color: var(--ds-warn);
}

.cu__published {
  background: var(--ds-ok-soft);
  border-color: var(--ds-ok);
}

.cu__stale p,
.cu__published p {
  margin: 0 0 var(--ds-space-1);
}

.cu__links {
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-4);
}

.cu__changes {
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-3);
  padding-left: var(--ds-space-4);
}
</style>
