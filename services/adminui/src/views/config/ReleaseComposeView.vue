<script setup lang="ts">
import { useRouteParam } from '@/composables/useRouteParam'
import { IonContent, IonHeader, IonMenuButton, IonPage, IonSpinner, IonToolbar } from '@ionic/vue'
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'

import {
  createProposal,
  getApprovalChannels,
  getChannelHead,
  getReleaseSuggestion,
  isApprovalRequired,
  isRemovalsUnconfirmed,
  isStaleRelease,
  listNamespaces,
  listPacks,
  listVersions,
  publishRelease,
  rollbackRelease,
  type NamespaceSummary,
  type PackSummary,
  type Release,
  type ReleaseSuggestion,
} from '@/api/config'
import { ApiError } from '@/api/errors'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { hasRoleAtLeast } from '@/auth/roles'
import { Breadcrumbs, EmptyState, ErrorPanel, PageHeader, Panel } from '@/components/ui'
import ReleaseDiffPanel from '@/config/ReleaseDiffPanel.vue'
import ReleaseHelpDialog from '@/config/ReleaseHelpDialog.vue'
import {
  buildDraftManifests,
  buildPublishBody,
  headVersionSelection,
  newerSaved,
  gateMinimum,
  hasRemovals,
  headGate,
  isValidMinClientVersion,
  manifestsHaveChanges,
  releaseRemovals,
  removalSentences,
  selectedHeadPacks,
  type VersionSelection,
} from '@/config/releaseCompose'
import { proposesInsteadOfPublishing } from '@/config/proposals'
import { diffManifests, diffServerManifests } from '@/config/releaseDiff'
import {
  audienceSentence,
  channelLabel,
  releaseNotesText,
  reviewLines,
  undoSentence,
  useSuggestedField,
} from '@/config/releaseSuggest'
import StaleReleaseDialog from '@/config/StaleReleaseDialog.vue'
import { showToast } from '@/composables/useToast'
import { useSessionStore } from '@/stores/session'

/**
 * The release composer: one version per namespace (client and server) plus
 * packs, frozen into a channel's client and server manifests.
 *
 * The head is read first and its id remembered as `base_release_id`; the whole
 * point of that field is that Config refuses a publish whose base is no longer
 * the channel head, so a preview the reviewer saw is the thing that ships. The
 * preview diffs two would-be manifests built from the selections against the
 * head's two documents, and the server's hashes are never guessed: a namespace
 * whose version did not move keeps the head's hash so it reads unchanged, and a
 * moved one is already a change by version.
 *
 * Nothing starts blank. The release notes and the oldest allowed game version are
 * prefilled from `GET /releases/suggest` (the diff between the selection and the head),
 * stay editable, wear a "Suggested" mark until edited, and have a one-click reset. A
 * later suggestion follows a field the person has not touched and never overwrites one
 * they have. If the suggestion cannot be read the form falls back to a message built from
 * the preview and the head's own version, so it is still never empty.
 *
 * Publishing is two steps: "Review and publish" opens a plain-language summary (where,
 * who sees it, what changes, who can undo it) and only its own button publishes. On
 * `live` that summary also asks for the channel name typed, because publishing to
 * players is the one thing a stray click must not do; dev and staging ask for nothing.
 * After a publish the page stays and offers "Undo this release" and "Copy release notes".
 *
 * A release is a whole snapshot, so what it leaves out players lose. The head is read
 * with its manifests (`include=manifests`); a head that comes without them stops the
 * page instead of reading as "carries nothing", because a selection built on that drops
 * every pack. The head's update gate is carried forward unchanged unless the person
 * unticks it, and while it is kept the minimum is the gate's. A release that removes
 * every pack of the head, or its gate, says so in the review and asks for the channel
 * name typed before it is sent with `confirm_removals`; Config refuses it otherwise.
 *
 * `live` is special twice over. The route refuses non-admins, and the page says
 * so plainly rather than rendering a form nobody may submit.
 *
 * Where a deployment routes live_ops through approval (CONFIG_APPROVAL_CHANNELS,
 * learned from `GET /proposals`), a live_ops session composes the same release but
 * the button reads "Propose change" and sends the same body to `POST /proposals`;
 * an admin reviews it on the Review page. That is not a publish to players, so it
 * asks for no typed word, and a live_ops session may compose for a listed `live`.
 */

const router = useRouter()
const session = useSessionStore()

const channel = useRouteParam('channel')

const loading = ref(true)
const failure = ref<FailureMessage | null>(null)
const head = ref<Release | null>(null)
const namespaces = ref<NamespaceSummary[]>([])
const packs = ref<PackSummary[]>([])
const versionOptions = ref<Record<string, number[]>>({})

const versionSelection = ref<VersionSelection>({})
const selectedPackShas = ref<string[]>([])
const messageField = useSuggestedField()
const minField = useSuggestedField()
const message = messageField.value
const minClientVersion = minField.value
const liveConfirm = ref('')
/** Keep the head's update gate in the release; unticking it is a removal. */
const keepGate = ref(true)
/** The channel name typed to confirm a release that removes content or the gate. */
const removalConfirm = ref('')
/** Channels where this session proposes instead of publishing; empty until read. */
const approvalChannels = ref<string[]>([])

const suggestion = ref<ReleaseSuggestion | null>(null)
const suggestFailed = ref(false)
const reviewing = ref(false)
const helpOpen = ref(false)
const reviewHeading = ref<HTMLElement | null>(null)
const successHeading = ref<HTMLElement | null>(null)

const publishing = ref(false)
const publishError = ref<string | null>(null)
const stale = ref<{ from: number; to: number } | null>(null)

/** Set once a direct publish succeeded: the page then offers undo and copy. */
const published = ref<{ release: Release; baseId: number } | null>(null)
const undo = ref<'idle' | 'confirm' | 'working' | 'done'>('idle')
const undoError = ref<string | null>(null)

