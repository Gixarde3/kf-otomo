import type {
  NamespaceSummary,
  PackSummary,
  PublishReleaseInput,
  Release,
  ReleaseManifest,
  ReleaseNamespace,
} from '@/api/config'
import type { ManifestDiff } from '@/config/releaseDiff'

/**
 * The composer's state as data rather than as a component.
 *
 * A composed release is one version per namespace plus a set of packs and a
 * minimum client version. The interesting part is the would-be manifests that
 * the preview diffs against the channel head, and that is pure arithmetic over
 * the selections: a namespace dropped, a version moved, a pack unchecked. It
 * lives here so each combination can be pinned down with a literal selection
 * instead of through a mounted page.
 *
 * The hashes in a draft are the server's job. For a namespace whose selected
 * version is the head's, the head's hash is kept so an unchanged namespace reads
 * as unchanged; for anything else the version already differs, so a placeholder
 * hash changes nothing and is never sent. Packs carry their real hash because a
 * pack's identity IS the hash and the diff compares nothing else.
 */

/** One namespace's placement in a draft: a version number, or null for "not included". */
export type VersionSelection = Record<string, number | null>

export interface ComposeSelection {
  versions: VersionSelection
  /** The sha256 of every checked pack. */
  packShas: string[]
  minClientVersion: string
}

/**
 * Every namespace at its latest version, client and server alike.
 *
 * The composer hands the server service the whole selection and it sorts the
 * list by audience, so a server namespace is a candidate exactly like a client
 * one. A namespace with no versions is null, which the page renders as "not
 * included" and a disabled select.
 */
export function defaultVersionSelection(
  namespaces: readonly NamespaceSummary[],
  versionsByNamespace: Readonly<Record<string, readonly number[]>>,
): VersionSelection {
  const selection: VersionSelection = {}
  for (const namespace of namespaces) {
    selection[namespace.name] = versionsByNamespace[namespace.name]?.[0] ?? null
  }
  return selection
}

/**
 * The selection a release starts from: exactly what the channel's head carries. A namespace the
 * head ships starts at the head's version (client or server manifest), and one the head does not
 * ship starts "not included". Nothing changes until the person picks something, so a version saved
 * but never released, or a namespace live has never carried, can no longer ride along unnoticed
 * the way it did when every namespace started at its newest saved version.
 *
 * Without a head (a channel's first release) there is nothing to keep, and the newest saved
 * versions are the sensible start (defaultVersionSelection).
 */
export function headVersionSelection(
  head: Release | null,
  namespaces: readonly NamespaceSummary[],
  versionsByNamespace: Readonly<Record<string, readonly number[]>>,
): VersionSelection {
  if (head === null) return defaultVersionSelection(namespaces, versionsByNamespace)
  const selection: VersionSelection = {}
  for (const namespace of namespaces) {
    const shipped =
      head.manifest.config[namespace.name]?.version ??
      head.serverManifest?.config[namespace.name]?.version ??
      null
    selection[namespace.name] = shipped
  }
  return selection
}

/** The newest saved version of a namespace when it is newer than the one selected, else null. */
export function newerSaved(
  selected: number | null,
  versions: readonly number[] | undefined,
): number | null {
  const newest = versions?.[0]
  if (newest === undefined) return null
  return selected === null || newest > selected ? newest : null
}

/**
 * The head's packs that this deployment still holds, so the checklist can
 * pre-check them. A head pack that is not in the list cannot be re-selected and
 * the diff will report it removed, which is the honest outcome.
 */
export function selectedHeadPacks(head: Release | null, packs: readonly PackSummary[]): string[] {
  const available = new Set(packs.map((pack) => pack.sha256))
  return (head?.manifest.packs ?? [])
    .map((pack) => pack.sha256)
    .filter((sha256) => available.has(sha256))
}

/** The two draft manifests a selection composes: client namespaces + packs, server namespaces alone. */
export interface DraftManifests {
  client: ReleaseManifest
  server: ReleaseManifest
}

/**
 * The draft manifests the preview diffs, split by audience.
 *
 * The client document carries the client namespaces and the selected packs; the
 * server document carries the server namespaces and always an empty pack list.
 * The hashes are the server's job. For a namespace whose selected version is its
 * audience's head, the head's hash is kept so an unchanged namespace reads as
 * unchanged; for anything else the version already differs, so a placeholder hash
 * changes nothing and is never sent. Packs carry their real hash because a pack's
 * identity IS the hash and the diff compares nothing else.
 */
