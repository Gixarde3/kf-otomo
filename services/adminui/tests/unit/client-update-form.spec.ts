import { describe, expect, it } from 'vitest'

import { ApiError } from '@/api/errors'
import {
  blankForm,
  blockFrom,
  canonicalBlock,
  changesVersions,
  compareVersions,
  effectiveMinimum,
  fieldOf,
  formFrom,
  LIMITS,
  raisesMinimum,
  readBlock,
  validateForm,
  type ClientUpdateBlock,
  type ClientUpdateForm,
} from '@/liveops/clientUpdate'

/**
 * The client update form's rules, on their own. The rules are the server's
 * (`services/gatepolicy/clientgate`), restated so the form refuses what the API would;
 * these cases pin each one by the JSON path the server would name for the same fault.
 */

/** The block from design/23-update-gate.md §2.1: valid, with a url action. */
const SAMPLE: ClientUpdateBlock = {
  latest_version: '1.4.2',
  min_version: { default: '1.4.0', windows: '1.4.0', ios: '1.3.9', android: '1.3.9' },
  launcher: 'custom',
  action: { type: 'url', url: 'https://game.example.com/download' },
  message: {
    default: 'A new version is required.',
    en: 'A new version is required to play online.',
    ja: '最新バージョンへのアップデートが必要です。',
  },
  support_url: 'https://game.example.com/support',
  store_links: {
    windows: 'https://game.example.com/download',
    ios: 'https://apps.apple.com/app/id000000000',
  },
  steam_appid: null,
}

function valid(): ClientUpdateForm {
  return formFrom(SAMPLE, '1.4.0')
}

function withForm(change: (form: ClientUpdateForm) => void): ClientUpdateForm {
  const form = valid()
  change(form)
  return form
}

describe('the form and the block', () => {
  it('round-trips a block through the form without changing it', () => {
    expect(canonicalBlock(blockFrom(valid()))).toBe(canonicalBlock(SAMPLE))
  })

  it('starts a channel with no block at its own minimum, with no button', () => {
    const form = blankForm('1.2.0')
    expect(form.defaultMin).toBe('1.2.0')
    expect(form.latestVersion).toBe('1.2.0')
    expect(form.actionType).toBe('none')
    expect(form.messageDefault).toBe('')
  })

  it('falls back to a usable minimum when the release has none to give', () => {
    expect(blankForm('').defaultMin).toBe('1.0.0')
    expect(blankForm('not-a-version').defaultMin).toBe('1.0.0')
  })

  it('sends what was validated: trimmed, with rows that name nothing dropped', () => {
    const form = withForm((f) => {
      f.latestVersion = ' 1.4.2 '
      f.messages.push({ key: '  ', value: 'nobody is listening' })
      f.storeLinks.push({ key: '', value: '' })
    })
    const block = blockFrom(form)
    expect(block.latest_version).toBe('1.4.2')
    expect(Object.keys(block.message).sort()).toEqual(['default', 'en', 'ja'])
    expect(Object.keys(block.store_links).sort()).toEqual(['ios', 'windows'])
  })

  it('carries a URL only for a url action, and an app id only for a steam action', () => {
    const store = blockFrom(withForm((f) => (f.actionType = 'store')))
    expect(store.action).toEqual({ type: 'store' })
    expect(store.steam_appid).toBeNull()

    const steam = blockFrom(
      withForm((f) => {
        f.actionType = 'steam'
        f.steamAppId = '480'
      }),
    )
    expect(steam.action).toEqual({ type: 'steam' })
    expect(steam.steam_appid).toBe(480)
  })

  it('sends no support URL when the field is blank', () => {
    expect(blockFrom(withForm((f) => (f.supportUrl = '  '))).support_url).toBeNull()
  })
})

