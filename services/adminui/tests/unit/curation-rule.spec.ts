import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'
import { ref } from 'vue'

import FilterBuilder from '@/curation/FilterBuilder.vue'
import {
  describeRule,
  durationMinutes,
  durationText,
  emptyDraft,
  newFilterRow,
  parseDuration,
  rulesOf,
  toDraft,
  toRule,
  type FilterRow,
  type RuleDraft,
  type WireRule,
} from '@/curation/rule'

/**
 * The filter builder's serialisation to the rule shape Patch reads. The cases are the
 * ones that decide what a rule MEANS: the type of a value (4 is not "4"), which operators
 * take which values, and that a draft which round-trips is the same rule.
 */

function draftWith(filters: FilterRow[], patch: Partial<RuleDraft> = {}): RuleDraft {
  return { ...emptyDraft(), name: 'highlights', filters, ...patch }
}

function ruleOf(filters: FilterRow[], patch: Partial<RuleDraft> = {}): WireRule {
  const { rule, problems } = toRule(draftWith(filters, patch))
  expect(problems).toEqual([])
  if (rule === null) throw new Error('not a rule')
  return rule
}

describe('toRule', () => {
  it('serialises the rule header with units', () => {
    const rule = ruleOf([], {
      window: { amount: '6', unit: 'h' },
      refresh: { amount: '90', unit: 'm' },
      limit: '20',
      enabled: true,
    })
    expect(rule).toEqual({
      name: 'highlights',
      enabled: true,
      window: '6h',
      refresh: '90m',
      limit: 20,
      filters: [],
    })
    expect('order' in rule).toBe(false)
  })

  it('serialises tag equals and tag prefix rows', () => {
    const rule = ruleOf([
      newFilterRow({ kind: 'tag-equals', text: ' featured ' }),
      newFilterRow({ kind: 'tag-prefix', text: 'mode:' }),
    ])
    expect(rule.filters).toEqual([{ tag: { equals: 'featured' } }, { tag: { prefix: 'mode:' } }])
  })

  it('keeps the type of an eq value: a number is not a string', () => {
    const rule = ruleOf([
      newFilterRow({ kind: 'meta', path: 'players', op: 'eq', valueType: 'number', value: '4' }),
      newFilterRow({ kind: 'meta', path: 'mode', op: 'eq', valueType: 'string', value: '4' }),
      newFilterRow({ kind: 'meta', path: 'ranked', op: 'ne', valueType: 'boolean', value: 'true' }),
    ])
    expect(rule.filters).toEqual([
      { meta: { path: 'players', op: 'eq', value: 4 } },
      { meta: { path: 'mode', op: 'eq', value: '4' } },
      { meta: { path: 'ranked', op: 'ne', value: true } },
    ])
  })

  it('reads gt, gte, lt and lte as numbers whatever the value type says', () => {
    const rule = ruleOf(
      ['gt', 'gte', 'lt', 'lte'].map((op) =>
        newFilterRow({
          kind: 'meta',
          path: 'score',
          op: op as FilterRow['op'],
          valueType: 'string',
          value: '10.5',
        }),
      ),
    )
    expect(rule.filters.map((f) => ('meta' in f ? f.meta.value : null))).toEqual([
      10.5, 10.5, 10.5, 10.5,
    ])
  })

  it('splits an in list and types every member', () => {
    const rule = ruleOf([
      newFilterRow({ kind: 'meta', path: 'mode', op: 'in', valueType: 'string', value: 'a, b ,c' }),
      newFilterRow({ kind: 'meta', path: 'players', op: 'in', valueType: 'number', value: '2,4' }),
    ])
    expect(rule.filters).toEqual([
      { meta: { path: 'mode', op: 'in', value: ['a', 'b', 'c'] } },
      { meta: { path: 'players', op: 'in', value: [2, 4] } },
    ])
  })

  it('serialises exists as a boolean', () => {
    const rule = ruleOf([
      newFilterRow({ kind: 'meta', path: 'a.b', op: 'exists', value: 'false' }),
      newFilterRow({ kind: 'meta', path: 'c', op: 'exists', value: 'true' }),
    ])
    expect(rule.filters).toEqual([
      { meta: { path: 'a.b', op: 'exists', value: false } },
      { meta: { path: 'c', op: 'exists', value: true } },
    ])
  })

  it('serialises an order only when one is chosen', () => {
    const rule = ruleOf([], { order: { enabled: true, path: 'stats.total', direction: 'asc' } })
    expect(rule.order).toEqual({ meta: 'stats.total', direction: 'asc' })
    const none = ruleOf([], { order: { enabled: false, path: 'ignored', direction: 'asc' } })
    expect(none.order).toBeUndefined()
  })

  it('reports each problem against the row and field it belongs to', () => {
    const { rule, problems } = toRule(
      draftWith(
        [
          newFilterRow({ kind: 'tag-equals', text: 'has space' }),
          newFilterRow({ kind: 'meta', path: 'a..b', op: 'eq', value: '1' }),
          newFilterRow({ kind: 'meta', path: 'ok', op: 'gt', value: 'abc' }),
          newFilterRow({ kind: 'meta', path: 'ok', op: 'in', valueType: 'number', value: '1, x' }),
          newFilterRow({ kind: 'meta', path: 'ok', op: 'eq', valueType: 'boolean', value: 'yes' }),
        ],
        { name: 'Bad', limit: '0', window: { amount: '', unit: 'h' } },
      ),
    )
    expect(rule).toBeNull()
    expect(problems.map((p) => p.path)).toEqual([
      'name',
      'window',
      'limit',
      'filters[0].text',
      'filters[1].path',
      'filters[2].value',
      'filters[3].value',
      'filters[4].value',
    ])
  })

  it('refuses a limit over 500, a refresh of zero and an order without a path', () => {
    const { problems } = toRule(
      draftWith([], {
        limit: '501',
        refresh: { amount: '0', unit: 'm' },
        order: { enabled: true, path: '', direction: 'desc' },
      }),
    )
    expect(problems.map((p) => p.path)).toEqual(['refresh', 'limit', 'order.path'])
  })
})