export function buildDraftManifests(
  channel: string,
  head: Release | null,
  selection: ComposeSelection,
  packs: readonly PackSummary[],
  namespaces: readonly NamespaceSummary[],
): DraftManifests {
  const audienceByName = new Map(namespaces.map((entry) => [entry.name, entry.audience]))
  const clientConfig: Record<string, ReleaseNamespace> = {}
  const serverConfig: Record<string, ReleaseNamespace> = {}

  for (const [namespace, version] of Object.entries(selection.versions)) {
    if (version === null) continue
    const server = audienceByName.get(namespace) === 'server'
    const before = server
      ? head?.serverManifest?.config[namespace]
      : head?.manifest.config[namespace]
    const entry =
      before !== undefined && before.version === version
        ? { version, sha256: before.sha256, size: before.size }
        : { version, sha256: '', size: 0 }
    if (server) serverConfig[namespace] = entry
    else clientConfig[namespace] = entry
  }

  const bySha = new Map(packs.map((pack) => [pack.sha256, pack]))
  const selectedPacks = selection.packShas
    .map((sha256) => bySha.get(sha256))
    .filter((pack): pack is PackSummary => pack !== undefined)
    .map((pack) => ({ name: pack.name, sha256: pack.sha256, size: pack.size }))

  const base = {
    format: 1,
    channel,
    releaseId: 0,
    createdAt: '',
    minClientVersion: selection.minClientVersion,
  }
  return {
    client: { ...base, config: clientConfig, packs: selectedPacks },
    server: { ...base, config: serverConfig, packs: [] },
  }
}

/** Whether a manifest diff carries anything at all. */
export function manifestHasChanges(diff: ManifestDiff): boolean {
  return (
    diff.namespaces.some((entry) => entry.status !== 'unchanged') ||
    diff.packs.length > 0 ||
    diff.minClientVersion.changed
  )
}

/** Whether either composed manifest carries anything: the publish gate asks about both. */
export function manifestsHaveChanges(client: ManifestDiff, server: ManifestDiff): boolean {
  return manifestHasChanges(client) || manifestHasChanges(server)
}

/** The §5 grammar for a minimum client version. */
export const MIN_CLIENT_VERSION_PATTERN = /^\d+\.\d+\.\d+$/

export function isValidMinClientVersion(value: string): boolean {
  return MIN_CLIENT_VERSION_PATTERN.test(value.trim())
}

/** The head's update gate (`client_update`), or null when it has none. */
export function headGate(head: Release | null): Record<string, unknown> | null {
  return head?.clientUpdate ?? null
}

/** A gate's default minimum version, which a release that keeps it must send. */
export function gateMinimum(gate: Record<string, unknown> | null): string {
  const min = gate?.min_version
  if (typeof min !== 'object' || min === null) return ''
  const value = (min as Record<string, unknown>).default
  return typeof value === 'string' ? value : ''
}

/**
 * What a release would take away that players cannot get back on their own. A release
 * is a whole snapshot: a pack it leaves out is deleted from every installed game, and a
 * gate it leaves out stops asking old builds to update.
 */
export interface ReleaseRemovals {
  /** How many packs go when the head has some and the release carries none; else 0. */
  allPacks: number
  /** The head has an update gate and the release would publish none. */
  clientUpdate: boolean
}

export function releaseRemovals(
  head: Release | null,
  packShas: readonly string[],
  keepGate: boolean,
): ReleaseRemovals {
  const headPacks = head?.manifest.packs.length ?? 0
  return {
    allPacks: headPacks > 0 && packShas.length === 0 ? headPacks : 0,
    clientUpdate: headGate(head) !== null && !keepGate,
  }
}

export function hasRemovals(removals: ReleaseRemovals): boolean {
  return removals.allPacks > 0 || removals.clientUpdate
}

/** The consequences, said plainly, for the confirmation the composer asks for. */
export function removalSentences(removals: ReleaseRemovals): string[] {
  const lines: string[] = []
  if (removals.allPacks > 0) {
    const packs =
      removals.allPacks === 1 ? '1 content pack' : `all ${removals.allPacks} content packs`
    lines.push(
      `Removes ${packs} the channel serves now. Games delete that content when they update, and any level or item that needs it stops loading.`,
    )
  }
  if (removals.clientUpdate) {
    lines.push(
      'Turns off the update gate. Players on old game builds are no longer asked to update.',
    )
  }
  return lines
}

export interface PublishBodyInput {
  head: Release
  versions: { namespace: string; version: number }[]
  packShas: readonly string[]
  minClientVersion: string
  message: string
  /** Keep the head's update gate (the default): it is sent unchanged. */
  keepGate: boolean
  /** The person typed the confirmation for the removals this release makes. */
  confirmRemovals: boolean
}

/**
 * The body a publish (or a release proposal) sends. The head's update gate is carried
 * forward unchanged unless the person chose to drop it, and while it is kept the minimum
 * is the gate's own, which Config insists on. `confirm_removals` goes only with a release
 * that removes something, and only once the person confirmed it.
 */
export function buildPublishBody(input: PublishBodyInput): PublishReleaseInput {
  const gate = input.keepGate ? headGate(input.head) : null
  const gateMin = gateMinimum(gate)
  const body: PublishReleaseInput = {
    base_release_id: input.head.releaseId,
    versions: input.versions,
    packs: input.packShas.map((sha256) => ({ sha256 })),
    min_client_version: gate !== null && gateMin !== '' ? gateMin : input.minClientVersion.trim(),
    message: input.message.trim(),
    client_update: gate,
  }
  if (
    input.confirmRemovals &&
    hasRemovals(releaseRemovals(input.head, input.packShas, input.keepGate))
  ) {
    body.confirm_removals = true
  }
  return body
}