describe('validateForm', () => {
  it('accepts the design document sample', () => {
    expect(validateForm(valid())).toEqual({})
  })

  it.each([
    [
      'latest_version',
      (f: ClientUpdateForm) => (f.latestVersion = '1.4'),
      'client_update.latest_version',
    ],
    [
      'latest_version with text',
      (f: ClientUpdateForm) => (f.latestVersion = 'v1.4.2'),
      'client_update.latest_version',
    ],
    [
      'default minimum',
      (f: ClientUpdateForm) => (f.defaultMin = ''),
      'client_update.min_version.default',
    ],
    [
      'default minimum above latest',
      (f: ClientUpdateForm) => (f.defaultMin = '1.5.0'),
      'client_update.min_version.default',
    ],
    [
      'a platform minimum',
      (f: ClientUpdateForm) => (f.platformMins[0].value = 'x.y.z'),
      'client_update.min_version.android',
    ],
    [
      'a platform minimum above latest',
      (f: ClientUpdateForm) => (f.platformMins[0].value = '2.0.0'),
      'client_update.min_version.android',
    ],
  ])('refuses a bad %s', (_name, change, field) => {
    expect(Object.keys(validateForm(withForm(change)))).toContain(field)
  })

  it('refuses default as a platform row, an unknown platform, and a platform twice', () => {
    const errors = validateForm(
      withForm((f) => {
        f.platformMins = [
          { key: 'default', value: '1.0.0' },
          { key: 'playstation', value: '1.0.0' },
          { key: 'ios', value: '1.0.0' },
          { key: 'ios', value: '1.0.0' },
        ]
      }),
    )
    // The row named default is a fault of the list, and leaves the real default field alone.
    expect(errors['client_update.min_version']).toMatch(/own field/i)
    expect(errors['client_update.min_version.default']).toBeUndefined()
    expect(errors['client_update.min_version.playstation']).toMatch(/platform/i)
    expect(errors['client_update.min_version.ios']).toMatch(/twice/i)
  })

  describe('the action', () => {
    it('needs an https URL for a url action', () => {
      for (const url of [
        '',
        'http://example.com/x',
        'ftp://example.com',
        'example.com',
        'https://',
      ]) {
        const errors = validateForm(withForm((f) => (f.actionUrl = url)))
        expect(errors['client_update.action.url'], url).toBeDefined()
      }
    })

    it('refuses a URL over the length limit', () => {
      const long = `https://example.com/${'a'.repeat(LIMITS.url)}`
      expect(
        validateForm(withForm((f) => (f.actionUrl = long)))['client_update.action.url'],
      ).toBeDefined()
    })

    it('needs an app id from 1 to the maximum for a steam action', () => {
      for (const id of ['', '0', '-4', '1.5', 'abc', String(LIMITS.steamAppId + 1)]) {
        const errors = validateForm(
          withForm((f) => {
            f.actionType = 'steam'
            f.steamAppId = id
          }),
        )
        expect(errors['client_update.steam_appid'], id).toBeDefined()
      }
      const ok = validateForm(
        withForm((f) => {
          f.actionType = 'steam'
          f.steamAppId = String(LIMITS.steamAppId)
        }),
      )
      expect(ok['client_update.steam_appid']).toBeUndefined()
    })

    it('needs at least one store link for a store action', () => {
      const errors = validateForm(
        withForm((f) => {
          f.actionType = 'store'
          f.storeLinks = []
        }),
      )
      expect(errors['client_update.store_links']).toBeDefined()
    })

    it('asks for nothing more of a none action', () => {
      const errors = validateForm(
        withForm((f) => {
          f.actionType = 'none'
          f.actionUrl = ''
          f.storeLinks = []
        }),
      )
      expect(errors).toEqual({})
    })
  })

  describe('the message', () => {
    it('needs a default of 1 to 500 characters', () => {
      expect(
        validateForm(withForm((f) => (f.messageDefault = '   ')))['client_update.message.default'],
      ).toBeDefined()
      expect(
        validateForm(withForm((f) => (f.messageDefault = 'x'.repeat(501))))[
          'client_update.message.default'
        ],
      ).toBeDefined()
      expect(
        validateForm(withForm((f) => (f.messageDefault = 'x'.repeat(500))))[
          'client_update.message.default'
        ],
      ).toBeUndefined()
    })

    it('counts characters the way a person does, not bytes', () => {
      // 500 Japanese characters are 1500 bytes and still within the limit.
      const ok = validateForm(withForm((f) => (f.messageDefault = 'あ'.repeat(500))))
      expect(ok['client_update.message.default']).toBeUndefined()
      const over = validateForm(withForm((f) => (f.messageDefault = '😀'.repeat(501))))
      expect(over['client_update.message.default']).toBeDefined()
    })

    it('refuses a locale that is not a language tag, a blank one, and a repeat', () => {
      const errors = validateForm(
        withForm((f) => {
          f.messages = [
            { key: 'english please', value: 'x' },
            { key: 'fr', value: '  ' },
            { key: 'de', value: 'a' },
            { key: 'de', value: 'b' },
          ]
        }),
      )
      expect(errors['client_update.message.english please']).toBeDefined()
      expect(errors['client_update.message.fr']).toBeDefined()
      expect(errors['client_update.message.de']).toMatch(/twice/i)
    })

    it('allows ten languages besides the default and refuses an eleventh', () => {
      const rows = (count: number) =>
        Array.from({ length: count }, (_value, index) => ({
          key: `l${String.fromCharCode(97 + index)}x`,
          value: 'text',
        }))
      expect(
        validateForm(withForm((f) => (f.messages = rows(LIMITS.locales))))['client_update.message'],
      ).toBeUndefined()
      expect(
        validateForm(withForm((f) => (f.messages = rows(LIMITS.locales + 1))))[
          'client_update.message'
        ],
      ).toBeDefined()
    })
  })

  it('refuses a support URL that is not https, and accepts none at all', () => {
    expect(
      validateForm(withForm((f) => (f.supportUrl = 'http://x.example/help')))[
        'client_update.support_url'
      ],
    ).toBeDefined()
    expect(
      validateForm(withForm((f) => (f.supportUrl = '')))['client_update.support_url'],
    ).toBeUndefined()
  })

  it('refuses a store link for an unknown platform or without https, and a platform twice', () => {
    const errors = validateForm(
      withForm((f) => {
        f.storeLinks = [
          { key: 'switch', value: 'https://s.example/x' },
          { key: 'ios', value: 'http://apps.example/x' },
          { key: 'android', value: 'https://play.example/a' },
          { key: 'android', value: 'https://play.example/b' },
        ]
      }),
    )
    expect(errors['client_update.store_links.switch']).toBeDefined()
    expect(errors['client_update.store_links.ios']).toMatch(/https/i)
    expect(errors['client_update.store_links.android']).toMatch(/twice/i)
  })

  it('names the same path for a fault as the server does, so a refusal from either lands on one input', () => {
    const errors = validateForm(withForm((f) => (f.platformMins[0].value = '??')))
    expect(Object.keys(errors)).toEqual(['client_update.min_version.android'])
  })
})

