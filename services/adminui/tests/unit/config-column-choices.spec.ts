import { beforeEach, describe, expect, it } from 'vitest'

import {
  choicesFor,
  columnChoicesKey,
  hiddenWithChoices,
  readColumnChoices,
  writeColumnChoices,
} from '@/config/columnChoices'

/**
 * A person's Columns choices: stored as differences from the layout, so they
 * survive leaving the page without freezing a table's columns forever.
 */

const key = columnChoicesKey('balance.units', '/rows')

describe('column choices', () => {
  beforeEach(() => window.localStorage.clear())

  it('are kept per namespace and table', () => {
    expect(key).toBe('otomo.tableColumns:balance.units:/rows')
    expect(columnChoicesKey('balance.units', '/other')).not.toBe(key)
  })

  it('round-trip through storage, and nothing chosen leaves nothing stored', () => {
    writeColumnChoices(key, { shown: ['icon'], hidden: ['hp'] })
    expect(readColumnChoices(key)).toEqual({ shown: ['icon'], hidden: ['hp'] })
    writeColumnChoices(key, { shown: [], hidden: [] })
    expect(window.localStorage.getItem(key)).toBeNull()
  })

  it('read as nothing chosen when storage holds something else', () => {
    window.localStorage.setItem(key, 'not json')
    expect(readColumnChoices(key)).toEqual({ shown: [], hidden: [] })
    window.localStorage.setItem(key, JSON.stringify({ shown: [3, 'icon'], hidden: 'hp' }))
    expect(readColumnChoices(key)).toEqual({ shown: ['icon'], hidden: [] })
  })

  it('store only what differs from the layout', () => {
    const defaults = new Set(['icon', 'tags'])
    expect(choicesFor(defaults, new Set(['tags', 'hp']))).toEqual({
      shown: ['icon'],
      hidden: ['hp'],
    })
    // Back to the layout's own state: nothing to remember.
    expect(choicesFor(defaults, new Set(defaults))).toEqual({ shown: [], hidden: [] })
  })

  it('apply over the layout, never hide a frozen column, and let new columns follow the layout', () => {
    const defaults = new Set(['icon', 'tags', 'added_later'])
    const hidden = hiddenWithChoices(defaults, new Set(['id']), {
      shown: ['icon', 'gone_from_schema'],
      hidden: ['hp', 'id'],
    })
    expect([...hidden].sort()).toEqual(['added_later', 'hp', 'tags'])
  })
})
