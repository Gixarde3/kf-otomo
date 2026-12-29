import { existsSync, readFileSync } from 'node:fs'
import { resolve } from 'node:path'

import { describe, expect, it } from 'vitest'

import { announcementsExample, announcementsSchema } from '@/config/presets/announcements'
import { validateLocally } from '@/config/validation'

/**
 * The preset and Config's seed describe one schema.
 *
 * `services/config/internal/seed/seed/announcements/` is what `config seed` creates; the
 * preset is what an operator pastes into a namespace made by hand. If they differ, a
 * seeded environment and a hand-made one validate different documents. The seed is plain
 * JSON, so this side reads it and compares; the Go side (internal/seed/announcements_test.go)
 * checks the same files compile and enforce the rules. To change the schema, change the
 * preset and regenerate the seed's schema.json from it (JSON.stringify(schema, null, 2)).
 *
 * Skipped when the Config service is not beside this one (a checkout of adminui alone);
 * CI checks out the whole repository.
 */
const SEED = resolve(process.cwd(), '../config/internal/seed/seed/announcements') + '/'
const haveSeed = existsSync(SEED + 'schema.json')

function seedFile(name: string): unknown {
  return JSON.parse(readFileSync(SEED + name, 'utf8'))
}

describe.skipIf(!haveSeed)('announcements preset and Config seed', () => {
  it('have the same schema', () => {
    expect(seedFile('schema.json')).toEqual(announcementsSchema)
  })

  it('seed a client namespace', () => {
    expect(seedFile('namespace.json')).toMatchObject({ audience: 'client' })
  })

  it('seed a draft the preset schema accepts', () => {
    const draft = seedFile('draft.json')
    expect(draft).toEqual({ announcements: [] })
    expect(validateLocally(announcementsSchema, draft, 'seed-parity-preset')).toEqual({
      kind: 'valid',
    })
  })

  it('share the example with the seed schema', () => {
    expect(
      validateLocally(seedFile('schema.json'), announcementsExample, 'seed-parity-seed'),
    ).toEqual({
      kind: 'valid',
    })
  })
})
