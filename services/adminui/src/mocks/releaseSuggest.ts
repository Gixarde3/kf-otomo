import { diffDocuments } from '@/config/diff'

/**
 * The sandbox's `GET /releases/suggest`, a compact twin of Config's
 * `internal/suggest`: same field names, same title shape ("Update a (+2), b (3 changed)"),
 * same rule that the minimum client version is carried over rather than bumped. It never
 * echoes a document value, only names, paths and counts.
 */

export interface MockSuggestNamespace {
  name: string
  audience: string
  versions: { version: number; document: unknown }[]
}

export interface MockSuggestInput {
  channel: string
  headId: number
  headMinClient: string
  /** Namespace to version in the head's two manifests. */
  headVersions: Record<string, number>
  headPacks: { name: string; sha256: string }[]
  allPacks: { name: string; sha256: string }[]
  namespaces: MockSuggestNamespace[]
  /** `ns:3,other:none`, as the query carries it. */
  versions: string
  packs: string | null
  minClient: string
}

const VERSION = /^\d+\.\d+\.\d+$/

function cut(text: string, limit: number): string {
  const chars = [...text]
  return chars.length <= limit
    ? text
    : `${chars
        .slice(0, limit - 1)
        .join('')
        .trimEnd()}…`
}

export function mockSuggestion(input: MockSuggestInput) {
  const chosen = new Map<string, number>()
  for (const pair of input.versions.split(',').filter((part) => part !== '')) {
    const [name, v] = pair.split(':')
    chosen.set(name, v === 'none' ? 0 : Number(v))
  }

  const changes = [] as {
    namespace: string
    audience: string
    status: string
    from_version: number
    to_version: number
    added: number
    removed: number
    changed: number
    paths: string[]
  }[]
  for (const ns of input.namespaces) {
    const latest = ns.versions[ns.versions.length - 1]?.version ?? 0
    const to = chosen.get(ns.name) ?? latest
    const from = input.headVersions[ns.name] ?? 0
    if (to === from) continue
    const row = {
      namespace: ns.name,
      audience: ns.audience,
      status: from === 0 ? 'added' : to === 0 ? 'removed' : 'changed',
      from_version: from,
      to_version: to,
      added: 0,
      removed: 0,
      changed: 0,
      paths: [] as string[],
    }
    if (from !== 0 && to !== 0) {
      const before = ns.versions.find((entry) => entry.version === from)?.document
      const after = ns.versions.find((entry) => entry.version === to)?.document
      for (const change of diffDocuments(before, after)) {
        if (change.kind === 'added') row.added++
        else if (change.kind === 'removed') row.removed++
        else row.changed++
        const path = change.pointer.replace(/^\//, '').split('/').join('.')
        if (path !== '' && row.paths.length < 3 && !row.paths.includes(path)) row.paths.push(path)
      }
    }
    changes.push(row)
  }
  changes.sort(
    (a, b) =>
      b.added + b.removed + b.changed - (a.added + a.removed + a.changed) ||
      a.namespace.localeCompare(b.namespace),
  )

  const wanted =
    input.packs === null
      ? input.headPacks.map((pack) => pack.sha256)
      : input.packs.split(',').filter((sha) => sha !== '')
  const nameOf = (sha: string) =>
    input.allPacks.find((pack) => pack.sha256 === sha)?.name ?? sha.slice(0, 12)
  const headShas = input.headPacks.map((pack) => pack.sha256)
  const packsAdded = wanted.filter((sha) => !headShas.includes(sha)).map(nameOf)
  const packsRemoved = headShas.filter((sha) => !wanted.includes(sha)).map(nameOf)

  const nextVersion = VERSION.test(input.minClient)
    ? input.minClient
    : VERSION.test(input.headMinClient)
      ? input.headMinClient
      : '1.0.0'

  const counts = (row: (typeof changes)[number]) => {
    const parts = []
    if (row.added > 0) parts.push(`+${row.added}`)
    if (row.removed > 0) parts.push(`-${row.removed}`)
    if (row.changed > 0) parts.push(`${row.changed} changed`)
    return parts.length === 0 ? 'new version' : parts.join(', ')
  }
  const pieces = changes.map((row) =>
    row.status === 'added'
      ? `${row.namespace} (new)`
      : row.status === 'removed'
        ? `${row.namespace} (removed)`
        : `${row.namespace} (${counts(row)})`,
  )
  const packTotal = packsAdded.length + packsRemoved.length
  if (packTotal > 0) pieces.push(`${packTotal} ${packTotal === 1 ? 'pack' : 'packs'}`)

  let title = 'Republish current settings'
  if (pieces.length > 0) {
    title = 'Update '
    for (let i = 0; i < pieces.length; i++) {
      const next = title + (i > 0 ? ', ' : '') + pieces[i]
      if ([...next].length > 72) {
        title = cut(`${title}, and ${pieces.length - i} more`, 72)
        break
      }
      title = next
    }
  } else if (nextVersion !== input.headMinClient) {
    title = `Change the oldest allowed game version to ${nextVersion}`
  }

  const lines = changes.map((row) =>
    row.status === 'changed'
      ? `- ${row.namespace}: ${counts(row)}${row.paths.length > 0 ? ` [${row.paths.join(', ')}]` : ''}`
      : `- ${row.namespace}: ${row.status === 'added' ? 'now included' : 'no longer included'}`,
  )
  if (packsAdded.length > 0) lines.push(`- packs added: ${packsAdded.join(', ')}`)
  if (packsRemoved.length > 0) lines.push(`- packs removed: ${packsRemoved.join(', ')}`)
  const body = cut(lines.join('\n'), 380)

  const warnings: string[] = []
  if (changes.length === 0 && packTotal === 0 && nextVersion === input.headMinClient) {
    warnings.push('Nothing would change compared with what is live now.')
  }
  const removed = changes.reduce((sum, row) => sum + row.removed, 0)
  if (removed > 0) {
    warnings.push(
      `Removes ${removed} ${removed === 1 ? 'setting' : 'settings'} that players or servers may still rely on.`,
    )
  }
  if (input.headMinClient !== '' && nextVersion !== input.headMinClient) {
    const lower = nextVersion.localeCompare(input.headMinClient, undefined, { numeric: true }) < 0
    warnings.push(
      lower
        ? `Lowers the oldest allowed game version from ${input.headMinClient} to ${nextVersion}; players on older builds can connect again.`
        : `Raises the oldest allowed game version to ${nextVersion}; players on older builds will be asked to update.`,
    )
  }

  return {
    channel: input.channel,
    base_release_id: input.headId,
    head_message: '',
    next_version: nextVersion,
    suggested_title: title,
    suggested_body: body,
    suggested_message: cut(body === '' ? title : `${title}\n\n${body}`, 500),
    changes,
    packs_added: packsAdded,
    packs_removed: packsRemoved,
    warnings,
  }
}