const isLive = computed(() => channel.value === 'live')
const isAdmin = computed(
  () => session.status === 'authenticated' && hasRoleAtLeast(session.roles, 'admin'),
)
/** A live_ops session on a channel that needs approval writes a proposal, not a release. */
const proposeMode = computed(() =>
  proposesInsteadOfPublishing(session.roles, channel.value, approvalChannels.value),
)
/**
 * Live publishing is admin-only; a live_ops session that reaches the URL is refused
 * here, unless live is a channel it proposes to.
 */
const liveDenied = computed(() => isLive.value && !isAdmin.value && !proposeMode.value)
/** Only a real publish to live asks for the word; a proposal changes nothing yet. */
const needsLiveWord = computed(() => isLive.value && !proposeMode.value)
const label = computed(() => channelLabel(channel.value))

const clientNamespaces = computed(() =>
  namespaces.value.filter((entry) => entry.audience === 'client'),
)
const serverNamespaces = computed(() =>
  namespaces.value.filter((entry) => entry.audience === 'server'),
)

const gate = computed(() => headGate(head.value))
const gateMin = computed(() => gateMinimum(gate.value))
/** The release keeps the head's gate, so its minimum is the gate's and not editable here. */
const gateKept = computed(() => gate.value !== null && keepGate.value && gateMin.value !== '')
/** The minimum the release would send. */
const effectiveMin = computed(() => (gateKept.value ? gateMin.value : minClientVersion.value))

const removals = computed(() => releaseRemovals(head.value, selectedPackShas.value, keepGate.value))
const removing = computed(() => hasRemovals(removals.value))
const removalLines = computed(() => removalSentences(removals.value))
const removalConfirmValid = computed(
  () => !removing.value || removalConfirm.value === channel.value,
)

const drafts = computed(() =>
  buildDraftManifests(
    channel.value,
    head.value,
    {
      versions: versionSelection.value,
      packShas: selectedPackShas.value,
      minClientVersion: effectiveMin.value,
    },
    packs.value,
    namespaces.value,
  ),
)

const diffs = computed(() =>
  head.value === null
    ? null
    : {
        client: diffManifests(head.value.manifest, drafts.value.client),
        // A pre-feature head has no server document; the empty base makes every
        // selected server namespace read as added, which is the honest outcome.
        server: diffServerManifests(head.value.serverManifest, drafts.value.server),
      },
)

const nothingToChange = computed(
  () => diffs.value === null || !manifestsHaveChanges(diffs.value.client, diffs.value.server),
)
const minValid = computed(() => isValidMinClientVersion(effectiveMin.value))
const messageValid = computed(() => message.value.trim() !== '')
const liveConfirmValid = computed(() => !needsLiveWord.value || liveConfirm.value === channel.value)

const versionArray = computed(() =>
  Object.entries(versionSelection.value)
    .filter((entry): entry is [string, number] => entry[1] !== null)
    .map(([namespace, version]) => ({ namespace, version })),
)

/** Everything the form needs before the review step may open. */
const canReview = computed(
  () =>
    !loading.value &&
    failure.value === null &&
    !liveDenied.value &&
    head.value !== null &&
    !publishing.value &&
    minValid.value &&
    messageValid.value &&
    !nothingToChange.value,
)

const canPublish = computed(
  () => canReview.value && reviewing.value && liveConfirmValid.value && removalConfirmValid.value,
)

const summaryLines = computed(() => reviewLines(suggestion.value))
const warnings = computed(() => suggestion.value?.warnings ?? [])

/** Why the review button is disabled, said as the next thing to do. */
const reviewBlocker = computed(() => {
  if (nothingToChange.value)
    return 'Nothing would change yet. Pick a different version or pack to continue.'
  if (!messageValid.value) return 'Add a short description of the release to continue.'
  if (!minValid.value) return 'Fix the oldest allowed game version (for example 1.4.0) to continue.'
  return ''
})

/** The message when Config could not suggest one: built from the preview, never empty. */
function fallbackMessage(): string {
  const names = [
    ...(diffs.value?.client.namespaces ?? []),
    ...(diffs.value?.server.namespaces ?? []),
  ]
    .filter((entry) => entry.status !== 'unchanged')
    .map((entry) => entry.namespace)
  if (names.length === 0) return `Update ${channel.value} release`
  const shown = names.slice(0, 3).join(', ')
  return names.length > 3 ? `Update ${shown} and ${names.length - 3} more` : `Update ${shown}`
}

let suggestTimer: ReturnType<typeof setTimeout> | undefined
let suggestSeq = 0
let lastSuggestKey = ''

function suggestKey(): string {
  return JSON.stringify([
    channel.value,
    versionSelection.value,
    selectedPackShas.value,
    minField.isEdited.value ? minClientVersion.value : '',
  ])
}

/** Ask Config for the suggestion that matches the form now, and apply it to untouched fields. */
async function fetchSuggestion(): Promise<void> {
  if (head.value === null) return
  const seq = ++suggestSeq
  lastSuggestKey = suggestKey()
  try {
    const next = await getReleaseSuggestion(channel.value, {
      versions: versionSelection.value,
      packShas: selectedPackShas.value,
      minClientVersion: minField.isEdited.value ? minClientVersion.value.trim() : undefined,
    })
    if (seq !== suggestSeq) return
    suggestion.value = next
    suggestFailed.value = false
    messageField.apply(next.message)
    minField.apply(next.nextVersion)
  } catch {
    if (seq !== suggestSeq || head.value === null) return
    suggestion.value = null
    suggestFailed.value = true
    messageField.apply(fallbackMessage())
    minField.apply(head.value.manifest.minClientVersion)
  }
}