describe('who may change what', () => {
  const next = (change: (block: ClientUpdateBlock) => void): ClientUpdateBlock => {
    const copy = structuredClone(SAMPLE)
    change(copy)
    return copy
  }

  it('compares versions numerically, not as text', () => {
    expect(compareVersions('1.10.0', '1.9.0')).toBe(1)
    expect(compareVersions('1.4.0', '1.4.0')).toBe(0)
    expect(compareVersions('0.9.9', '1.0.0')).toBe(-1)
  })

  it('reads a platform minimum, then the block default, then the release minimum', () => {
    expect(effectiveMinimum(SAMPLE, '1.0.0', 'ios')).toBe('1.3.9')
    expect(effectiveMinimum(SAMPLE, '1.0.0', 'linux')).toBe('1.4.0')
    expect(effectiveMinimum(null, '1.2.0', 'windows')).toBe('1.2.0')
  })

  it('counts a higher minimum on any platform as a raise', () => {
    expect(
      raisesMinimum(
        SAMPLE,
        '1.4.0',
        next((b) => (b.min_version.ios = '1.4.0')),
        '1.4.0',
      ),
    ).toBe(true)
    expect(
      raisesMinimum(
        SAMPLE,
        '1.4.0',
        next((b) => (b.min_version.default = '1.4.1')),
        '1.4.1',
      ),
    ).toBe(true)
  })

  it('does not count lowering, a wording change, or removing the gate as a raise', () => {
    expect(
      raisesMinimum(
        SAMPLE,
        '1.4.0',
        next((b) => (b.min_version.ios = '1.0.0')),
        '1.4.0',
      ),
    ).toBe(false)
    expect(
      raisesMinimum(
        SAMPLE,
        '1.4.0',
        next((b) => (b.message.default = 'New words')),
        '1.4.0',
      ),
    ).toBe(false)
    expect(raisesMinimum(SAMPLE, '1.4.0', null, '1.3.0')).toBe(false)
  })

  it('counts a first gate above the release minimum as a raise', () => {
    expect(raisesMinimum(null, '1.0.0', SAMPLE, '1.4.0')).toBe(true)
  })

  it('treats a changed minimum or latest version as an admin change, and wording as live_ops', () => {
    expect(
      changesVersions(
        SAMPLE,
        next((b) => (b.min_version.windows = '1.4.1')),
      ),
    ).toBe(true)
    expect(
      changesVersions(
        SAMPLE,
        next((b) => (b.latest_version = '1.5.0')),
      ),
    ).toBe(true)
    expect(
      changesVersions(
        SAMPLE,
        next((b) => (b.message.default = 'Other words')),
      ),
    ).toBe(false)
    expect(
      changesVersions(
        SAMPLE,
        next((b) => (b.action = { type: 'none' })),
      ),
    ).toBe(false)
    expect(
      changesVersions(
        SAMPLE,
        next((b) => (b.launcher = 'steam')),
      ),
    ).toBe(false)
  })

  it('treats adding or removing a gate as a versions change', () => {
    expect(changesVersions(null, SAMPLE)).toBe(true)
    expect(changesVersions(SAMPLE, null)).toBe(true)
    expect(changesVersions(null, null)).toBe(false)
  })

  it('sees two equal blocks as equal however their keys were ordered', () => {
    const reordered = JSON.parse(
      '{"steam_appid":null,"store_links":{"ios":"https://apps.apple.com/app/id000000000","windows":"https://game.example.com/download"},"support_url":"https://game.example.com/support","message":{"ja":"最新バージョンへのアップデートが必要です。","en":"A new version is required to play online.","default":"A new version is required."},"action":{"url":"https://game.example.com/download","type":"url"},"launcher":"custom","min_version":{"android":"1.3.9","ios":"1.3.9","windows":"1.4.0","default":"1.4.0"},"latest_version":"1.4.2"}',
    ) as ClientUpdateBlock
    expect(canonicalBlock(reordered)).toBe(canonicalBlock(SAMPLE))
  })
})

