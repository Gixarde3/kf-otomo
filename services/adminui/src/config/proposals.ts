import type {
  Proposal,
  ProposalDetail,
  ProposalKind,
  ProposalStatus,
  ReleaseManifest,
} from '@/api/config'
import { hasRoleAtLeast } from '@/auth/roles'
import type { StatusKind } from '@/components/ui'
import { documentDiff, type DiffChange } from '@/config/diff'
import { diffManifests, diffServerManifests, type ManifestDiff } from '@/config/releaseDiff'

/**
 * The pure parts of the change-proposal screens: who proposes instead of
 * publishing, how a status reads, and the diffs a proposal's snapshot yields.
 * No component or request in here, so every rule is a plain unit test.
 */

/**
 * Does this session propose a change to `channel` instead of making it?
 *
 * Only a live_ops session that is not an admin does, and only on a channel the
 * deployment lists in CONFIG_APPROVAL_CHANNELS. An admin always publishes
 * directly (Config audits it), and a viewer can do neither, so for a viewer this
 * is false and the page's own role gate applies.
 */
export function proposesInsteadOfPublishing(
  roles: readonly string[],
  channel: string,
  approvalChannels: readonly string[],
): boolean {
  return (
    hasRoleAtLeast(roles, 'live_ops') &&
    !hasRoleAtLeast(roles, 'admin') &&
    approvalChannels.includes(channel)
  )
}

/**
 * Does this session propose a schema change instead of saving it?
 *
 * Saving a schema is an admin act. A live_ops session that is not an admin edits
 * the schema the same way and sends the result for an admin to approve; a viewer
 * can do neither.
 */
export function proposesSchemaChange(roles: readonly string[]): boolean {
  return hasRoleAtLeast(roles, 'live_ops') && !hasRoleAtLeast(roles, 'admin')
}

export const KIND_LABELS: Record<ProposalKind, string> = {
  release: 'Release',
  promote: 'Promote',
  rollback: 'Rollback',
  schema: 'Schema',
}

/** What a proposal changes: the channel it moves, or the namespace whose schema it edits. */
export function proposalTarget(proposal: Proposal): string {
  return proposal.kind === 'schema' ? proposal.namespace : proposal.channel
}

export const STATUS_LABELS_BY_PROPOSAL: Record<ProposalStatus, string> = {
  pending: 'Pending',
  approved: 'Approved',
  rejected: 'Rejected',
  withdrawn: 'Withdrawn',
  applied: 'Applied',
  failed: 'Failed',
  stale: 'Stale',
}

/** The badge colour a status takes; text always accompanies it. */
export function statusKind(status: ProposalStatus): StatusKind {
  switch (status) {
    case 'applied':
    case 'approved':
      return 'ok'
    case 'pending':
      return 'warn'
    case 'rejected':
    case 'failed':
      return 'danger'
    default:
      return 'neutral'
  }
}

/** A short "what changes" line for a list row, from the snapshot's counts. */
export function summaryLine(proposal: Proposal): string {
  const schema = proposal.schemaSummary
  if (schema != null) {
    const parts = [`${schema.changes} change${schema.changes === 1 ? '' : 's'}`]
    if (schema.breaking.length > 0) {
      parts.push(`breaks ${schema.breaking.length} value${schema.breaking.length === 1 ? '' : 's'}`)
    }
    return parts.join(', ')
  }
  const s = proposal.summary
  if (s === null) return ''
  const parts: string[] = []
  const configs = s.configsAdded + s.configsChanged + s.configsRemoved
  if (configs > 0) parts.push(`${configs} namespace${configs === 1 ? '' : 's'}`)
  const packs = s.packsAdded + s.packsRemoved
  if (packs > 0) parts.push(`${packs} pack${packs === 1 ? '' : 's'}`)
  if (s.minClientVersionChanged) parts.push('min client version')
  if (s.clientUpdateChanged) parts.push('update gate')
  return parts.length === 0 ? 'no content change' : parts.join(', ')
}

/**
 * The client and server diffs of a proposal, with the existing release diff walker.
 * A snapshot with no server document on the after side reads as an empty one, the
 * same rule the composer applies to a pre-feature head.
 */
export function proposalDiffs(
  detail: ProposalDetail,
): { client: ManifestDiff; server: ManifestDiff } | null {
  if (detail.diff === null) return null
  const { before, after } = detail.diff
  const afterServer: ReleaseManifest = after.serverManifest ?? {
    ...after.manifest,
    config: {},
    packs: [],
  }
  return {
    client: diffManifests(before.manifest, after.manifest),
    server: diffServerManifests(before.serverManifest, afterServer),
  }
}

/**
 * The structural diff of a schema proposal: the schema it was dry-run against and
 * the one it produced. Null for the other kinds, or a row with no snapshot.
 */
export function schemaProposalChanges(detail: ProposalDetail): DiffChange[] | null {
  if (detail.schemaDiff === null) return null
  return documentDiff(detail.schemaDiff.before, detail.schemaDiff.after)
}

/**
 * Has the schema moved since a pending schema proposal was written? Approving still
 * merges it, as a PATCH would, unless a save since changed the same elements.
 */
export function schemaMovedSince(detail: ProposalDetail): boolean {
  return (
    detail.kind === 'schema' &&
    detail.status === 'pending' &&
    detail.currentSchemaVersion !== null &&
    detail.currentSchemaVersion !== detail.baseSchemaVersion
  )
}

/** Approving a proposal on `live` changes what players receive, so it is typed. */
export function approveNeedsTypedConfirm(channel: string): boolean {
  return channel === 'live'
}

/** Can the signed-in user withdraw it? Only the author, and only while pending. */
export function canWithdraw(proposal: Proposal, userId: string | undefined): boolean {
  return proposal.status === 'pending' && userId !== undefined && proposal.authorId === userId
}
