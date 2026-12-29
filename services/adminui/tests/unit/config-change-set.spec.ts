import { describe, expect, it } from 'vitest'

import {
  applyChangeSet,
  changeSet,
  deepEqual,
  pathLabel,
  pathPointer,
  resolveChangeSet,
  type DraftChange,
  type DraftConflict,
} from '@/config/changeSet'

/**
 * The client half of design/18 §2.1 (UI-37).
 *
 * The property that matters is the round trip: applying the change set between two
 * documents to the first gives the second. If that holds for a spread of documents,
 * the editor cannot send a save that means something other than what is on screen.
 * The array rule is asserted separately, because "one whole-array change" versus
 * "element changes" is the decision that decides whether two people conflict.
 */

const documents: unknown[] = [
  {},
  { a: 1 },
  { a: 1, b: { c: [1, 2, 3] } },
  { a: 2, b: { c: [1, 2, 3] }, d: null },
  { a: 1, b: { c: [1, 2] } },
  {
    units: [
      { name: 'Warden', hp: 10 },
      { name: 'Scout', hp: 4 },
    ],
    tags: ['x'],
  },
  {
    units: [
      { name: 'Warden', hp: 12 },
      { name: 'Scout', hp: 4 },
    ],
    tags: ['x', 'y'],
  },
  { units: [] },
  { n: 1.0, s: 'x', t: true },
  { n: 1, s: 'x', t: false },
]

describe('changeSet round trip (UI-37)', () => {
  it('applying the change set between two documents to the first gives the second', () => {
    for (const from of documents) {
      for (const to of documents) {
        const changes = changeSet(from, to)
        expect(
          applyChangeSet(from, changes),
          `${JSON.stringify(from)} -> ${JSON.stringify(to)}`,
        ).toEqual(to)
      }
    }
  })

  it('produces nothing for a document compared with itself', () => {
    for (const document of documents) {
      expect(changeSet(document, structuredClone(document))).toEqual([])
    }
  })
})

describe('changeSet names the smallest elements', () => {
  it('changes one property of one row, not the row', () => {
    const base = { units: [{ name: 'Warden', hp: 10 }] }
    const mine = { units: [{ name: 'Warden', hp: 12 }] }

    expect(changeSet(base, mine)).toEqual([
      { op: 'set', path: ['units', 0, 'hp'], was: 10, value: 12 },
    ])
  })

  it('uses one whole-array set when the length changed, whatever else changed too', () => {
    const base = { units: [{ name: 'Warden', hp: 10 }] }
    const mine = {
      units: [
        { name: 'Warden', hp: 12 },
        { name: 'Scout', hp: 4 },
      ],
    }

    const changes = changeSet(base, mine)
    expect(changes).toHaveLength(1)
    expect(changes[0]).toEqual({ op: 'set', path: ['units'], was: base.units, value: mine.units })
  })

  it('adds and removes object properties rather than replacing the object', () => {
    expect(changeSet({ a: 1, b: 2 }, { a: 1, c: 3 })).toEqual([
      { op: 'remove', path: ['b'], was: 2 },
      { op: 'add', path: ['c'], value: 3 },
    ])
  })

  it('does not alias the document it read', () => {
    const base = { units: [{ hp: 10 }] }
    const mine = { units: [{ hp: 12 }] }
    const changes = changeSet(base, mine)

    // Mutating the preview result must not reach back into either document.
    const preview = applyChangeSet(base, changes) as { units: { hp: number }[] }
    preview.units[0].hp = 99
    expect(base.units[0].hp).toBe(10)
    expect(mine.units[0].hp).toBe(12)
  })
})

describe('resolveChangeSet (design/18 §2.5)', () => {
  const conflict = (over: Partial<DraftConflict>): DraftConflict => ({
    change: 0,
    path: ['damage'],
    op: 'set',
    was: 0.5,
    current: 0.75,
    wasPresent: true,
    currentPresent: true,
    wholeArray: false,
    reason: 'this element changed since this editor loaded it',
    lastChangedBy: { revision: 6, actor: 'Ana Ruiz' },
    ...over,
  })

  it('rebases a resolved change onto the value the store holds now', () => {
    const changes: DraftChange[] = [{ op: 'set', path: ['damage'], was: 0.5, value: 0.6 }]
    const resolved = resolveChangeSet(changes, [conflict({})], new Map([[0, 0.6]]))

    expect(resolved).toEqual([{ op: 'set', path: ['damage'], was: 0.75, value: 0.6 }])
  })

  it('resends the changes that did not conflict untouched', () => {
    const changes: DraftChange[] = [
      { op: 'set', path: ['damage'], was: 0.5, value: 0.6 },
      { op: 'set', path: ['range'], was: 18.5, value: 20 },
    ]
    const resolved = resolveChangeSet(changes, [conflict({})], new Map([[0, 0.6]]))

    expect(resolved[1]).toEqual({ op: 'set', path: ['range'], was: 18.5, value: 20 })
  })

  it('turns a resolved add into a set, because something now occupies the path', () => {
    const changes: DraftChange[] = [{ op: 'add', path: ['nickname'], value: 'W' }]
    const resolved = resolveChangeSet(
      changes,
      [conflict({ op: 'add', path: ['nickname'], was: null, current: 'Ana', wasPresent: false })],
      new Map([[0, 'W']]),
    )

    expect(resolved).toEqual([{ op: 'set', path: ['nickname'], was: 'Ana', value: 'W' }])
  })

  it('drops a remove whose property is already gone', () => {
    const changes: DraftChange[] = [{ op: 'remove', path: ['legacy'], was: true }]
    const resolved = resolveChangeSet(
      changes,
      [conflict({ op: 'remove', path: ['legacy'], current: null, currentPresent: false })],
      new Map([[0, true]]),
    )

    expect(resolved).toEqual([])
  })

  it('carries a whole-array result as one change', () => {
    const mine = [{ name: 'Bleed' }, { name: 'Poison' }]
    const theirs = [{ name: 'Bleed' }, { name: 'Burn' }]
    const changes: DraftChange[] = [
      { op: 'set', path: ['conditions'], was: [{ name: 'Bleed' }], value: mine },
    ]
    const resolved = resolveChangeSet(
      changes,
      [
        conflict({
          path: ['conditions'],
          current: theirs,
          was: [{ name: 'Bleed' }],
          wholeArray: true,
        }),
      ],
      new Map([[0, mine]]),
    )

    expect(resolved).toEqual([{ op: 'set', path: ['conditions'], was: theirs, value: mine }])
  })
})

describe('paths', () => {
  it('reads as a person would say it', () => {
    expect(pathLabel(['abilities', 4, 'value'])).toBe('abilities › 4 › value')
    expect(pathLabel([])).toBe('the document')
  })

  it('escapes into a JSON Pointer for the audit feed', () => {
    expect(pathPointer(['a/b', 0, 'c~d'])).toBe('/a~1b/0/c~0d')
  })
})

describe('deepEqual', () => {
  it('ignores key order and compares numbers by value', () => {
    expect(deepEqual({ a: 1, b: [1, 2] }, { b: [1, 2], a: 1 })).toBe(true)
    expect(deepEqual({ a: 1 }, { a: 2 })).toBe(false)
    expect(deepEqual([1, 2], [2, 1])).toBe(false)
  })
})
