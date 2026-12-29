import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'

import type { AttrSpec, PlayerEntitlement } from '@/api/economy'
import { attrLines, boundsHint } from '@/players/attrs'
import EntitlementList from '@/players/EntitlementList.vue'
import { entitlementBadge, entitlementState, metaPairs, priceText } from '@/players/entitlements'
import { formatRelative } from '@/players/format'

/**
 * The pure rendering rules for the declared item attributes and for entitlement rows.
 * Names here are made up on purpose: nothing under test knows any attribute or kind.
 */

const NOW = Date.parse('2026-11-04T12:00:00Z')

const DECLARED: AttrSpec[] = [
  { name: 'alpha', type: 'integer', min: 0, max: 50, description: 'the first' },
  { name: 'beta', type: 'integer', min: 5, max: null, description: '' },
  { name: 'gamma', type: 'integer', min: null, max: 9, description: '' },
  { name: 'delta', type: 'integer', min: null, max: null, description: '' },
  { name: 'when', type: 'timestamp', min: null, max: null, description: '' },
]

describe('formatRelative', () => {
  it('speaks in the largest whole unit, in both directions', () => {
    expect(formatRelative('2026-11-04T14:00:00Z', NOW)).toBe('in 2 hours')
    expect(formatRelative('2026-11-01T12:00:00Z', NOW)).toBe('3 days ago')
    expect(formatRelative('2026-11-04T12:00:30Z', NOW)).toBe('in 30 seconds')
    expect(formatRelative('2026-11-04T11:30:00Z', NOW)).toBe('30 minutes ago')
  })

  it('is empty for nothing and for what it cannot read', () => {
    expect(formatRelative(null, NOW)).toBe('')
    expect(formatRelative('', NOW)).toBe('')
    expect(formatRelative('soon', NOW)).toBe('')
  })
})

describe('boundsHint', () => {
  it('names only the bounds that were declared', () => {
    expect(boundsHint(DECLARED[0])).toBe('min 0 · max 50')
    expect(boundsHint(DECLARED[1])).toBe('min 5')
    expect(boundsHint(DECLARED[2])).toBe('max 9')
    expect(boundsHint(DECLARED[3])).toBe('')
  })
})

describe('attrLines', () => {
  it('formats by declared type and follows the declared order', () => {
    const lines = attrLines({ when: '2026-11-04T14:00:00Z', alpha: 12345, delta: 3 }, DECLARED, NOW)
    expect(lines.map((line) => line.name)).toEqual(['alpha', 'delta', 'when'])
    expect(lines[0]).toMatchObject({
      text: '12,345',
      hint: 'min 0 · max 50',
      description: 'the first',
    })
    expect(lines[1]).toMatchObject({ text: '3', hint: '', relative: '' })
    expect(lines[2].relative).toBe('in 2 hours')
    expect(lines[2].text).toBe(new Date('2026-11-04T14:00:00Z').toLocaleString())
    expect(lines.every((line) => !line.undeclared)).toBe(true)
  })

  it('lists nothing for what the item does not hold', () => {
    expect(attrLines({}, DECLARED, NOW)).toEqual([])
  })

  it('keeps an attribute that is no longer declared, last and marked', () => {
    const lines = attrLines({ zeta: 1, alpha: 2, old: 'x' }, DECLARED, NOW)
    expect(lines.map((line) => [line.name, line.undeclared])).toEqual([
      ['alpha', false],
      ['old', true],
      ['zeta', true],
    ])
    expect(lines[1].text).toBe('x')
  })

  it('shows an undeclared name even when nothing at all is declared', () => {
    const [line] = attrLines({ level: 4 }, [], NOW)
    expect(line).toMatchObject({ name: 'level', text: '4', undeclared: true })
  })

  it('shows a value of the wrong shape as it is rather than as a made-up date or number', () => {
    const lines = attrLines({ alpha: 'many', when: 'whenever' }, DECLARED, NOW)
    expect(lines.map((line) => [line.text, line.relative])).toEqual([
      ['many', ''],
      ['whenever', ''],
    ])
  })
})