describe('readBlock', () => {
  it('reads a stored block and treats anything else as no gate', () => {
    expect(readBlock(SAMPLE)).toEqual(SAMPLE)
    expect(readBlock(null)).toBeNull()
    expect(readBlock('text')).toBeNull()
    expect(readBlock([1, 2])).toBeNull()
  })

  it('gives a missing member its empty form, as the enforcers do', () => {
    const block = readBlock({ latest_version: '1.0.0', min_version: { default: '1.0.0' } })
    expect(block?.launcher).toBe('none')
    expect(block?.action).toEqual({ type: 'none' })
    expect(block?.message).toEqual({})
    expect(block?.steam_appid).toBeNull()
  })
})

describe('fieldOf', () => {
  const refusal = (message: string, details: unknown) =>
    new ApiError({ status: 400, code: 'invalid_client_update', message, requestId: null, details })

  it('takes the path from the refusal details', () => {
    expect(fieldOf(refusal('whatever', { field: 'client_update.action.url' }))).toBe(
      'client_update.action.url',
    )
  })

  it('falls back to the path the message begins with', () => {
    expect(fieldOf(refusal('client_update.message.ja must be 1 to 500 characters', null))).toBe(
      'client_update.message.ja',
    )
  })

  it('has no field for an error that names none', () => {
    expect(fieldOf(refusal('the service is down', null))).toBeNull()
    expect(fieldOf(new Error('not an ApiError'))).toBeNull()
  })
})
