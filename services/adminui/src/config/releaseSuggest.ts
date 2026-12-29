import { computed, ref, type ComputedRef, type Ref } from 'vue'

import type { ReleaseSuggestion, SuggestedChange } from '@/api/config'

/**
 * Prefilled form fields and the plain-language words around a release.
 *
 * The release form used to start empty. Config now suggests the message and the minimum
 * client version from what is about to change (`getReleaseSuggestion`); this module holds
 * the small state machine that keeps a suggestion editable, and the copy that turns
 * channel names and counts into sentences a non-programmer can act on.
 */

export interface SuggestedField {
  /** What the input shows and what gets sent. Bind with v-model. */
  value: Ref<string>
  /** The latest suggestion; empty until one arrives. */
  suggestion: Ref<string>
  /** True while the field still holds the suggestion untouched. */
  isSuggested: ComputedRef<boolean>
  /** True once the person typed something different from the suggestion. */
  isEdited: ComputedRef<boolean>
  /** A new suggestion: replaces the value unless the person has edited it. */
  apply: (next: string) => void
  /** Put the suggestion back, discarding the edit. */
  reset: () => void
}

/**
 * A text field that starts from a suggestion and stays the person's once they edit it.
 *
 * A later suggestion (the selection changed) follows an untouched field and leaves an
 * edited one alone, so typing is never overwritten. `reset` is the one-click way back.
 */
export function useSuggestedField(): SuggestedField {
  const value = ref('')
  const suggestion = ref('')

  const isSuggested = computed(() => suggestion.value !== '' && value.value === suggestion.value)
  const isEdited = computed(() => suggestion.value !== '' && value.value !== suggestion.value)

  function apply(next: string): void {
    const untouched = value.value === '' || value.value === suggestion.value
    suggestion.value = next
    if (untouched) value.value = next
  }

  function reset(): void {
    value.value = suggestion.value
  }

  return { value, suggestion, isSuggested, isEdited, apply, reset }
}

/** The channel as the people who use it say it. The API value is never renamed. */
export function channelLabel(channel: string): string {
  switch (channel) {
    case 'dev':
      return 'Test (dev)'
    case 'staging':
      return 'Pre-release (staging)'
    case 'live':
      return 'Live (real players)'
    default:
      return channel
  }
}

/** One sentence on who sees the release once it is published. */
export function audienceSentence(channel: string): string {
  switch (channel) {
    case 'dev':
      return 'Only the team testing the game sees this. Real players are not affected.'
    case 'staging':
      return 'Testers on the pre-release build see this. Real players are not affected.'
    case 'live':
      return 'Real players get this the next time their game checks for updates.'
    default:
      return `Everything that follows the ${channel} channel gets this.`
  }
}

/** Who can take a published release back, said without role jargon. */
export function undoSentence(channel: string, isAdmin: boolean): string {
  if (isAdmin) {
    return 'You can undo it right after publishing, or later from Release history.'
  }
  return channel === 'live'
    ? 'An administrator can undo it from Release history if something is wrong.'
    : 'An administrator can undo it from Release history; ask one if you need it.'
}

function plural(n: number, one: string, many: string): string {
  return n === 1 ? one : many
}

/** "2 added, 1 removed, 3 changed" for one namespace, or "new version" with no detail. */
export function changeCounts(change: SuggestedChange): string {
  if (change.status === 'added') return 'newly included'
  if (change.status === 'removed') return 'no longer included'
  const parts: string[] = []
  if (change.added > 0) parts.push(`${change.added} added`)
  if (change.removed > 0) parts.push(`${change.removed} removed`)
  if (change.changed > 0)
    parts.push(`${change.changed} ${plural(change.changed, 'value', 'values')} changed`)
  return parts.length === 0 ? 'new version' : parts.join(', ')
}

/** The "what changes for players" lines of the review step. */
export function reviewLines(suggestion: ReleaseSuggestion | null): string[] {
  if (suggestion === null) return []
  const lines = suggestion.changes.map((change) => `${change.namespace}: ${changeCounts(change)}`)
  if (suggestion.packsAdded.length > 0) {
    lines.push(`Content packs added: ${suggestion.packsAdded.join(', ')}`)
  }
  if (suggestion.packsRemoved.length > 0) {
    lines.push(`Content packs removed: ${suggestion.packsRemoved.join(', ')}`)
  }
  return lines
}

export interface ReleaseNotesInput {
  channel: string
  releaseId: number
  message: string
  minClientVersion: string
  publishedBy?: string
  at?: string
}

/** Text for the clipboard after a publish, ready to paste into chat or a ticket. */
export function releaseNotesText(input: ReleaseNotesInput): string {
  const lines = [
    `Release ${input.releaseId} on ${channelLabel(input.channel)}`,
    '',
    input.message.trim(),
    '',
    `Oldest allowed game version: ${input.minClientVersion}`,
  ]
  if (input.publishedBy !== undefined && input.publishedBy !== '') {
    lines.push(`Published by: ${input.publishedBy}`)
  }
  if (input.at !== undefined && input.at !== '') lines.push(`Published at: ${input.at}`)
  return lines.join('\n')
}
