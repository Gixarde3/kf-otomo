import { announcementsSchema, ANNOUNCEMENTS_NAMESPACE } from '@/config/presets/announcements'

/**
 * The fixture API's `announcements` namespace: the preset's schema, and a document with one
 * announcement in each state the page has to draw.
 *
 * The dates are relative to when the fixture loads rather than fixed, so "scheduled" and
 * "expired" stay true whenever this runs; a fixed date would turn a scheduled row into a live
 * one the day it passed and quietly change what the tests prove.
 */

const DAY = 24 * 60 * 60 * 1000

function at(offsetDays: number): string {
  const when = new Date(Date.now() + offsetDays * DAY)
  // Whole minutes, as a window is.
  when.setSeconds(0, 0)
  return when.toISOString().replace('.000Z', 'Z')
}

const document = {
  announcements: [
    {
      id: 'welcome-back',
      locale: 'en',
      title: 'Welcome back',
      body: 'Thanks for playing. Progress is kept.',
      published: true,
      starts_at: null,
      ends_at: null,
      order: 10,
    },
    {
      id: 'welcome-back',
      locale: 'ja',
      title: 'おかえりなさい',
      body: 'ご利用ありがとうございます。進行状況は引き継がれます。',
      published: true,
      starts_at: null,
      ends_at: null,
      order: 10,
    },
    {
      id: 'season-rollover',
      locale: 'en',
      title: 'A new season starts soon',
      body: 'The ladder resets and the new maps join the rotation.',
      published: true,
      starts_at: at(2),
      ends_at: at(9),
      order: 20,
    },
    {
      id: 'weekend-event',
      locale: 'en',
      title: 'Weekend event is over',
      body: 'Thanks for joining. See you next time.',
      published: true,
      starts_at: at(-5),
      ends_at: at(-2),
      order: 30,
    },
    {
      id: 'store-page-refresh',
      locale: 'en',
      title: 'Our store page looks different',
      body: 'Same game, easier to find. Nothing to download.',
      published: false,
      starts_at: null,
      ends_at: null,
      order: 40,
    },
  ],
}

export const announcementsNamespace = {
  name: ANNOUNCEMENTS_NAMESPACE,
  audience: 'client',
  description: 'Announcements players may be shown, one row per language.',
  schema: {
    schema_version: 1,
    body: announcementsSchema,
    created_by: 'seed',
    created_by_name: 'seed',
    created_at: '2026-10-27T00:00:00Z',
  },
  draft: {
    document,
    revision: 1,
    base_version: 1,
    updated_by: 'seed',
    updated_by_name: 'seed',
    updated_at: '2026-10-27T00:00:00Z',
    saves: [],
  },
  versions: [
    {
      version: 1,
      schema_version: 1,
      message: 'First announcements',
      created_by: 'seed',
      created_by_name: 'seed',
      created_at: '2026-10-27T00:00:00Z',
      sha256: 'a1'.repeat(32),
      document,
    },
  ],
}
