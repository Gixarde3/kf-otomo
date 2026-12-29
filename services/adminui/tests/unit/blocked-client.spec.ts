import { existsSync, readFileSync } from 'node:fs'
import { resolve } from 'node:path'

import { describe, expect, it } from 'vitest'

import { cardFrom, readDetails, targetOf } from '@/liveops/blockedClient'
import type { ClientUpdateBlock } from '@/liveops/clientUpdate'

/**
 * The blocked-client card, and its agreement with the SDK.
 *
 * The preview must match "the SDK fixture". The SDK's fixture is the 426
 * body and the `Target_FollowsTheAction` table in `UpdateGateTests.cs`. Rather than copy
 * them (a copy is a second fixture that can drift from the first), the first block below
 * reads that file and runs the SDK's own cases through this module's `targetOf`. If the
 * SDK's rule or its fixture changes and the preview does not, this fails.
 *
 * The file is outside `services/adminui`, so when the admin UI is built or tested on its
 * own the block is skipped and says why, rather than failing for a file that is not there.
 */

const SDK_TEST = resolve(process.cwd(), '../../sdk/csharp/Otomo.Sdk.Tests/UpdateGateTests.cs')
const haveSdk = existsSync(SDK_TEST)

/** The C# string literals of `const string Outdated = "..." + "...";`, joined and unescaped. */
function sdkOutdatedBody(source: string): Record<string, unknown> {
  const start = source.indexOf('private const string Outdated =')
  const end = source.indexOf(';', start)
  const literals = [...source.slice(start, end).matchAll(/"((?:[^"\\]|\\.)*)"/g)].map((match) =>
    match[1].replace(/\\"/g, '"').replace(/\\\\/g, '\\'),
  )
  return JSON.parse(literals.join('')) as Record<string, unknown>
}

