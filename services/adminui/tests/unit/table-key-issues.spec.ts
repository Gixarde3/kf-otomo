import { describe, expect, it } from 'vitest'

import { keyIssues } from '@/config/table'

/** The browser's live twin of Config's key check (design/17 UI-28, CFG-F2). */

const schema = {
  type: 'object',
  properties: {
    rows: {
      type: 'array',
      'x-otomo-key': 'id',
      items: { type: 'object', properties: { id: { type: 'integer' }, name: { type: 'string' } } },
    },
    unkeyed: { type: 'array', items: { type: 'object', properties: { id: { type: 'integer' } } } },
  },
}

describe('keyIssues', () => {
  it('reports each repeat on its cell, naming the first row, in Config’s words', () => {
    const issues = keyIssues(schema, { rows: [{ id: 1 }, { id: 2 }, { id: 1 }, { id: 1 }] })
    expect(issues).toEqual([
      { pointer: '/rows/2/id', message: 'id 1 is already used by /rows/0' },
      { pointer: '/rows/3/id', message: 'id 1 is already used by /rows/0' },
    ])
  })

  it('tells text and numbers apart and skips rows with no usable key', () => {
    const issues = keyIssues(schema, {
      rows: [{ id: 1 }, { id: '1' }, { name: 'no id' }, { name: 'no id either' }, { id: 1.5 }],
    })
    expect(issues).toEqual([])
  })

  it('ignores a table with no key, and anything that is not a document', () => {
    expect(keyIssues(schema, { unkeyed: [{ id: 1 }, { id: 1 }] })).toEqual([])
    expect(keyIssues(schema, null)).toEqual([])
    expect(keyIssues(null, { rows: [{ id: 1 }, { id: 1 }] })).toEqual([])
  })
})