/** Re-suggest shortly after the selection stops changing. */
function scheduleSuggestion(): void {
  clearTimeout(suggestTimer)
  if (loading.value || head.value === null || suggestKey() === lastSuggestKey) return
  suggestTimer = setTimeout(() => void fetchSuggestion(), 400)
}

watch([versionSelection, selectedPackShas, minClientVersion], scheduleSuggestion)

// Any edit puts the person back in the form: a review that no longer matches is closed.
watch([versionSelection, selectedPackShas, minClientVersion, message, keepGate], () => {
  if (reviewing.value && !publishing.value) closeReview()
})

onBeforeUnmount(() => clearTimeout(suggestTimer))

/** The head's numeric id, kept after a `to` could not be read out of the refusal. */
function currentHeadId(): number {
  return head.value?.releaseId ?? 0
}

function setVersion(namespace: string, event: Event): void {
  const raw = (event.target as HTMLSelectElement).value
  versionSelection.value = {
    ...versionSelection.value,
    [namespace]: raw === '' ? null : Number(raw),
  }
}

/** Takes a namespace to its newest saved version (the row's "use it"). */
function useNewest(namespace: string): void {
  const newest = versionOptions.value[namespace]?.[0]
  if (newest === undefined) return
  versionSelection.value = { ...versionSelection.value, [namespace]: newest }
}

function togglePack(sha256: string, event: Event): void {
  const checked = (event.target as HTMLInputElement).checked
  selectedPackShas.value = checked
    ? [...selectedPackShas.value, sha256]
    : selectedPackShas.value.filter((value) => value !== sha256)
}

async function openReview(): Promise<void> {
  if (!canReview.value) return
  reviewing.value = true
  publishError.value = null
  await nextTick()
  reviewHeading.value?.focus()
  reviewHeading.value?.scrollIntoView?.({ block: 'start', behavior: 'smooth' })
}

function closeReview(): void {
  reviewing.value = false
  liveConfirm.value = ''
  removalConfirm.value = ''
}

/**
 * A head row without its manifest says nothing about what the channel serves. Building
 * on it would publish a release with no packs and no gate, so the page stops instead.
 */
function refuseHeadWithoutManifest(release: Release | null): boolean {
  if (release === null || release.manifestMissing !== true) return false
  failure.value = {
    summary: `Could not read what ${channel.value} serves now`,
    detail: `Config sent release ${release.releaseId} without its contents, so a release composed here would remove every content pack and the update gate. Publishing is turned off. Update Config, then try again.`,
    reference: null,
  }
  return true
}

