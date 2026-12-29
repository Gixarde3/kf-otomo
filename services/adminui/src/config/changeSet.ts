/**
 * The change set between two documents, and how to resend one after a conflict.
 * design/18-concurrent-editing.md §2.1 and §2.5 (UI-37).
 *
 * A save sends what changed, not the document. Each change names a JSON element,
 * says what value the editor saw there, and gives the new value; Config applies it
 * to the draft as it stands, so a colleague's unrelated save survives. This module
 * is the client half of that rule, and it has to agree with the server's, which it
 * does by construction: both compare elements, both treat a length change as one
 * whole-array change, and neither reads the schema.
 *
 * The document is plain JSON, so `undefined` is the only "absent" there is: a key
 * that is not there does not appear in the object, and `fieldOf` keeps it that way.
 */

/** One step of a path: an object property, or a position in an array. */
export type ChangePath = (string | number)[]

export interface DraftChange {
  op: 'set' | 'add' | 'remove'
  path: ChangePath
  /** What the editor loaded at `path`. Absent means "nothing was there". */
  was?: unknown
  /** What the editor wants there. Absent for a `remove`. */
  value?: unknown
}

/** One conflicted element, as the server's 409 describes it. */
export interface DraftConflict {
  /** The index of the change in the set that was refused. */
  change: number
  path: ChangePath
  op: 'set' | 'add' | 'remove'
  /** What this editor loaded there; null when the field is absent. */
  was: unknown
  /** What the store holds there now. */
  current: unknown
  wasPresent: boolean
  currentPresent: boolean
  /** A change that replaced an array as a whole; the dialog shows it as JSON. */
  wholeArray: boolean
  reason: string
  /** The save that last touched the path, when the server still has it. */
  lastChangedBy: { revision: number; actor: string } | null
}

/** One save that landed since this editor's base, as the merge notice lists it. */
export interface SaveSummary {
  revision: number
  actor: string
  at: string
  baseVersion: number | null
}

/**
 * The change set that turns `base` into `mine`.
 *
 * Arrays of the same length are compared element by element — changing one field of
 * one row is an element change. An array whose length differs is one whole-array
 * `set`, because rows moved and a single position can no longer be addressed (E3).
 * Objects are compared key by key, added keys are `add`, removed ones `remove`, and
 * everything else recurses, so the set names the smallest elements that changed.
 */
export function changeSet(base: unknown, mine: unknown): DraftChange[] {
  const changes: DraftChange[] = []
  collect(base, mine, [], changes)
  return changes
}

function collect(base: unknown, mine: unknown, path: ChangePath, out: DraftChange[]): void {
  if (deepEqual(base, mine)) return

  if (Array.isArray(base) && Array.isArray(mine)) {
    if (base.length !== mine.length) {
      // Rows were added, deleted, or both: the array changes as a whole.
      out.push({ op: 'set', path, was: base, value: mine })
      return
    }
    for (let i = 0; i < base.length; i += 1) {
      collect(base[i], mine[i], [...path, i], out)
    }
    return
  }

  if (isPlainObject(base) && isPlainObject(mine)) {
    const keys = sortedKeys(base, mine)
    for (const key of keys) {
      const hadBefore = Object.prototype.hasOwnProperty.call(base, key)
      const hasAfter = Object.prototype.hasOwnProperty.call(mine, key)
      const childPath = [...path, key]
      if (hadBefore && hasAfter) {
        collect(base[key], mine[key], childPath, out)
      } else if (hadBefore) {
        out.push({ op: 'remove', path: childPath, was: base[key] })
      } else {
        out.push({ op: 'add', path: childPath, value: mine[key] })
      }
    }
    return
  }

  out.push({ op: 'set', path, was: base, value: mine })
}

/**
 * The document that `changes` produces when applied to `base`.
 *
 * This is the editor's own use of the rule: resolving a conflict rewrites the `was`
 * of one change, and the result has to be previewed and compared without a round
 * trip. It applies unconditionally — the check against the store's current value is
 * Config's job, and doing it twice would mean two authorities on one answer.
 */
export function applyChangeSet(base: unknown, changes: DraftChange[]): unknown {
  let document = clone(base)
  for (const change of changes) {
    document = applyOne(document, change)
  }
  return document
}

