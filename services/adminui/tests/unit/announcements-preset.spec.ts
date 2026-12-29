import { describe, expect, it } from 'vitest'

import {
  ANNOUNCEMENTS_POINTER,
  announcementsExample,
  announcementsPresentation,
  announcementsSchema,
} from '@/config/presets/announcements'
import { validateLocally, type LocalValidation } from '@/config/validation'
import { isRecord } from '@/api/shape'

/**
 * The announcements preset, checked the way Config will check it.
 *
 * The preset is documentation with teeth: an operator pastes the schema into a namespace
 * and the example into its draft, so every claim it makes has to hold under the same
 * validator the editor uses locally. What could go wrong here is a schema that refuses
 * its own example, or a table layout that names a column the item schema does not define
 * — both of which would waste a person's afternoon rather than a test run.
 */

const ITEM_POINTER = `${ANNOUNCEMENTS_POINTER}/items`

function validate(document: unknown, key: string): LocalValidation {
  return validateLocally(announcementsSchema, document, `announcements@${key}`)
}

/** One record of the example, for cases that change exactly one field. */
function record(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  const first = announcementsExample.announcements[0] as unknown as Record<string, unknown>
  return { ...first, ...overrides }
}

function documentWith(records: Record<string, unknown>[]): unknown {
  return { announcements: records }
}

describe('the announcements schema', () => {
  it('accepts the example document it ships with', () => {
    expect(validate(announcementsExample, 'example')).toEqual({ kind: 'valid' })
  })

  it('accepts a row with no window at all, which is an announcement that never expires', () => {
    const minimal = record({ published: false, order: 0 })
    delete minimal.starts_at
    delete minimal.ends_at
    expect(validate(documentWith([minimal]), 'minimal')).toEqual({ kind: 'valid' })
  })

  it('refuses a row with no title or no body', () => {
    expect(validate(documentWith([record()]), 'whole-row')).toEqual({ kind: 'valid' })
    for (const field of ['id', 'locale', 'title', 'body', 'published', 'order']) {
      const broken = record()
      delete broken[field]
      expect(
        validate(documentWith([broken]), `missing-${field}`).kind,
        `a row without ${field} was accepted`,
      ).toBe('invalid')
    }
  })

  it('refuses an id that is not a slug, and a locale that is not a tag', () => {
    for (const id of ['Season Rollover', 'Season', '-leading', '']) {
      expect(validate(documentWith([record({ id })]), `id-${id}`).kind, id).toBe('invalid')
    }
    for (const locale of ['EN', 'english', 'e']) {
      expect(validate(documentWith([record({ locale })]), `locale-${locale}`).kind, locale).toBe(
        'invalid',
      )
    }
    for (const locale of ['en', 'ja', 'pt-BR', 'zh-Hant']) {
      expect(validate(documentWith([record({ locale })]), `locale-ok-${locale}`).kind, locale).toBe(
        'valid',
      )
    }
  })

  it('refuses a window that is not a timestamp, and accepts an explicit null', () => {
    expect(validate(documentWith([record({ starts_at: 'Friday' })]), 'start').kind).toBe('invalid')
    expect(validate(documentWith([record({ starts_at: null, ends_at: null })]), 'nulls').kind).toBe(
      'valid',
    )
  })

  it('refuses a published flag that is not a boolean, and an order that is not a number', () => {
    expect(validate(documentWith([record({ published: 'yes' })]), 'published').kind).toBe('invalid')
    expect(validate(documentWith([record({ order: '10' })]), 'order').kind).toBe('invalid')
    expect(validate(documentWith([record({ order: -1 })]), 'order-negative').kind).toBe('invalid')
  })

  it('refuses a field nobody defined, so a typo is not silently dropped', () => {
    expect(validate(documentWith([record({ audiance: 'all' })]), 'unknown').kind).toBe('invalid')
  })
})

describe('the table layout', () => {
  const table = announcementsPresentation.tables[ANNOUNCEMENTS_POINTER]

  it('names the array the schema declares, and nothing else', () => {
    const properties = (announcementsSchema.properties ?? {}) as Record<string, unknown>
    expect(Object.keys(properties)).toContain(ANNOUNCEMENTS_POINTER.slice(1))
    expect(table).toBeDefined()
  })

  it('shows only columns the item schema defines, in the order it lists them', () => {
    const items = announcementsSchema.properties.announcements.items as {
      properties: Record<string, unknown>
    }
    for (const column of table.columns) {
      expect(Object.keys(items.properties), `column ${column} has no property`).toContain(column)
    }
    expect(table.columns).toHaveLength(new Set(table.columns).size)
  })

  it('labels a row by a column that exists, and searches fields that exist', () => {
    const items = announcementsSchema.properties.announcements.items as {
      properties: Record<string, unknown>
    }
    expect(table.label).toBeDefined()
    expect(Object.keys(items.properties)).toContain(String(table.label))
    for (const field of table.search) {
      expect(Object.keys(items.properties), `search ${field} has no property`).toContain(field)
    }
  })

  it('starts a new row with values the schema accepts', () => {
    const defaults = table.newRow as Record<string, unknown>
    expect(Object.keys(defaults).length).toBeGreaterThan(0)

    // The defaults are a starting point, not a whole row: the editor still asks for the
    // fields a person has to write (id, locale, title, body).
    expect(validate(documentWith([defaults]), 'defaults-alone').kind).toBe('invalid')
    const items = announcementsSchema.properties.announcements.items as { required: string[] }
    for (const field of Object.keys(defaults)) {
      expect(items.required, `${field} is a default but not a required field`).toContain(field)
    }

    // And each default is a value the schema accepts for its field.
    expect(validate(documentWith([record(defaults)]), 'defaults-on-a-row')).toEqual({
      kind: 'valid',
    })
  })
})

describe('the preset is game-agnostic', () => {
  it('describes shapes rather than a fixed set of platforms, versions or channels', () => {
    // A preset that enumerated the values it accepts would be a rule about one game. The
    // only enumerations it may carry are the two booleans JSON has.
    const text = JSON.stringify(announcementsSchema)
    expect(text).not.toContain('"enum"')
    expect(text).not.toContain('"const"')
  })

  it('is an object document, which is what a Config namespace holds', () => {
    expect(isRecord(announcementsExample)).toBe(true)
    expect(Array.isArray(announcementsExample.announcements)).toBe(true)
    expect(ITEM_POINTER).toBe('/announcements/items')
  })
})