async function load(): Promise<void> {
  // Ionic keeps this view mounted while the route moves on. A navigation out of
  // the composer (to /config/releases, which has no :channel) leaves the
  // computed channel empty, and the watch below would otherwise fire a request
  // for channel "" before the view goes away.
  if (channel.value === '') {
    loading.value = false
    return
  }
  loading.value = true
  failure.value = null
  published.value = null
  undo.value = 'idle'
  undoError.value = null
  reviewing.value = false
  liveConfirm.value = ''
  removalConfirm.value = ''
  keepGate.value = true
  // Only a live_ops session can be routed through approval, and an unreadable list
  // means "none": the server still refuses a direct publish it must not allow.
  if (!isAdmin.value) {
    try {
      approvalChannels.value = await getApprovalChannels()
    } catch {
      approvalChannels.value = []
    }
  }
  if (liveDenied.value) {
    loading.value = false
    return
  }
  try {
    const [headInfo, namespaceList, packList] = await Promise.all([
      getChannelHead(channel.value),
      listNamespaces(),
      listPacks(),
    ])
    if (refuseHeadWithoutManifest(headInfo.release)) return
    head.value = headInfo.release
    namespaces.value = namespaceList
    packs.value = packList

    const entries = await Promise.all(
      namespaceList.map(async (entry): Promise<[string, number[]]> => {
        try {
          const page = await listVersions(entry.name, { limit: 50 })
          return [entry.name, page.versions.map((version) => version.version)]
        } catch {
          // A namespace whose history could not be read is offered as "no
          // version yet" rather than failing the whole page.
          return [entry.name, []]
        }
      }),
    )
    versionOptions.value = Object.fromEntries(entries)
    versionSelection.value = headVersionSelection(
      headInfo.release,
      namespaceList,
      versionOptions.value,
    )
    selectedPackShas.value = selectedHeadPacks(headInfo.release, packList)
    // A fresh form: nothing typed yet, so the suggestion fills both fields.
    message.value = ''
    messageField.suggestion.value = ''
    minClientVersion.value = ''
    minField.suggestion.value = ''
    minField.apply(headInfo.release?.manifest.minClientVersion ?? '')
    publishError.value = null
    stale.value = null
    suggestion.value = null
    if (headInfo.release !== null) await fetchSuggestion()
  } catch (error) {
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
}

/** The `A → B` of Config's stale refusal, when it is spelled the way it documents. */
function movedTo(error: unknown): number | null {
  const text = error instanceof Error ? error.message : ''
  const match = /from release \d+ to (\d+)/.exec(text)
  return match === null ? null : Number(match[1])
}

async function publish(): Promise<void> {
  if (!canPublish.value || head.value === null) return
  const baseId = head.value.releaseId
  publishing.value = true
  publishError.value = null
  try {
    const body = buildPublishBody({
      head: head.value,
      versions: versionArray.value,
      packShas: selectedPackShas.value,
      minClientVersion: effectiveMin.value,
      message: message.value,
      keepGate: keepGate.value,
      confirmRemovals: removing.value && removalConfirmValid.value,
    })
    if (proposeMode.value) {
      const proposal = await createProposal({
        kind: 'release',
        channel: channel.value,
        payload: body,
      })
      showToast('success', `Proposal ${proposal.id} sent for review`)
      await router.push('/config/proposals')
      return
    }
    const release = await publishRelease(channel.value, body)
    published.value = { release, baseId }
    undo.value = 'idle'
    undoError.value = null
    reviewing.value = false
    liveConfirm.value = ''
    await nextTick()
    successHeading.value?.focus()
    successHeading.value?.scrollIntoView?.({ block: 'start' })
  } catch (error) {
    if (isStaleRelease(error)) {
      let to = movedTo(error)
      if (to === null) {
        try {
          to = (await getChannelHead(channel.value)).headReleaseId
        } catch {
          to = currentHeadId()
        }
      }
      stale.value = { from: baseId, to }
    } else if (isRemovalsUnconfirmed(error)) {
      publishError.value = `${describeFailure(error).summary} Nothing was published. Reload the page to see what ${label.value} serves now, then review again.`
    } else if (isApprovalRequired(error)) {
      publishError.value =
        'This channel needs an administrator to approve changes. Reload the page to send the change for approval instead.'
    } else if (
      error instanceof ApiError &&
      (error.code === 'validation_failed' || error.code === 'not_found')
    ) {
      publishError.value = `${error.message}. Fix that field and press Review and publish again.`
    } else {
      publishError.value = `${describeFailure(error).summary} Nothing was published; try again in a moment.`
    }
  } finally {
    publishing.value = false
  }
}

/** The notes after a publish, for the clipboard and the read-only box. */
const releaseNotes = computed(() =>
  published.value === null
    ? ''
    : releaseNotesText({
        channel: channel.value,
        releaseId: published.value.release.releaseId,
        message: published.value.release.message,
        minClientVersion: published.value.release.minClientVersion,
        publishedBy: published.value.release.createdBy,
        at: published.value.release.createdAt,
      }),
)

async function copyNotes(): Promise<void> {
  try {
    await navigator.clipboard.writeText(releaseNotes.value)
    showToast('success', 'Release notes copied')
  } catch {
    showToast('warn', 'Could not copy automatically. Select the notes below and copy them.')
  }
}

async function undoRelease(): Promise<void> {
  const done = published.value
  if (done === null) return
  if (undo.value === 'idle') {
    undo.value = 'confirm'
    return
  }
  undo.value = 'working'
  undoError.value = null
  try {
    await rollbackRelease(channel.value, {
      release_id: done.baseId,
      base_release_id: done.release.releaseId,
    })
    undo.value = 'done'
    showToast('success', `Undone: ${label.value} is back on release ${done.baseId}`)
  } catch (error) {
    undo.value = 'idle'
    undoError.value = isStaleRelease(error)
      ? 'Someone published after you, so this release is no longer the latest. Open Release history to choose what to go back to.'
      : `${describeFailure(error).summary} The release was not undone; try again, or use Release history.`
  }
}

function viewRelease(): void {
  if (published.value === null) return
  void router.push(
    `/config/releases/${encodeURIComponent(channel.value)}/${published.value.release.releaseId}`,
  )
}

/** Reload the new head, keeping the selections; the preview recomputes against it. */
async function reviewHead(): Promise<void> {
  stale.value = null
  try {
    const info = await getChannelHead(channel.value)
    if (refuseHeadWithoutManifest(info.release)) return
    head.value = info.release
    versionSelection.value = { ...versionSelection.value }
    await fetchSuggestion()
  } catch (error) {
    publishError.value = describeFailure(error).summary
  }
}

watch(channel, () => {
  if (liveDenied.value) return
  void load()
})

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
      <div class="ds-page" data-testid="release-compose-page">
        <PageHeader :title="`Compose ${channel} release`">
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <button
              type="button"
              class="compose__help-btn"
              aria-haspopup="dialog"
              data-testid="compose-help"
              @click="helpOpen = true"
            >
              What does this do?
            </button>
          </template>
        </PageHeader>

        <ErrorPanel
          v-if="liveDenied"
          message="Publishing to live is restricted to administrators."
          detail="A live release reaches players. Ask an admin to publish it, or compose for dev or staging."
          data-testid="compose-live-denied"
        />

        <div v-else-if="loading" class="compose__busy">
          <IonSpinner name="dots" />
          <p>Loading the {{ channel }} head...</p>
        </div>

        <ErrorPanel
          v-else-if="failure !== null"
          :message="failure.summary"
          :detail="failure.detail"
          :request-id="failure.reference"
          retry-label="Try again"
          @retry="load"
        />

        <EmptyState
          v-else-if="head === null"
          title="This channel has no releases yet"
          detail="There is no earlier release to build on, so there is nothing to compose here yet. Publish the first release to dev, then promote it."
        />

        <template v-else-if="published !== null">
          <section
            class="compose__success"
            role="status"
            aria-live="polite"
            data-testid="compose-success"
          >
            <h2 ref="successHeading" tabindex="-1" class="compose__success-title">
              <template v-if="undo === 'done'">
                Release {{ published.release.releaseId }} was undone
              </template>
              <template v-else>
                Release {{ published.release.releaseId }} is published to {{ label }}
              </template>
            </h2>
            <p v-if="undo === 'done'" data-testid="compose-undone">
              {{ label }} is back on release {{ published.baseId }}. Release
              {{ published.release.releaseId }} stays in Release history.
            </p>
            <p v-else>{{ audienceSentence(channel) }}</p>

            <div class="compose__success-actions">
              <button
                v-if="isAdmin && undo !== 'done'"
                type="button"
                class="compose__btn compose__btn--danger"
                :disabled="undo === 'working'"
                data-testid="compose-undo"
                @click="undoRelease"
              >
                <IonSpinner v-if="undo === 'working'" name="dots" />
                <span v-else-if="undo === 'confirm'">
                  Confirm: put {{ label }} back on release {{ published.baseId }}
                </span>
                <span v-else>Undo this release</span>
              </button>
              <button
                v-if="undo === 'confirm'"
                type="button"
                class="compose__btn"
                data-testid="compose-undo-cancel"
                @click="undo = 'idle'"
              >
                Keep it
              </button>
              <button
                type="button"
                class="compose__btn"
                data-testid="compose-copy-notes"
                @click="copyNotes"
              >
                Copy release notes
              </button>
              <button
                type="button"
                class="compose__btn"
                data-testid="compose-view-release"
                @click="viewRelease"
              >
                View release
              </button>
              <button
                type="button"
                class="compose__btn"
                data-testid="compose-another"
                @click="load"
              >
                Start another release
              </button>
            </div>
            <p v-if="!isAdmin" class="compose__hint" data-testid="compose-undo-note">
              {{ undoSentence(channel, false) }}
            </p>
            <p
              v-if="undoError !== null"
              class="compose__error"
              role="alert"
              data-testid="compose-undo-error"
            >
              {{ undoError }}
            </p>
            <label class="compose__notes-label" for="compose-notes">Release notes</label>
            <textarea
              id="compose-notes"
              class="compose__input compose__message"
              rows="5"
              readonly
              :value="releaseNotes"
              data-testid="compose-notes"
            />
          </section>
        </template>

        <template v-else>
          <p
            class="compose__env"
            :class="{ 'compose__env--live': isLive }"
            data-testid="compose-env"
          >
            Publishing to <strong>{{ label }}</strong
            >. {{ audienceSentence(channel) }}
          </p>

          <Panel title="What this channel has now">
            <dl class="compose__meta">
              <dt title="The release number the channel serves right now.">Current release</dt>
              <dd>{{ head.releaseId }}</dd>
              <dt title="Players on a game build older than this are asked to update.">
                Oldest allowed game version
              </dt>
              <dd>{{ head.manifest.minClientVersion }}</dd>
              <dt title="Config refuses your publish if someone else publishes first.">
                Building on release
              </dt>
              <dd>{{ head.releaseId }}</dd>
            </dl>
          </Panel>

          <Panel title="Settings to include" class="compose__panel">
            <p class="compose__hint">
              Each group of settings (a namespace) starts at the version {{ channel }} has now, so
              nothing changes until you pick it. A newer saved version is offered beside it.
            </p>
            <div
              v-for="entry in clientNamespaces"
              :key="entry.name"
              class="compose__row"
              data-testid="compose-namespace"
            >
              <span class="compose__name">{{ entry.name }}</span>

              <span
                v-if="(versionOptions[entry.name]?.length ?? 0) === 0"
                class="compose__grey"
                :data-testid="`compose-noversion-${entry.name}`"
              >
                no version yet
              </span>

              <select
                v-else
                class="compose__select"
                :aria-label="`Version for ${entry.name}`"
                :data-testid="`compose-version-${entry.name}`"
                :value="versionSelection[entry.name] ?? ''"
                @change="setVersion(entry.name, $event)"
              >
                <option value="">not included</option>
                <option
                  v-for="version in versionOptions[entry.name]"
                  :key="version"
                  :value="version"
                >
                  v{{ version }}
                </option>
              </select>
              <button
                v-if="
                  newerSaved(versionSelection[entry.name] ?? null, versionOptions[entry.name]) !==
                  null
                "
                type="button"
                class="compose__newer"
                :data-testid="`compose-newer-${entry.name}`"
                @click="useNewest(entry.name)"
              >
                v{{
                  newerSaved(versionSelection[entry.name] ?? null, versionOptions[entry.name])
                }}
                saved, not on {{ channel }}: use it
              </button>
            </div>

            <div
              v-if="serverNamespaces.length > 0"
              class="compose__server-group"
              data-testid="compose-server-group"
            >
              <h3 class="compose__subheading">Server namespaces</h3>
              <p class="compose__hint">sent to game servers and Session only, never to clients</p>
              <div
                v-for="entry in serverNamespaces"
                :key="entry.name"
                class="compose__row"
                data-testid="compose-namespace"
              >
                <span class="compose__name">{{ entry.name }}</span>

                <span
                  v-if="(versionOptions[entry.name]?.length ?? 0) === 0"
                  class="compose__grey"
                  :data-testid="`compose-noversion-${entry.name}`"
                >
                  no version yet
                </span>

                <select
                  v-else
                  class="compose__select"
                  :aria-label="`Version for ${entry.name}`"
                  :data-testid="`compose-version-${entry.name}`"
                  :value="versionSelection[entry.name] ?? ''"
                  @change="setVersion(entry.name, $event)"
                >
                  <option value="">not included</option>
                  <option
                    v-for="version in versionOptions[entry.name]"
                    :key="version"
                    :value="version"
                  >
                    v{{ version }}
                  </option>
                </select>
                <button
                  v-if="
                    newerSaved(versionSelection[entry.name] ?? null, versionOptions[entry.name]) !==
                    null
                  "
                  type="button"
                  class="compose__newer"
                  :data-testid="`compose-newer-${entry.name}`"
                  @click="useNewest(entry.name)"
                >
                  v{{
                    newerSaved(versionSelection[entry.name] ?? null, versionOptions[entry.name])
                  }}
                  saved, not on {{ channel }}: use it
                </button>
              </div>
            </div>
          </Panel>

          <Panel title="Content packs" class="compose__panel">
            <p v-if="packs.length === 0" class="compose__hint">No content packs are held yet.</p>
            <label
              v-for="pack in packs"
              :key="pack.sha256"
              class="compose__check"
              data-testid="compose-pack"
            >
              <input
                type="checkbox"
                :value="pack.sha256"
                :checked="selectedPackShas.includes(pack.sha256)"
                @change="togglePack(pack.sha256, $event)"
              />
              <span class="compose__pack-name">{{ pack.name }}</span>
              <code class="compose__sha" :title="pack.sha256">{{ pack.sha256.slice(0, 12) }}…</code>
            </label>
            <p
              v-if="removals.allPacks > 0"
              class="compose__hint compose__hint--danger"
              data-testid="compose-packs-removed"
            >
              No pack is checked, so this release removes every pack {{ label }} serves now.
              Players' games delete that content when they update.
            </p>
          </Panel>

          <Panel v-if="gate !== null" title="Update gate" class="compose__panel">
            <label class="compose__check" data-testid="compose-gate">
              <input v-model="keepGate" type="checkbox" data-testid="compose-gate-keep" />
              <span>Keep the update gate</span>
            </label>
            <p class="compose__hint">
              {{ label }} asks players on game builds older than {{ gateMin || 'its minimum' }} to
              update. The release keeps that as it is; change the gate itself on the Client update
              page.
            </p>
            <p
              v-if="removals.clientUpdate"
              class="compose__hint compose__hint--danger"
              data-testid="compose-gate-removed"
            >
              This release turns the update gate off: old game builds are no longer asked to update.
            </p>
          </Panel>

          <Panel title="Release notes" class="compose__panel">
            <div class="compose__field-head">
              <label for="compose-message" class="compose__label"
                >What changed (kept in Release history)</label
              >
              <span
                v-if="messageField.isSuggested.value"
                class="compose__chip"
                data-testid="compose-message-suggested"
                title="Written for you from what changed. Edit it freely."
                >Suggested</span
              >
              <button
                v-else-if="messageField.isEdited.value"
                type="button"
                class="compose__reset"
                data-testid="compose-message-reset"
                @click="messageField.reset"
              >
                Use suggestion
              </button>
            </div>
            <textarea
              id="compose-message"
              v-model="message"
              class="compose__input compose__message"
              rows="6"
              maxlength="500"
              aria-label="Release message"
              data-testid="compose-message"
              placeholder="What is in this release?"
            />
            <p v-if="suggestFailed" class="compose__hint" data-testid="compose-suggest-failed">
              The automatic summary was not available, so this is a simple one. Edit it to say what
              you are changing.
            </p>
            <p
              v-if="!messageValid"
              class="compose__hint compose__hint--danger"
              data-testid="compose-message-hint"
            >
              A message is required. Write a few words so teammates can tell this release apart
              later, or press Use suggestion.
            </p>

            <details class="compose__advanced" data-testid="compose-advanced">
              <summary>Advanced: oldest allowed game version</summary>
              <p class="compose__hint">
                Players on a game build older than this are asked to update. It is copied from what
                is live now; change it only when you mean to.
              </p>
              <div class="compose__field-head">
                <label for="compose-min-client" class="compose__label"
                  >Oldest allowed game version</label
                >
                <span
                  v-if="minField.isSuggested.value"
                  class="compose__chip"
                  data-testid="compose-min-suggested"
                  title="Copied from the current release."
                  >Suggested</span
                >
                <button
                  v-else-if="minField.isEdited.value"
                  type="button"
                  class="compose__reset"
                  data-testid="compose-min-reset"
                  @click="minField.reset"
                >
                  Use suggestion
                </button>
              </div>
              <p v-if="gateKept" class="compose__hint" data-testid="compose-min-gate">
                The update gate sets this to {{ gateMin }}. Change it on the Client update page.
              </p>
              <input
                id="compose-min-client"
                v-model="minClientVersion"
                :disabled="gateKept"
                class="compose__input"
                type="text"
                inputmode="decimal"
                aria-label="Minimum client version"
                data-testid="compose-min-client"
                placeholder="1.0.0"
              />
              <p
                v-if="!minValid"
                class="compose__hint compose__hint--danger"
                data-testid="compose-min-hint"
              >
                Use three numbers separated by dots, for example 1.4.0.
              </p>
            </details>
          </Panel>

          <Panel title="What would change" class="compose__panel">
            <p v-if="nothingToChange" class="compose__hint" data-testid="compose-nothing">
              Nothing would change. Pick a newer version of a group, or check a pack, to continue.
            </p>
            <template v-if="diffs !== null">
              <h3 class="compose__subheading">Client manifest</h3>
              <ReleaseDiffPanel :diff="diffs.client" />
              <div class="compose__preview-server" data-testid="compose-preview-server">
                <h3 class="compose__subheading">Server manifest</h3>
                <ReleaseDiffPanel :diff="diffs.server" />
              </div>
            </template>
          </Panel>

          <p v-if="proposeMode" class="compose__hint" data-testid="compose-propose-note">
            Changes to {{ channel }} need an admin's approval. This sends your selection to the
            Review page; nothing is published until an admin approves it.
          </p>

          <ul v-if="warnings.length > 0" class="compose__warnings" data-testid="compose-warnings">
            <li v-for="warning in warnings" :key="warning">{{ warning }}</li>
          </ul>

          <p
            v-if="publishError !== null"
            class="compose__error"
            role="alert"
            data-testid="compose-error"
          >
            {{ publishError }}
          </p>

          <section
            v-if="reviewing"
            class="compose__review"
            :class="{ 'compose__review--live': needsLiveWord }"
            aria-labelledby="compose-review-title"
            data-testid="compose-review"
            @keydown.esc="closeReview"
          >
            <h2
              id="compose-review-title"
              ref="reviewHeading"
              tabindex="-1"
              class="compose__review-title"
            >
              Review before {{ proposeMode ? 'sending for approval' : 'publishing' }}
            </h2>
            <dl class="compose__review-list">
              <dt>Where</dt>
              <dd data-testid="review-where">{{ label }}</dd>
              <dt>Who sees it</dt>
              <dd>
                {{
                  proposeMode
                    ? 'Nobody yet. An administrator reviews it first.'
                    : audienceSentence(channel)
                }}
              </dd>
              <dt>What changes</dt>
              <dd>
                <ul class="compose__review-changes" data-testid="review-changes">
                  <li v-for="line in summaryLines" :key="line">{{ line }}</li>
                  <li v-if="summaryLines.length === 0">
                    {{ message.split('\n')[0] }}
                  </li>
                </ul>
              </dd>
              <dt>Release notes</dt>
              <dd class="compose__review-message" data-testid="review-message">{{ message }}</dd>
              <dt>Oldest allowed game version</dt>
              <dd data-testid="review-min">{{ effectiveMin }}</dd>
              <dt>Who can undo it</dt>
              <dd>{{ undoSentence(channel, isAdmin) }}</dd>
            </dl>

            <div v-if="removing" class="compose__live" data-testid="compose-removal-gate">
              <p class="compose__live-title">This release takes away what players have</p>
              <ul class="compose__review-changes" data-testid="compose-removal-lines">
                <li v-for="line in removalLines" :key="line">{{ line }}</li>
              </ul>
              <label class="compose__live-label" for="compose-removal-confirm">
                Type <code>{{ channel }}</code> to confirm the removal
              </label>
              <input
                id="compose-removal-confirm"
                v-model="removalConfirm"
                class="compose__input"
                type="text"
                autocomplete="off"
                autocapitalize="off"
                spellcheck="false"
                :aria-label="`Type ${channel} to confirm the removal`"
                data-testid="compose-removal-confirm"
                :placeholder="`Type ${channel}`"
              />
            </div>

            <div v-if="needsLiveWord" class="compose__live" data-testid="compose-live-gate">
              <p class="compose__live-title">This publishes to real players</p>
              <label class="compose__live-label" for="compose-live-confirm">
                Type <code>{{ channel }}</code> to confirm
              </label>
              <input
                id="compose-live-confirm"
                v-model="liveConfirm"
                class="compose__input"
                type="text"
                autocomplete="off"
                autocapitalize="off"
                spellcheck="false"
                :aria-label="`Type ${channel} to confirm`"
                data-testid="compose-live-confirm"
                :placeholder="`Type ${channel}`"
                @keydown.enter.prevent="publish"
              />
            </div>

            <div class="compose__actions">
              <button
                type="button"
                class="compose__publish"
                :class="{ 'compose__publish--danger': needsLiveWord }"
                :disabled="!canPublish"
                data-testid="compose-publish"
                @click="publish"
              >
                <IonSpinner v-if="publishing" name="dots" />
                <span v-else>{{ proposeMode ? 'Propose change' : `Publish to ${label}` }}</span>
              </button>
              <button
                type="button"
                class="compose__btn"
                data-testid="compose-back"
                @click="closeReview"
              >
                Back to editing
              </button>
            </div>
          </section>

          <div v-else class="compose__actions">
            <button
              type="button"
              class="compose__publish"
              :disabled="!canReview"
              data-testid="compose-review-open"
              @click="openReview"
            >
              {{ proposeMode ? 'Review and propose' : 'Review and publish' }}
            </button>
            <p v-if="reviewBlocker !== ''" class="compose__hint" data-testid="compose-blocker">
              {{ reviewBlocker }}
            </p>
          </div>
        </template>
      </div>
    </IonContent>

    <ReleaseHelpDialog :open="helpOpen" @close="helpOpen = false" />

    <StaleReleaseDialog
      v-if="stale !== null"
      :is-open="true"
      :channel="channel"
      :from="stale.from"
      :to="stale.to"
      @review="reviewHead"
      @cancel="stale = null"
    />
  </IonPage>
</template>

<style scoped>
.compose__busy {
  align-items: center;
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
  padding-top: var(--ds-space-6);
}

.compose__help-btn {
  background: transparent;
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-accent);
  cursor: pointer;
  font: inherit;
  font-size: var(--ds-font-size-sm);
  min-height: 2.5rem;
  padding: var(--ds-space-1) var(--ds-space-3);
}