function applyOne(document: unknown, change: DraftChange): unknown {
  if (change.path.length === 0) {
    return change.op === 'remove' ? document : clone(change.value)
  }

  const parent = valueAtPath(document, change.path.slice(0, -1))
  const key = change.path[change.path.length - 1]

  if (Array.isArray(parent) && typeof key === 'number') {
    if (change.op === 'remove') parent.splice(key, 1)
    else parent[key] = clone(change.value)
    return document
  }
  if (isPlainObject(parent) && typeof key === 'string') {
    if (change.op === 'remove') delete parent[key]
    else parent[key] = clone(change.value)
    return document
  }
  // The parent is not the kind the path names, so the change cannot apply. Returning
  // the document unchanged keeps this a preview tool rather than a second validator:
  // a resend of such a change is refused by Config, which is the authority.
  return document
}

/**
 * The change set to resend once every conflict has a result (§2.5).
 *
 * `results` maps a conflict's change index to the value the person chose. Each
 * resolved change keeps its path but takes the store's current value as its `was`,
 * so it now holds; every change that did not conflict is resent untouched. A
 * resolved `add` becomes a `set` when something now occupies the path — which is
 * exactly the case a conflict on an add is about. A `remove` whose property has
 * already gone is dropped: there is nothing left to delete and resending it would
 * fail on its own `was`.
 */
export function resolveChangeSet(
  changes: DraftChange[],
  conflicts: DraftConflict[],
  results: ReadonlyMap<number, unknown>,
): DraftChange[] {
  const byIndex = new Map(conflicts.map((conflict) => [conflict.change, conflict]))
  const resolved: DraftChange[] = []

  changes.forEach((change, index) => {
    const conflict = byIndex.get(index)
    if (conflict === undefined) {
      resolved.push(change)
      return
    }
    const result = results.get(index)

    if (conflict.op === 'remove') {
      if (!conflict.currentPresent) return
      resolved.push({ op: 'remove', path: change.path, was: conflict.current })
      return
    }

    const next: DraftChange = { op: 'set', path: change.path, value: result }
    if (conflict.currentPresent) next.was = conflict.current
    resolved.push(next)
  })

  return resolved
}

/** A path as a person reads it: `abilities › 4 › value`. */
export function pathLabel(path: ChangePath): string {
  if (path.length === 0) return 'the document'
  return path.map((segment) => String(segment)).join(' › ')
}

/**
 * The same path as a JSON Pointer, which is what the audit feed and the server's
 * change log use: `/abilities/4/value`.
 */
export function pathPointer(path: ChangePath): string {
  return path
    .map((segment) => String(segment).replace(/~/g, '~0').replace(/\//g, '~1'))
    .map((segment) => `/${segment}`)
    .join('')
}

/**
 * The value at a path, or `undefined` when nothing is there. Exported because the
 * merge editor's "you have" column is exactly this on the editor's own document.
 */
export function valueAtPath(document: unknown, path: ChangePath): unknown {
  let current = document
  for (const segment of path) {
    if (Array.isArray(current) && typeof segment === 'number') {
      current = current[segment]
    } else if (isPlainObject(current) && typeof segment === 'string') {
      current = current[segment]
    } else {
      return undefined
    }
  }
  return current
}

/** The keys of both objects, sorted, so a change set does not depend on key order. */
function sortedKeys(a: Record<string, unknown>, b: Record<string, unknown>): string[] {
  const keys = new Set([...Object.keys(a), ...Object.keys(b)])
  return [...keys].sort()
}

export function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

/** Structural equality with numbers compared by value, matching the server's rule. */
export function deepEqual(a: unknown, b: unknown): boolean {
  if (a === b) return true

  if (Array.isArray(a) && Array.isArray(b)) {
    if (a.length !== b.length) return false
    return a.every((value, index) => deepEqual(value, b[index]))
  }

  if (isPlainObject(a) && isPlainObject(b)) {
    const aKeys = Object.keys(a)
    const bKeys = Object.keys(b)
    if (aKeys.length !== bKeys.length) return false
    return aKeys.every(
      (key) => Object.prototype.hasOwnProperty.call(b, key) && deepEqual(a[key], b[key]),
    )
  }

  return false
}

/** A document sharing nothing with its original; a change set must not alias `base`. */
export function clone<T>(value: T): T {
  return JSON.parse(JSON.stringify(value ?? null)) as T
}