function row(overrides: Partial<PlayerEntitlement> = {}): PlayerEntitlement {
  return {
    id: 'row-1',
    kind: 'kind_a',
    class: 'class_a',
    source: 'src',
    availableAt: '2026-11-04T14:00:00Z',
    claimedAt: null,
    meta: {},
    createdAt: '2026-11-04T10:00:00Z',
    earlyClaimPrice: null,
    ...overrides,
  }
}

describe('entitlementState', () => {
  it('is claimed once paid, available once due, and open before then', () => {
    expect(entitlementState(row({ claimedAt: '2026-11-04T11:00:00Z' }), NOW)).toBe('claimed')
    expect(entitlementState(row({ availableAt: '2026-11-04T12:00:00Z' }), NOW)).toBe('available')
    expect(entitlementState(row({ availableAt: '2026-11-04T12:00:01Z' }), NOW)).toBe('open')
    // Paid beats due: a claimed row is never "available now".
    expect(
      entitlementState(
        row({ claimedAt: '2026-11-01T00:00:00Z', availableAt: '2026-10-30T00:00:00Z' }),
        NOW,
      ),
    ).toBe('claimed')
  })

  it('maps to the design system statuses', () => {
    expect(entitlementBadge('open')).toEqual({ kind: 'neutral', label: 'Open' })
    expect(entitlementBadge('available')).toEqual({ kind: 'info', label: 'Available now' })
    expect(entitlementBadge('claimed')).toEqual({ kind: 'ok', label: 'Claimed' })
  })
})

describe('metaPairs and priceText', () => {
  it('shows meta as stored, compactly', () => {
    expect(metaPairs({})).toEqual([])
    expect(metaPairs({ a: 'x', b: 2, c: { d: [1, 2] }, e: null })).toEqual([
      { key: 'a', value: 'x' },
      { key: 'b', value: '2' },
      { key: 'c', value: '{"d":[1,2]}' },
      { key: 'e', value: 'null' },
    ])
    const long = metaPairs({ k: 'y'.repeat(200) })[0].value
    expect(long).toHaveLength(80)
    expect(long.endsWith('…')).toBe(true)
  })

  it('prices a row, says free when due, and says nothing for a kind without one', () => {
    expect(priceText(null)).toBeNull()
    expect(priceText({ cost: [] })).toBe('Free now (already available)')
    expect(
      priceText({
        cost: [
          { currency: 'c1', amount: 1200 },
          { currency: 'c2', amount: 5 },
        ],
      }),
    ).toBe('1,200 c1 + 5 c2')
  })
})

describe('EntitlementList', () => {
  it('renders kind, class, status, availability, source, meta and price for an open row', () => {
    const wrapper = mount(EntitlementList, {
      props: {
        now: NOW,
        rows: [
          row({
            meta: { slot: 2 },
            earlyClaimPrice: { cost: [{ currency: 'c1', amount: 80 }] },
          }),
        ],
      },
    })
    expect(wrapper.get('[data-testid="entitlement-kind"]').text()).toBe('kind_a')
    expect(wrapper.get('[data-testid="entitlement-class"]').text()).toBe('class_a')
    expect(wrapper.get('[data-testid="entitlement-status"]').text()).toBe('Open')
    expect(wrapper.get('[data-testid="entitlement-available"]').text()).toContain('in 2 hours')
    expect(wrapper.get('[data-testid="entitlement-source"]').text()).toBe('src')
    expect(wrapper.get('[data-testid="entitlement-meta"]').text()).toContain('slot')
    expect(wrapper.get('[data-testid="entitlement-price"]').text()).toBe('80 c1')
    expect(wrapper.find('[data-testid="entitlement-claimed-at"]').exists()).toBe(false)
  })

  it('renders a claimed row with its time and without a price, and states what is empty', () => {
    const wrapper = mount(EntitlementList, {
      props: {
        now: NOW,
        rows: [row({ claimedAt: '2026-11-04T11:00:00Z', source: '' })],
      },
    })
    expect(wrapper.get('[data-testid="entitlement-status"]').text()).toBe('Claimed')
    expect(wrapper.get('[data-testid="entitlement-claimed-at"]').text()).toContain('1 hour ago')
    expect(wrapper.find('[data-testid="entitlement-price"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="entitlement-source"]').text()).toBe('None')
    expect(wrapper.get('[data-testid="entitlement-meta"]').text()).toBe('None')
  })
})