.compose__env {
  background: var(--ds-ok-soft);
  border: 1px solid var(--ds-ok);
  border-radius: var(--ds-radius-sm);
  margin: 0 0 var(--ds-space-4);
  padding: var(--ds-space-2) var(--ds-space-3);
}

.compose__env--live {
  background: var(--ds-danger-soft);
  border-color: var(--ds-danger);
  color: var(--ds-danger);
}

.compose__panel {
  margin-top: var(--ds-space-4);
}

.compose__meta {
  display: grid;
  gap: var(--ds-space-1) var(--ds-space-4);
  grid-template-columns: minmax(max-content, 14rem) 1fr;
  margin: 0;
}

.compose__meta dt {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.compose__meta dd {
  margin: 0;
}

.compose__hint {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-2);
}

.compose__hint--danger {
  color: var(--ds-danger);
}

.compose__subheading {
  color: var(--ds-text);
  font-size: var(--ds-font-size-md);
  margin: var(--ds-space-3) 0 var(--ds-space-1);
}

.compose__server-group {
  border-top: 1px solid var(--ds-border);
  margin-top: var(--ds-space-2);
  padding-top: var(--ds-space-1);
}

.compose__preview-server {
  margin-top: var(--ds-space-4);
}

.compose__row {
  align-items: center;
  border-top: 1px solid var(--ds-border);
  display: flex;
  gap: var(--ds-space-3);
  justify-content: space-between;
  padding: var(--ds-space-2) 0;
}

