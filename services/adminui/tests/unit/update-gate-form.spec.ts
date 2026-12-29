import { describe, expect, it } from 'vitest'

import type { UpdateGateDocument } from '@/api/ops'
import {
  allErrors,
  blankRow,
  compareVersions,
  errorsFor,
  gatesFrom,
  gateLabel,
  hasChanges,
  isValid,
  newlyEnforced,
  refusalSummary,
  rowsFrom,
  type GateRow,
} from '@/liveops/updateGateForm'

/**
 * The update gate's form rules, on their own.
 *
 * Every rule asserted here is one `services/ops/internal/api/update_gate.go` enforces
 * too. A rule only this file had would let the form save something the service refuses
 * for a reason the screen cannot explain; a rule only the service had would spend a round
 * trip on a typo. `update-gate-view.spec.ts` runs the same values through the fixture API,
 * which restates the service's checks again, so the three cannot drift apart quietly.
 */

function gate(overrides: Partial<GateRow> = {}): GateRow {
  return { ...blankRow(), channel: 'live', platform: 'android', minVersion: '1.4.0', ...overrides }
}

const DOCUMENT: UpdateGateDocument = {
  revision: 12,
  gates: [
    {
      channel: 'live',
      platform: 'android',
      minVersion: '1.4.0',
      storeUrl: 'https://store.example.com/app',
      message: { en: 'Please update.', ja: '更新してください。' },
      enforce: true,
    },
    {
      channel: 'dev',
      platform: 'windows',
      minVersion: '1.0.0',
      storeUrl: null,
      message: {},
      enforce: false,
    },
  ],
  updatedBy: 'staff-1',
  updatedAt: '2026-10-27T09:00:00Z',
}

describe('rowsFrom', () => {
  it('reads the document into rows, keeping the locales the form does not edit', () => {
    const [first, second] = rowsFrom(DOCUMENT)

    expect(first.channel).toBe('live')
    expect(first.platform).toBe('android')
    expect(first.message).toBe('Please update.')
    // The other locale rides with the row rather than being shown and re-typed.
    expect(first.carriedMessage).toEqual({ ja: '更新してください。' })
    expect(first.enforce).toBe(true)
    expect(first.carriedMessage.en).toBeUndefined()

    // A null store URL is an empty field, not the string "null".
    expect(second.storeUrl).toBe('')
    expect(second.carriedMessage).toEqual({})
  })
})