describe('toDraft', () => {
  const RULE: WireRule = {
    name: 'highlights',
    enabled: true,
    window: '6h',
    refresh: '3h',
    limit: 20,
    filters: [
      { tag: { equals: 'featured' } },
      { tag: { prefix: 'mode:' } },
      { meta: { path: 'players', op: 'gte', value: 4 } },
      { meta: { path: 'mode', op: 'in', value: ['a', 'b'] } },
      { meta: { path: 'ranked', op: 'eq', value: true } },
      { meta: { path: 'flag', op: 'exists', value: false } },
    ],
    order: { meta: 'score', direction: 'desc' },
  }

  it('round-trips a rule exactly', () => {
    const { rule } = toRule(toDraft(RULE))
    expect(rule).toEqual(RULE)
  })

  it('recovers the value type from the JSON type', () => {
    const types = toDraft(RULE).filters.map((f) => f.valueType)
    expect(types.slice(2)).toEqual(['number', 'string', 'boolean', 'boolean'])
  })
})

describe('durations', () => {
  it('parses and prints the single-unit spelling', () => {
    expect(parseDuration('6h')).toEqual({ amount: '6', unit: 'h' })
    expect(parseDuration('90m')).toEqual({ amount: '90', unit: 'm' })
    expect(durationText({ amount: ' 7 ', unit: 'd' })).toBe('7d')
    expect(durationText({ amount: '0', unit: 'd' })).toBeNull()
    expect(durationText({ amount: '1.5', unit: 'h' })).toBeNull()
    expect(durationMinutes('2d')).toBe(2880)
  })

  it('describes a rule in words', () => {
    expect(
      describeRule({
        name: 'x',
        enabled: true,
        window: '6h',
        refresh: '1d',
        limit: 5,
        filters: [{ tag: { equals: 'a' } }],
        order: { meta: 'score', direction: 'desc' },
      }),
    ).toBe('up to 5 from the last 6 hours, 1 filter, highest score first; refreshed every 1 day')
  })
})