.compose__name {
  font-weight: 600;
  min-width: 0;
  overflow-wrap: anywhere;
}

.compose__grey {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  font-style: italic;
}

.compose__select,
.compose__input {
  background: var(--ds-surface);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text);
  font-family: inherit;
  font-size: var(--ds-font-size-sm);
  min-height: 2.5rem;
  padding: var(--ds-space-1) var(--ds-space-2);
}

.compose__select:focus-visible,
.compose__input:focus-visible {
  border-color: var(--ds-accent);
  outline: 2px solid var(--ds-accent);
  outline-offset: 1px;
}

.compose__check {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  min-height: 2.5rem;
  padding: var(--ds-space-1) 0;
}

.compose__pack-name {
  min-width: 0;
  overflow-wrap: anywhere;
}

.compose__sha {
  color: var(--ds-text-muted);
  font-family: var(--ds-font-mono);
  font-size: var(--ds-font-size-xs);
}

.compose__field-head {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  justify-content: space-between;
  margin-bottom: var(--ds-space-1);
}

.compose__label {
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
}

.compose__chip {
  background: var(--ds-accent-soft, var(--ds-neutral-soft));
  border-radius: 999px;
  color: var(--ds-accent);
  font-size: var(--ds-font-size-xs);
  font-weight: 600;
  padding: 0.125rem var(--ds-space-2);
}