describe('errorsFor', () => {
  it('accepts a gate the service accepts', () => {
    expect(errorsFor(gate(), [gate()], 0)).toEqual({})
  })

  it('accepts the three channels and refuses anything else', () => {
    for (const channel of ['dev', 'staging', 'live'] as const) {
      expect(errorsFor(gate({ channel }), [], 0).channel, channel).toBeUndefined()
    }
    const wrong = errorsFor(gate({ channel: 'prod' as GateRow['channel'] }), [], 0)
    expect(wrong.channel).toContain('dev, staging or live')
  })

  it('wants a platform slug, so the values stay data an operator typed', () => {
    expect(errorsFor(gate({ platform: '' }), [], 0).platform).toContain('Name the platform')
    expect(errorsFor(gate({ platform: 'Android' }), [], 0).platform).toContain('Lower case')
    expect(errorsFor(gate({ platform: 'android devices' }), [], 0).platform).toContain('Lower case')
    expect(errorsFor(gate({ platform: 'a'.repeat(33) }), [], 0).platform).toContain('Lower case')
    // Separators are allowed, and a slug of exactly the limit is not too long.
    expect(errorsFor(gate({ platform: 'meta-quest_3' }), [], 0).platform).toBeUndefined()
    expect(errorsFor(gate({ platform: 'a'.repeat(32) }), [], 0).platform).toBeUndefined()
  })

  it('wants three numbers for a minimum, which is the grammar the service parses', () => {
    for (const minVersion of ['1.4', '1.4.0.1', 'v1.4.0', '', '1.4.x']) {
      expect(errorsFor(gate({ minVersion }), [], 0).minVersion, minVersion).toBeDefined()
    }
    for (const minVersion of ['0.0.0', '1.4.0', '10.20.30']) {
      expect(errorsFor(gate({ minVersion }), [], 0).minVersion, minVersion).toBeUndefined()
    }
  })

  it('refuses a store URL that is not https, and allows none at all', () => {
    expect(errorsFor(gate({ storeUrl: 'http://store.example.com' }), [], 0).storeUrl).toContain(
      'https',
    )
    expect(errorsFor(gate({ storeUrl: 'store.example.com' }), [], 0).storeUrl).toBeDefined()
    expect(errorsFor(gate({ storeUrl: '' }), [], 0).storeUrl).toBeUndefined()
    expect(
      errorsFor(gate({ storeUrl: 'https://store.example.com/app?id=7' }), [], 0).storeUrl,
    ).toBeUndefined()
    expect(
      errorsFor(gate({ storeUrl: `https://s.example.com/${'a'.repeat(2048)}` }), [], 0).storeUrl,
    ).toContain('Keep the URL')
  })

  it('requires a message once the gate enforces, because a refused player is shown it', () => {
    expect(errorsFor(gate({ enforce: true, message: '' }), [], 0).message).toContain(
      'Say what the player should do',
    )
    expect(
      errorsFor(gate({ enforce: true, message: 'Please update.' }), [], 0).message,
    ).toBeUndefined()
    // Telling only needs no text: the client is not stopped, so there is nothing to explain.
    expect(errorsFor(gate({ enforce: false, message: '' }), [], 0).message).toBeUndefined()
    expect(errorsFor(gate({ message: 'x'.repeat(501) }), [], 0).message).toContain('500 characters')
  })

  it('blames the second of two gates for a repeated channel and platform', () => {
    const first = gate()
    const second = gate({ minVersion: '1.5.0' })
    expect(errorsFor(first, [first, second], 0).pair).toBeUndefined()
    expect(errorsFor(second, [first, second], 1).pair).toContain('already a gate for live/android')
  })

  it('treats a platform in capitals as the same key, since the service lower-cases nothing else', () => {
    // The form trims; it does not silently rewrite case, so two spellings of one platform
    // are caught here rather than becoming two gates with one enforced and one not.
    const first = gate({ platform: 'android' })
    const second = gate({ platform: 'Android' })
    // `Android` fails the slug rule first, so it is the platform error that shows.
    expect(errorsFor(second, [first, second], 1).platform).toBeDefined()
  })
})

describe('allErrors and isValid', () => {
  it('reports every bad row and nothing for a list that is entirely valid', () => {
    const good = [gate(), gate({ channel: 'dev', platform: 'windows' })]
    expect(allErrors(good).size).toBe(0)
    expect(isValid(good)).toBe(true)

    const mixed = [gate(), gate({ minVersion: 'nope' })]
    expect([...allErrors(mixed).keys()]).toEqual([1])
    expect(isValid(mixed)).toBe(false)
  })
})

describe('hasChanges', () => {
  const form = (rows: GateRow[], reason = '') => ({ gates: rows, reason })

  it('is false for the document as it was loaded', () => {
    expect(hasChanges(form(rowsFrom(DOCUMENT)), DOCUMENT)).toBe(false)
  })

  it('is true after a field moves, a row is added, a row is removed, or a note is typed', () => {
    const rows = rowsFrom(DOCUMENT)
    expect(hasChanges(form([{ ...rows[0], minVersion: '1.5.0' }, rows[1]]), DOCUMENT)).toBe(true)
    expect(hasChanges(form([...rows, gate({ platform: 'ios' })]), DOCUMENT)).toBe(true)
    expect(hasChanges(form([rows[0]]), DOCUMENT)).toBe(true)
    // A note alone is worth saving: it is the audit row's reason.
    expect(hasChanges(form(rows, 'raising the floor'), DOCUMENT)).toBe(true)
  })

  it('ignores whitespace the service would trim away', () => {
    const rows = rowsFrom(DOCUMENT)
    expect(hasChanges(form([{ ...rows[0], platform: ' android ' }, rows[1]]), DOCUMENT)).toBe(false)
  })
})

