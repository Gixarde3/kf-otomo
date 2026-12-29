import { describe, expect, it } from 'vitest'

import { announcementsExample, announcementsSchema } from '@/config/presets/announcements'
import { validateLocally } from '@/config/validation'
import {
  announcementsOf,
  blankAnnouncement,
  boundaries,
  feedAt,
  hiddenReason,
  looksLikeHtml,
  rowErrors,
  standing,
  withAnnouncements,
  type WireAnnouncement,
} from '@/announcements/model'

/**
 * The announcement model's rules, without a component.
 *
 * Two kinds of claim: the row rules, which must agree with the preset's schema (the test
 * below runs the schema itself over what the model accepts), and the player's feed, which
 * restates the rule a game applies so the preview can be trusted.
 */

function row(overrides: Partial<WireAnnouncement> = {}): WireAnnouncement {
  return {
    ...blankAnnouncement(),
    id: 'season-rollover',
    title: 'A new season starts',
    body: 'Progress is kept.',
    published: true,
    ...overrides,
  }
}

const NOW = new Date('2026-11-04T12:00:00Z')

describe('reading and writing the document', () => {
  it('round-trips the preset example', () => {
    const rows = announcementsOf(announcementsExample)
    expect(rows).toHaveLength(3)
    expect(withAnnouncements(rows)).toEqual(announcementsExample)
  })

  it('opens a hand-written draft rather than failing on it', () => {
    expect(announcementsOf(null)).toEqual([])
    expect(announcementsOf({})).toEqual([])
    expect(announcementsOf({ announcements: ['junk', { id: 'a' }] })).toEqual([
      { ...blankAnnouncement(), locale: '', id: 'a', order: 100 },
    ])
  })

  it('agrees with the preset schema: what it accepts, the schema accepts', () => {
    const document = withAnnouncements([
      row({ starts_at: '2026-11-06T10:00:00Z', ends_at: '2026-11-07T10:00:00Z', order: 10 }),
      row({ locale: 'ja', title: '新シーズン', body: '進行状況は引き継がれます。' }),
    ])
    expect(rowErrors(document.announcements[0], [document.announcements[1]])).toEqual({})
    expect(validateLocally(announcementsSchema, document, 'model@valid')).toEqual({ kind: 'valid' })
  })
})

describe('rowErrors', () => {
  it('accepts a complete row', () => {
    expect(rowErrors(row(), [])).toEqual({})
  })

  it('holds the id and the locale to the schema patterns', () => {
    expect(rowErrors(row({ id: 'Season_1' }), []).id).toBeDefined()
    expect(rowErrors(row({ id: '' }), []).id).toBeDefined()
    expect(rowErrors(row({ id: 'a'.repeat(49) }), []).id).toBeDefined()
    expect(rowErrors(row({ id: 'a'.repeat(48) }), []).id).toBeUndefined()
    expect(rowErrors(row({ locale: 'EN' }), []).locale).toBeDefined()
    expect(rowErrors(row({ locale: 'pt-BR' }), []).locale).toBeUndefined()
  })

  it('refuses the same language of one announcement twice, but not another language', () => {
    const existing = row({ locale: 'en' })
    expect(rowErrors(row({ locale: 'en' }), [existing]).locale).toContain('already has')
    expect(rowErrors(row({ locale: 'ja' }), [existing]).locale).toBeUndefined()
    expect(rowErrors(row({ id: 'other', locale: 'en' }), [existing]).locale).toBeUndefined()
  })

  it('caps the title and the body at the schema limits, and requires both', () => {
    expect(rowErrors(row({ title: '  ' }), []).title).toBeDefined()
    expect(rowErrors(row({ title: 'a'.repeat(121) }), []).title).toContain('120')
    expect(rowErrors(row({ title: 'a'.repeat(120) }), []).title).toBeUndefined()
    expect(rowErrors(row({ body: '' }), []).body).toBeDefined()
    expect(rowErrors(row({ body: 'a'.repeat(2001) }), []).body).toContain('2000')
    expect(rowErrors(row({ body: 'a'.repeat(2000) }), []).body).toBeUndefined()
  })

  it('holds the order to a whole number from 0 to 9999', () => {
    expect(rowErrors(row({ order: -1 }), []).order).toBeDefined()
    expect(rowErrors(row({ order: 10000 }), []).order).toBeDefined()
    expect(rowErrors(row({ order: 1.5 }), []).order).toBeDefined()
    expect(rowErrors(row({ order: Number.NaN }), []).order).toBeDefined()
    expect(rowErrors(row({ order: 0 }), []).order).toBeUndefined()
  })

  it('refuses an end that is not after the start, and allows an open end', () => {
    expect(
      rowErrors(row({ starts_at: '2026-11-06T10:00:00Z', ends_at: '2026-11-06T09:00:00Z' }), [])
        .window,
    ).toBe('It must end after it starts.')
    expect(
      rowErrors(row({ starts_at: '2026-11-06T10:00:00Z', ends_at: '2026-11-06T10:00:00Z' }), [])
        .window,
    ).toBeDefined()
    expect(rowErrors(row({ starts_at: '2026-11-06T10:00:00Z', ends_at: null }), [])).toEqual({})
    expect(rowErrors(row({ starts_at: null, ends_at: '2026-11-06T10:00:00Z' }), [])).toEqual({})
  })

  it('accepts the HTML subset games render in a body, and keeps the title plain', () => {
    // A body is plain text or the subset (src/announcements/html.ts): neither is an error, so one
    // row with markup never blocks saving the others.
    expect(rowErrors(row({ body: '<b>Big news</b>' }), []).body).toBeUndefined()
    expect(
      rowErrors(row({ body: 'See <a href="https://x.test">here</a>' }), []).body,
    ).toBeUndefined()
    expect(rowErrors(row({ body: 'Oops <div class="a' }), []).body).toBeUndefined()
    expect(rowErrors(row({ title: '<i>Hi</i>' }), []).title).toBeDefined()
  })

  it('does not mistake ordinary punctuation for a tag', () => {
    for (const body of ['I <3 this game', 'ping < 50 ms', 'a < b and b > c', '5 -> 6', 'x<1']) {
      expect(looksLikeHtml(body), body).toBe(false)
      expect(rowErrors(row({ body }), []).body, body).toBeUndefined()
    }
  })
})