/** The `[InlineData("action", "platform", want)]` rows of `Target_FollowsTheAction`. */
function sdkTargetCases(
  source: string,
): { action: string; platform: string; want: string | null }[] {
  return [...source.matchAll(/\[InlineData\("(\w+)", "(\w+)", (null|"[^"]*")\)\]/g)].map(
    (match) => ({
      action: match[1],
      platform: match[2],
      want: match[3] === 'null' ? null : match[3].slice(1, -1),
    }),
  )
}

describe.skipIf(!haveSdk)('agreement with the SDK fixture (UpdateGateTests.cs)', () => {
  const source = haveSdk ? readFileSync(SDK_TEST, 'utf8') : ''
  const body = haveSdk ? sdkOutdatedBody(source) : {}
  const error = body.error as { message: string; details: Record<string, unknown> }
  const cases = haveSdk ? sdkTargetCases(source) : []

  it('found the SDK fixture and its target table', () => {
    expect(error.details.reason).toBe('below_minimum')
    expect(cases.length).toBeGreaterThanOrEqual(5)
    expect(cases.map((c) => c.action)).toEqual(
      expect.arrayContaining(['url', 'store', 'steam', 'none']),
    )
  })

  it("reads the SDK's own 426 body into the card the SDK would act on", () => {
    const details = readDetails(error.details)
    const card = cardFrom(details, error.message, details.clientUpdate)

    expect(card.reason).toBe('below_minimum')
    expect(card.have).toBe('1.3.8')
    expect(card.minimum).toBe('1.4.0')
    expect(card.latest).toBe('1.4.2')
    expect(card.message).toBe('Update to keep playing.')
    expect(card.launcher).toBe('custom')
    expect(card.target).toBe('https://downloads.example.com/game')
    expect(card.missingTarget).toBe(false)
  })

  it.each(sdkTargetCases(haveSdk ? source : ''))(
    'opens the same thing as the SDK for a $action action on $platform',
    ({ action, platform, want }) => {
      const details = readDetails({ ...error.details, platform })
      const update = details.clientUpdate as ClientUpdateBlock
      update.action = { ...update.action, type: action }
      expect(targetOf(update, platform)).toBe(want)
    },
  )
})

describe('targetOf', () => {
  const block = (action: ClientUpdateBlock['action'], extra: Partial<ClientUpdateBlock> = {}) =>
    ({
      latest_version: '1.4.2',
      min_version: { default: '1.4.0' },
      launcher: 'none',
      action,
      message: { default: 'm' },
      support_url: null,
      store_links: { ios: 'https://apps.example.com/app' },
      steam_appid: null,
      ...extra,
    }) satisfies ClientUpdateBlock

  it('opens the action URL for a url action, whatever the platform', () => {
    const update = block({ type: 'url', url: 'https://dl.example.com/g' })
    expect(targetOf(update, 'windows')).toBe('https://dl.example.com/g')
    expect(targetOf(update, 'ios')).toBe('https://dl.example.com/g')
  })

  it("opens the platform's own store link, and nothing where it has none", () => {
    const update = block({ type: 'store' })
    expect(targetOf(update, 'ios')).toBe('https://apps.example.com/app')
    expect(targetOf(update, 'windows')).toBeNull()
  })

  it('runs steam://run/<appid> for a steam action, and nothing without an app id', () => {
    expect(targetOf(block({ type: 'steam' }, { steam_appid: 480 }), 'windows')).toBe(
      'steam://run/480',
    )
    expect(targetOf(block({ type: 'steam' }), 'windows')).toBeNull()
  })

  it('has no button for none, for an unknown action, or for no block at all', () => {
    expect(targetOf(block({ type: 'none' }), 'windows')).toBeNull()
    expect(targetOf(block({ type: 'teleport' }), 'windows')).toBeNull()
    expect(targetOf(null, 'windows')).toBeNull()
  })
})

describe('cardFrom', () => {
  const details = (clientUpdate: unknown, platform = 'windows') =>
    readDetails({
      reason: 'below_minimum',
      platform,
      have: '1.3.8',
      minimum: '1.4.0',
      latest: '1.4.2',
      release_id: 42,
      client_update: clientUpdate,
    })

  const base = {
    latest_version: '1.4.2',
    min_version: { default: '1.4.0' },
    launcher: 'custom',
    message: { default: 'Update to keep playing.' },
    support_url: 'https://help.example.com',
    store_links: { ios: 'https://apps.example.com/app' },
    steam_appid: null,
  }

  it('shows the message, the target and the facts a player is judged by', () => {
    const rendered = { ...base, action: { type: 'url', url: 'https://dl.example.com/g' } }
    const shown = details(rendered)
    const card = cardFrom(shown, 'Update to keep playing.', shown.clientUpdate)

    expect(card).toMatchObject({
      message: 'Update to keep playing.',
      target: 'https://dl.example.com/g',
      missingTarget: false,
      have: '1.3.8',
      minimum: '1.4.0',
      supportUrl: 'https://help.example.com',
    })
  })

  it('reports a missing target when a store action has no link for the platform', () => {
    // What the author wrote, and what the server renders for a platform with no link: the
    // server downgrades the action to none, so the rendered body alone could not say so.
    const authored = readDetails({
      client_update: { ...base, action: { type: 'store' } },
    }).clientUpdate
    const rendered = details({ ...base, action: { type: 'none' } }, 'windows')

    const card = cardFrom(rendered, 'Update to keep playing.', authored)

    expect(card.target).toBeNull()
    expect(card.authoredAction).toBe('store')
    expect(card.missingTarget).toBe(true)
  })

  it('is not a missing target when the author chose no button', () => {
    const none = { ...base, action: { type: 'none' } }
    const shown = details(none)
    const card = cardFrom(shown, 'm', shown.clientUpdate)
    expect(card.target).toBeNull()
    expect(card.missingTarget).toBe(false)
  })

  it('reports a missing target for a steam action with no app id', () => {
    const steam = { ...base, action: { type: 'steam' }, steam_appid: null }
    const shown = details(steam)
    expect(cardFrom(shown, 'm', shown.clientUpdate).missingTarget).toBe(true)
  })

  it('has a card for a release with no block at all', () => {
    const shown = readDetails({
      reason: 'below_minimum',
      platform: 'ios',
      have: '1.0.0',
      minimum: '1.2.0',
    })
    const card = cardFrom(
      shown,
      'This build is no longer supported. Update to 1.2.0 or newer.',
      null,
    )
    expect(card.target).toBeNull()
    expect(card.missingTarget).toBe(false)
    expect(card.message).toMatch(/1\.2\.0/)
  })
})

describe('readDetails', () => {
  it('reads a body leniently, with the platform falling back to default', () => {
    expect(readDetails(null)).toMatchObject({
      platform: 'default',
      releaseId: 0,
      clientUpdate: null,
    })
    expect(readDetails({ reason: 'missing_version', release_id: 7 })).toMatchObject({
      reason: 'missing_version',
      releaseId: 7,
    })
  })
})