.compose__reset {
  background: transparent;
  border: 0;
  color: var(--ds-accent);
  cursor: pointer;
  font: inherit;
  font-size: var(--ds-font-size-sm);
  min-height: 2.5rem;
  padding: 0 var(--ds-space-2);
  text-decoration: underline;
}

.compose__advanced {
  margin-top: var(--ds-space-3);
}

.compose__advanced summary {
  cursor: pointer;
  font-size: var(--ds-font-size-sm);
  min-height: 2.5rem;
  padding: var(--ds-space-2) 0;
}

.compose__warnings {
  background: var(--ds-warn-soft, var(--ds-neutral-soft));
  border: 1px solid var(--ds-warn, var(--ds-border));
  border-radius: var(--ds-radius-sm);
  margin: var(--ds-space-4) 0 0;
  padding: var(--ds-space-2) var(--ds-space-3) var(--ds-space-2) var(--ds-space-5);
}

.compose__error {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-danger);
  margin-top: var(--ds-space-4);
  padding: var(--ds-space-3);
}

.compose__review,
.compose__success {
  background: var(--ds-surface);
  border: 1px solid var(--ds-accent);
  border-radius: var(--ds-radius-md);
  margin-top: var(--ds-space-4);
  padding: var(--ds-space-4);
}

.compose__review--live {
  border-color: var(--ds-danger);
}