describe('newlyEnforced', () => {
  it('names the gates that would start refusing players', () => {
    const rows = rowsFrom(DOCUMENT)
    expect(newlyEnforced({ gates: rows, reason: '' }, DOCUMENT)).toEqual([])

    // Turning the second gate on refuses a build the document only told about.
    const turnedOn = [rows[0], { ...rows[1], enforce: true, message: 'Please update.' }]
    expect(
      newlyEnforced({ gates: turnedOn, reason: '' }, DOCUMENT).map((row) => row.platform),
    ).toEqual(['windows'])

    // Raising the minimum on an enforced gate refuses builds that used to pass.
    const raised = [{ ...rows[0], minVersion: '1.5.0' }, rows[1]]
    expect(newlyEnforced({ gates: raised, reason: '' }, DOCUMENT)).toHaveLength(1)
    // Lowering it refuses nobody new.
    const lowered = [{ ...rows[0], minVersion: '1.3.0' }, rows[1]]
    expect(newlyEnforced({ gates: lowered, reason: '' }, DOCUMENT)).toEqual([])

    // A brand new enforced gate counts; a new one that only tells does not.
    expect(
      newlyEnforced(
        {
          gates: [...rows, gate({ platform: 'ios', enforce: true, message: 'Update.' })],
          reason: '',
        },
        DOCUMENT,
      ),
    ).toHaveLength(1)
    expect(
      newlyEnforced({ gates: [...rows, gate({ platform: 'ios' })], reason: '' }, DOCUMENT),
    ).toEqual([])
  })
})

describe('gatesFrom', () => {
  it('sends every gate, with an absent store URL as null rather than an empty string', () => {
    const gates = gatesFrom({ gates: rowsFrom(DOCUMENT), reason: '' })

    expect(gates).toHaveLength(2)
    expect(gates[0].storeUrl).toBe('https://store.example.com/app')
    expect(gates[1].storeUrl).toBeNull()
    expect(gates[0].enforce).toBe(true)
  })

  it('keeps the locales the form did not edit and replaces the one it did', () => {
    const rows = rowsFrom(DOCUMENT)
    const gates = gatesFrom({
      gates: [{ ...rows[0], message: 'A new message.' }, rows[1]],
      reason: '',
    })

    expect(gates[0].message).toEqual({ en: 'A new message.', ja: '更新してください。' })
  })

  it('removes the console locale when the field is emptied, rather than storing blank text', () => {
    const rows = rowsFrom(DOCUMENT)
    const gates = gatesFrom({ gates: [{ ...rows[0], message: '   ' }, rows[1]], reason: '' })

    expect(gates[0].message).toEqual({ ja: '更新してください。' })
  })

  it('trims what it sends, so a trailing space is not a difference the service stores', () => {
    const gates = gatesFrom({
      gates: [
        gate({ platform: ' android ', minVersion: ' 1.4.0 ', storeUrl: ' https://s.example.com ' }),
      ],
      reason: '',
    })

    expect(gates[0].platform).toBe('android')
    expect(gates[0].minVersion).toBe('1.4.0')
    expect(gates[0].storeUrl).toBe('https://s.example.com')
  })
})

describe('gateLabel and refusalSummary', () => {
  it('names a row by its channel and platform, or by its position before it has both', () => {
    expect(gateLabel(gate(), 0)).toBe('live/android')
    expect(gateLabel(gate({ platform: '' }), 2)).toBe('gate 3')
  })

  it('summarises the first problem, or nothing when the list can be saved', () => {
    expect(refusalSummary(new Map(), { gates: [gate()], reason: '' })).toBeNull()
    const errors = allErrors([gate(), gate({ minVersion: 'nope' })])
    expect(
      refusalSummary(errors, { gates: [gate(), gate({ minVersion: 'nope' })], reason: '' }),
    ).toContain('Fix the highlighted field')
  })
})

describe('compareVersions', () => {
  it('orders three-part versions by each number, not as text', () => {
    expect(compareVersions('1.4.0', '1.3.9')).toBeGreaterThan(0)
    expect(compareVersions('1.10.0', '1.9.9')).toBeGreaterThan(0)
    expect(compareVersions('2.0.0', '2.0.0')).toBe(0)
    expect(compareVersions('0.9.9', '1.0.0')).toBeLessThan(0)
  })
})
