/**
 * Announcements as a Config namespace preset.
 *
 * A list of announcements is a document in a namespace, and the editor already edits an
 * array of records as a schema-driven grid — add, edit and delete rows, inline validation,
 * then the ordinary draft, version, publish, promote and rollback path. Publishing an
 * announcement is therefore a release, with the release's audit and its rollback, rather
 * than a second write path this app would have to keep in step with Config's.
 *
 * The Announcements page (`src/views/content/AnnouncementsView.vue`) is a friendlier way to
 * write the same rows. It edits this namespace's draft and nothing else, and reads its
 * limits from the constants below, so the schema stays the one definition.
 *
 * Three things an operator needs, in one place so the documentation cannot drift from
 * what the tests check:
 *
 *  1. `announcementsSchema` — paste it into the namespace's schema (Schema → Edit). Config
 *     validates drafts against it, and the editor draws its grid from it.
 *  2. `announcementsPresentation` — one entry for the `ui.presentation` namespace's
 *     document, keyed by the namespace name. It is what makes the grid show the useful
 *     columns in a useful order; without it the editor still works, in property order.
 *  3. `announcementsExample` — a document that satisfies the schema, as a starting point.
 *
 * How to ship one is in `docs/reference/namespace-presets.md`.
 *
 * The shape is deliberately generic. An announcement is a title, a body, a language, a
 * published flag, an optional window and a position; nothing here names a game, a
 * feature or a build.
 */

/** The namespace the preset is for. Any name works; this one is the convention. */
export const ANNOUNCEMENTS_NAMESPACE = 'announcements'

/** The JSON Pointer of the array the grid draws. `ui.presentation` keys tables by it. */
export const ANNOUNCEMENTS_POINTER = '/announcements'

/** The longest title, in characters. */
export const ANNOUNCEMENT_TITLE_MAX = 120

/** The longest body, in characters. */
export const ANNOUNCEMENT_BODY_MAX = 2000

export const announcementsSchema = {
  $schema: 'https://json-schema.org/draft/2020-12/schema',
  title: 'Announcements',
  type: 'object',
  additionalProperties: false,
  required: ['announcements'],
  properties: {
    announcements: {
      type: 'array',
      title: 'Announcements',
      description:
        'One record per language. Two rows that share an id are the same announcement in two languages, so a player reads it in theirs.',
      items: {
        type: 'object',
        additionalProperties: false,
        required: ['id', 'locale', 'title', 'body', 'published', 'order'],
        properties: {
          id: {
            type: 'string',
            title: 'Id',
            pattern: '^[a-z0-9][a-z0-9-]{0,47}$',
            description:
              'Groups the translations of one announcement. Lower case letters, digits and dashes, and never changed once players have seen it.',
          },
          locale: {
            type: 'string',
            title: 'Locale',
            pattern: '^[a-z]{2,3}(-[A-Za-z0-9]{1,8})*$',
            description: 'A BCP-47 language tag, lower case: en, ja, pt-BR.',
          },
          title: {
            type: 'string',
            title: 'Title',
            minLength: 1,
            maxLength: ANNOUNCEMENT_TITLE_MAX,
          },
          body: {
            type: 'string',
            title: 'Body',
            minLength: 1,
            maxLength: ANNOUNCEMENT_BODY_MAX,
          },
          published: {
            type: 'boolean',
            title: 'Published',
            default: false,
            description:
              'A published row is one a player may be shown. Leaving it false keeps the row in the document and out of the feed.',
          },
          starts_at: {
            type: ['string', 'null'],
            title: 'Starts',
            format: 'date-time',
            default: null,
            description: 'When it may first be shown, RFC 3339. Null means it has no start.',
          },
          ends_at: {
            type: ['string', 'null'],
            title: 'Ends',
            format: 'date-time',
            default: null,
            description: 'When it stops being shown, RFC 3339. Null means it never expires.',
          },
          order: {
            type: 'integer',
            title: 'Order',
            minimum: 0,
            maximum: 9999,
            default: 100,
            description: 'Lower sorts first. Two rows with the same order keep document order.',
          },
        },
      },
    },
  },
}

/**
 * The `ui.presentation` entry for this namespace, as an operator pastes it into that
 * namespace's document: the key is the namespace name.
 *
 * `columns` picks and orders the visible ones; every other property stays one click away
 * in the column chooser (design/17), so this cannot hide a field for good.
 */
export const announcementsPresentation = {
  title: 'Announcements',
  tables: {
    [ANNOUNCEMENTS_POINTER]: {
      label: 'title',
      columns: ['id', 'locale', 'title', 'published', 'starts_at', 'ends_at', 'order'],
      search: ['id', 'title', 'body'],
      newRow: { published: false, order: 100 },
    },
  },
}

/** A document that satisfies the schema: one announcement in two languages, one draft. */
export const announcementsExample = {
  announcements: [
    {
      id: 'season-rollover',
      locale: 'en',
      title: 'A new season starts on Friday',
      body: 'Progress is kept, the ladder is reset, and the new maps are in the rotation.',
      published: true,
      starts_at: '2026-11-06T10:00:00Z',
      ends_at: null,
      order: 10,
    },
    {
      id: 'season-rollover',
      locale: 'ja',
      title: '金曜日から新しいシーズンが始まります',
      body: '進行状況は引き継がれ、ランキングはリセットされます。',
      published: true,
      starts_at: '2026-11-06T10:00:00Z',
      ends_at: null,
      order: 10,
    },
    {
      id: 'store-page-refresh',
      locale: 'en',
      title: 'Our store page looks different',
      body: 'Same game, easier to find. Nothing to download.',
      published: false,
      starts_at: null,
      ends_at: null,
      order: 20,
    },
  ],
}