describe('rulesOf', () => {
  it('reads whatever the operator left in the draft without throwing', () => {
    expect(rulesOf(null)).toEqual([])
    expect(rulesOf({})).toEqual([])
    expect(rulesOf({ lists: 'x' })).toEqual([])
    expect(rulesOf({ lists: [{ name: 'a' }] })).toHaveLength(1)
  })
})

describe('FilterBuilder', () => {
  function mountBuilder(rows: FilterRow[]) {
    const model = ref(rows)
    const wrapper = mount(FilterBuilder, {
      props: {
        modelValue: model.value,
        keys: {
          sampled: 3,
          tagPrefixes: [{ value: 'mode:', count: 2 }],
          tags: [{ value: 'featured', count: 3 }],
          metaKeys: [{ value: 'score', count: 3, types: ['number'] }],
        },
        problems: [],
        'onUpdate:modelValue': (next: FilterRow[]) => {
          model.value = next
          void wrapper.setProps({ modelValue: next })
        },
      },
      global: { stubs: { IonButton: { template: '<button v-bind="$attrs"><slot /></button>' } } },
    })
    return { wrapper, model }
  }

  it('says there are no filters, and offers to add one', async () => {
    const { wrapper, model } = mountBuilder([])
    expect(wrapper.get('[data-testid="filters-none"]').text()).toContain('every recording')
    await wrapper.get('[data-testid="filter-add"]').trigger('click')
    expect(model.value).toHaveLength(1)
    expect(model.value[0].kind).toBe('tag-equals')
  })

  it('offers the discovered tags, prefixes and keys as suggestions, not as the only choices', () => {
    const { wrapper } = mountBuilder([newFilterRow({ kind: 'meta', path: '', op: 'eq' })])
    const options = wrapper.findAll('datalist option').map((o) => o.attributes('value'))
    expect(options).toEqual(expect.arrayContaining(['featured', 'mode:', 'score']))
    expect(wrapper.get('[data-testid="filter-path"]').attributes('list')).toBeTruthy()
    // Free text: a value that is not a suggestion is accepted.
    expect(wrapper.get('[data-testid="filter-path"]').element.tagName).toBe('INPUT')
  })

  it('switches a row between tag and metadata, clearing what no longer applies', async () => {
    const { wrapper, model } = mountBuilder([
      newFilterRow({ kind: 'tag-equals', text: 'featured' }),
    ])
    await wrapper.get('[data-testid="filter-kind"]').setValue('meta')
    expect(model.value[0]).toMatchObject({ kind: 'meta', text: '' })
    expect(wrapper.find('[data-testid="filter-op"]').exists()).toBe(true)
  })

  it('hides the value type for numeric operators and the value for exists', async () => {
    const { wrapper } = mountBuilder([
      newFilterRow({ kind: 'meta', path: 'score', op: 'eq', value: '1' }),
    ])
    expect(wrapper.find('[data-testid="filter-value-type"]').exists()).toBe(true)
    await wrapper.get('[data-testid="filter-op"]').setValue('gte')
    expect(wrapper.find('[data-testid="filter-value-type"]').exists()).toBe(false)
    await wrapper.get('[data-testid="filter-op"]').setValue('exists')
    expect(wrapper.get('[data-testid="filter-value"]').element.tagName).toBe('SELECT')
  })

  it('removes a row', async () => {
    const { wrapper, model } = mountBuilder([
      newFilterRow({ text: 'a' }),
      newFilterRow({ text: 'b' }),
    ])
    await wrapper.findAll('[data-testid="filter-remove"]')[0].trigger('click')
    expect(model.value.map((r) => r.text)).toEqual(['b'])
  })

  it('shows a row-level problem next to its field', () => {
    const wrapper = mount(FilterBuilder, {
      props: {
        modelValue: [newFilterRow({ kind: 'tag-equals', text: 'bad tag' })],
        keys: null,
        problems: [{ path: 'filters[0].text', message: 'Letters and digits only.' }],
      },
      global: { stubs: { IonButton: true } },
    })
    expect(wrapper.text()).toContain('Letters and digits only.')
  })
})