describe('standing', () => {
  it('is a draft until it is marked published', () => {
    expect(standing(row({ published: false }), NOW)).toBe('draft')
  })

  it('is scheduled before its start, live inside the window and expired at its end', () => {
    const windowed = row({ starts_at: '2026-11-04T13:00:00Z', ends_at: '2026-11-04T14:00:00Z' })
    expect(standing(windowed, NOW)).toBe('scheduled')
    expect(standing(windowed, new Date('2026-11-04T13:00:00Z'))).toBe('live')
    expect(standing(windowed, new Date('2026-11-04T13:59:59Z'))).toBe('live')
    // The end is exclusive: at that instant it is already gone.
    expect(standing(windowed, new Date('2026-11-04T14:00:00Z'))).toBe('expired')
  })

  it('is live with no window at all', () => {
    expect(standing(row(), NOW)).toBe('live')
  })

  it('says why a row is hidden', () => {
    expect(hiddenReason(row({ published: false }), NOW)).toContain('draft')
    expect(hiddenReason(row({ starts_at: '2027-01-01T00:00:00Z' }), NOW)).toContain('not started')
    expect(hiddenReason(row({ ends_at: '2026-01-01T00:00:00Z' }), NOW)).toContain('over')
    expect(hiddenReason(row(), NOW)).toBeNull()
  })
})

describe('feedAt', () => {
  const english = row({ locale: 'en', title: 'English', order: 20 })
  const japanese = row({ locale: 'ja', title: '日本語', order: 20 })
  const other = row({ id: 'other', locale: 'en', title: 'Other', order: 10 })

  it("picks the player's language, and sorts by order", () => {
    // 'Other' has only an English row, so a Japanese player gets the fallback for it; it
    // sorts first because its order (10) is lower than the season announcement's (20).
    expect(feedAt([english, japanese, other], NOW, 'ja').map((r) => r.title)).toEqual([
      'Other',
      '日本語',
    ])
  })

  it('matches the same primary language, then falls back', () => {
    const portuguese = row({ id: 'pt-only', locale: 'pt', title: 'Português' })
    expect(feedAt([portuguese], NOW, 'pt-BR').map((r) => r.title)).toEqual(['Português'])
    expect(feedAt([english, japanese], NOW, 'fr').map((r) => r.title)).toEqual(['English'])
    // No row in the player's language and none in the fallback: nothing.
    expect(feedAt([japanese], NOW, 'fr')).toEqual([])
  })

  it('shows nothing for a draft, a row not started, or an expired window', () => {
    const rows = [
      row({ id: 'd', published: false }),
      row({ id: 's', starts_at: '2027-01-01T00:00:00Z' }),
      row({ id: 'e', ends_at: '2026-01-01T00:00:00Z' }),
    ]
    expect(feedAt(rows, NOW, 'en')).toEqual([])
  })

  it('shows a scheduled row once its start has passed, and drops it at its end', () => {
    const scheduled = row({ starts_at: '2026-11-05T00:00:00Z', ends_at: '2026-11-06T00:00:00Z' })
    expect(feedAt([scheduled], NOW, 'en')).toEqual([])
    expect(feedAt([scheduled], new Date('2026-11-05T12:00:00Z'), 'en')).toHaveLength(1)
    expect(feedAt([scheduled], new Date('2026-11-06T00:00:00Z'), 'en')).toEqual([])
  })

  it('breaks a tie in order by start time', () => {
    const early = row({ id: 'early', order: 5, starts_at: '2026-11-01T00:00:00Z' })
    const late = row({ id: 'late', order: 5, starts_at: '2026-11-03T00:00:00Z' })
    expect(feedAt([late, early], NOW, 'en').map((r) => r.id)).toEqual(['early', 'late'])
  })
})

describe('boundaries', () => {
  it('lists when a published row starts or ends, in time order, ignoring drafts', () => {
    const list = boundaries([
      row({ id: 'a', starts_at: '2026-11-06T00:00:00Z', ends_at: '2026-11-07T00:00:00Z' }),
      row({ id: 'b', starts_at: '2026-11-05T00:00:00Z' }),
      row({ id: 'c', published: false, starts_at: '2026-11-01T00:00:00Z' }),
    ])
    expect(list.map((entry) => `${entry.id}:${entry.kind}`)).toEqual([
      'b:starts',
      'a:starts',
      'a:ends',
    ])
  })
})