.compose__success {
  border-color: var(--ds-ok);
}

.compose__review-title,
.compose__success-title {
  font-size: var(--ds-font-size-lg);
  margin: 0 0 var(--ds-space-3);
}

.compose__review-title:focus,
.compose__success-title:focus {
  outline: none;
}

.compose__review-list {
  display: grid;
  gap: var(--ds-space-2) var(--ds-space-4);
  grid-template-columns: minmax(max-content, 12rem) minmax(0, 1fr);
  margin: 0;
}

.compose__review-list dt {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}

.compose__review-list dd {
  margin: 0;
  overflow-wrap: anywhere;
}

.compose__review-changes {
  margin: 0;
  padding-left: var(--ds-space-4);
}

.compose__review-message {
  white-space: pre-wrap;
}

.compose__live {
  background: var(--ds-danger-soft);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-md);
  color: var(--ds-danger);
  margin-top: var(--ds-space-4);
  padding: var(--ds-space-3);
}

.compose__live-title {
  font-weight: 600;
  margin: 0 0 var(--ds-space-2);
}

.compose__live-label {
  display: block;
  margin-bottom: var(--ds-space-1);
}

.compose__actions,
.compose__success-actions {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2) var(--ds-space-3);
  margin-top: var(--ds-space-4);
}

.compose__publish,
.compose__btn {
  align-items: center;
  background: var(--ds-surface);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text);
  cursor: pointer;
  display: inline-flex;
  font: inherit;
  font-size: var(--ds-font-size-sm);
  justify-content: center;
  min-height: 2.5rem;
  padding: var(--ds-space-2) var(--ds-space-4);
  text-align: center;
}

.compose__publish {
  background: var(--ds-accent);
  border-color: var(--ds-accent);
  color: var(--ds-accent-contrast);
  padding: var(--ds-space-2) var(--ds-space-5);
}

.compose__publish--danger,
.compose__btn--danger {
  background: var(--ds-danger);
  border-color: var(--ds-danger);
  color: var(--ds-danger-contrast);
}

.compose__publish:focus-visible,
.compose__btn:focus-visible,
.compose__reset:focus-visible,
.compose__help-btn:focus-visible {
  outline: 2px solid var(--ds-accent);
  outline-offset: 2px;
}

.compose__publish:disabled {
  cursor: default;
  opacity: 0.6;
}

.compose__notes-label {
  display: block;
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
  margin: var(--ds-space-4) 0 var(--ds-space-1);
}

/* The message is prose people write, so it takes the panel's width rather than
 * the narrow width of the version inputs it shares a class with. */
.compose__message {
  box-sizing: border-box;
  min-height: 5rem;
  resize: vertical;
  width: 100%;
}

@media (max-width: 30rem) {
  .compose__review-list,
  .compose__meta {
    grid-template-columns: minmax(0, 1fr);
  }

  .compose__review-list dd {
    margin-bottom: var(--ds-space-2);
  }
}
.compose__newer {
  background: var(--ds-accent-soft);
  border: 1px solid var(--ds-accent);
  border-radius: var(--ds-radius-sm, 6px);
  color: var(--ds-text);
  cursor: pointer;
  font-size: var(--ds-font-size-xs);
  padding: 2px var(--ds-space-2);
}
</style>
