import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it } from 'vitest'

import { resetClient } from '@/api/client'
import { isStaleRelease } from '@/api/config'
import {
  getHeadGate,
  getPreviousGate,
  isPreviewRequired,
  isVersionsAdminOnly,
  previewClientUpdate,
  publishClientUpdate,
} from '@/api/clientUpdate'
import { ApiError } from '@/api/errors'
import { fieldOf, type ClientUpdateBlock } from '@/liveops/clientUpdate'
import { useSessionStore } from '@/stores/session'

/**
 * The client update client against the fixture API, whose bodies and refusals follow
 * `services/config/internal/api/client_update.go`: a release row states its block (R51), a
 * preview renders the 426 a client would get, and a republish is live_ops for wording, admin
 * for a minimum or the latest version, with a preview token to raise one (R14, R15).
 *
 * The fixture's channel state is shared by the tests in this file, so each reads the
 * current head first and none depends on an absolute release id.
 */

const CLIENT = { platform: 'ios', version: '1.3.8', launcher: 'custom', locale: '' }

beforeEach(async () => {
  resetClient()
  setActivePinia(createPinia())
  await fetch('/admin-auth/logout', { method: 'POST' })
})

async function signInAs(email: string): Promise<void> {
  await useSessionStore().signIn(email, 'x')
}

/** The live head and a copy of its block to edit. */
async function liveHead() {
  const head = await getHeadGate('live')
  expect(head?.clientUpdate).not.toBeNull()
  return { head: head!, block: structuredClone(head!.clientUpdate!) }
}

const refusal = async (promise: Promise<unknown>): Promise<ApiError> => {
  try {
    await promise
  } catch (error) {
    expect(error).toBeInstanceOf(ApiError)
    return error as ApiError
  }
  throw new Error('expected a refusal, got success')
}

describe('reading a channel head', () => {
  it('reads the head release with the block it carries, on a channel that has one', async () => {
    const head = await getHeadGate('live')

    expect(head?.channel).toBe('live')
    expect(head?.clientUpdate?.latest_version).toBe('1.4.2')
    expect(head?.clientUpdate?.min_version.default).toBe(head?.minClientVersion)
    expect(head?.clientUpdate?.action).toEqual({
      type: 'url',
      url: 'https://downloads.example.com/game',
    })
  })

  it('reads null for a release that carries no block', async () => {
    const head = await getHeadGate('dev')
    expect(head?.releaseId).toBeGreaterThan(0)
    expect(head?.clientUpdate).toBeNull()
  })

  it('refuses a channel that does not exist', async () => {
    const error = await refusal(getHeadGate('nowhere'))
    expect(error.status).toBe(400)
  })

  it('reads the release below another, which is what a rollback restores', async () => {
    const { head } = await liveHead()
    const previous = await getPreviousGate('live', head.releaseId)
    expect(previous?.releaseId).toBeLessThan(head.releaseId)
  })

  it('reads nothing below the first release', async () => {
    expect(await getPreviousGate('live', 1)).toBeNull()
  })
})

describe('previewing', () => {
  it('lets a client at or above the minimum through', async () => {
    const { head, block } = await liveHead()
    const preview = await previewClientUpdate('live', {
      baseReleaseId: head.releaseId,
      minClientVersion: head.minClientVersion,
      block,
      client: { ...CLIENT, platform: 'windows', version: head.minClientVersion },
    })

    expect(preview.decision).toBe('allow')
    expect(preview.details).toBeNull()
    expect(preview.message).toBe('')
  })

  it('renders the 426 a client below the platform minimum would get', async () => {
    const { head, block } = await liveHead()
    const preview = await previewClientUpdate('live', {
      baseReleaseId: head.releaseId,
      minClientVersion: head.minClientVersion,
      block,
      client: CLIENT,
    })

    expect(preview.decision).toBe('block')
    expect(preview.status).toBe(426)
    expect(preview.details).toMatchObject({
      reason: 'below_minimum',
      platform: 'ios',
      have: '1.3.8',
      minimum: '1.3.9',
      latest: '1.4.2',
    })
    expect(preview.message).toBe('A new version is required to keep playing.')
    expect(preview.details?.clientUpdate?.action.url).toBe('https://downloads.example.com/game')
  })

  it("answers in the sample client's language when the message has it", async () => {
    const { head, block } = await liveHead()
    const preview = await previewClientUpdate('live', {
      baseReleaseId: head.releaseId,
      minClientVersion: head.minClientVersion,
      block,
      client: { ...CLIENT, locale: 'ja-JP,ja;q=0.9,en;q=0.5' },
    })
    expect(preview.message).toBe('最新バージョンへのアップデートが必要です。')
  })

  it('blocks a client that sends no version at all', async () => {
    const { head, block } = await liveHead()
    const preview = await previewClientUpdate('live', {
      baseReleaseId: head.releaseId,
      minClientVersion: head.minClientVersion,
      block,
      client: { ...CLIENT, version: '' },
    })
    expect(preview.result).toBe('missing')
    expect(preview.details?.reason).toBe('missing_version')
  })

  it('renders a store action with no link for the platform as no button, not a dead one', async () => {
    const { head, block } = await liveHead()
    block.action = { type: 'store' }
    block.store_links = { android: 'https://apps.example.com/android/game' }

    const preview = await previewClientUpdate('live', {
      baseReleaseId: head.releaseId,
      minClientVersion: head.minClientVersion,
      block,
      client: CLIENT,
    })

    expect(preview.decision).toBe('block')
    expect(preview.details?.clientUpdate?.action.type).toBe('none')
  })

  it('previews a channel with no gate at the release minimum', async () => {
    const head = await getHeadGate('dev')
    const preview = await previewClientUpdate('dev', {
      baseReleaseId: head!.releaseId,
      minClientVersion: head!.minClientVersion,
      block: null,
      client: { ...CLIENT, platform: 'windows', version: '0.0.1' },
    })
    expect(preview.decision).toBe('block')
    expect(preview.message).toContain(head!.minClientVersion)
    expect(preview.details?.clientUpdate).toBeNull()
  })

  it('names the field the server refuses, so the page can put it under the right input', async () => {
    const { head, block } = await liveHead()
    block.action = { type: 'url', url: 'http://not-https.example.com' }

    const error = await refusal(
      previewClientUpdate('live', {
        baseReleaseId: head.releaseId,
        minClientVersion: head.minClientVersion,
        block,
        client: CLIENT,
      }),
    )

    expect(error.code).toBe('invalid_client_update')
    expect(fieldOf(error)).toBe('client_update.action.url')
  })

  it('mints a token that holds for the same block and changes with any edit', async () => {
    const { head, block } = await liveHead()
    const ask = (changed: ClientUpdateBlock) =>
      previewClientUpdate('live', {
        baseReleaseId: head.releaseId,
        minClientVersion: head.minClientVersion,
        block: changed,
        client: CLIENT,
      })

    const first = await ask(block)
    const again = await ask(structuredClone(block))
    const edited = await ask({ ...block, message: { ...block.message, default: 'Other words.' } })

    expect(first.previewId).toMatch(/^sha256:[0-9a-f]+$/)
    expect(again.previewId).toBe(first.previewId)
    expect(edited.previewId).not.toBe(first.previewId)
  })
})

describe('publishing', () => {
  it('lets live_ops change the wording and republishes the head with nothing else different', async () => {
    await signInAs('liveops@example.com')
    const { head, block } = await liveHead()
    block.message.default = 'Please update to keep playing.'

    const published = await publishClientUpdate('live', {
      baseReleaseId: head.releaseId,
      block,
      message: 'Reword the update message',
    })

    expect(published.releaseId).toBeGreaterThan(head.releaseId)
    expect(published.clientUpdate?.message.default).toBe('Please update to keep playing.')
    expect(published.clientUpdate?.min_version).toEqual(head.clientUpdate!.min_version)
    expect(published.message).toBe('Reword the update message')

    const now = await getHeadGate('live')
    expect(now?.releaseId).toBe(published.releaseId)
  })

  it('refuses live_ops a change to a minimum, naming the admin role', async () => {
    await signInAs('liveops@example.com')
    const { head, block } = await liveHead()
    block.min_version.ios = '1.0.0'

    const error = await refusal(
      publishClientUpdate('live', { baseReleaseId: head.releaseId, block, message: 'x' }),
    )

    expect(error.status).toBe(403)
    expect(isVersionsAdminOnly(error)).toBe(true)
    expect(fieldOf(error)).toBe('client_update.min_version')
  })

  it('refuses a viewer outright, and that is not the versions-are-admin-only refusal', async () => {
    await signInAs('viewer@example.com')
    const { head, block } = await liveHead()
    block.message.default = 'Words from a viewer.'

    const error = await refusal(
      publishClientUpdate('live', { baseReleaseId: head.releaseId, block, message: 'x' }),
    )

    expect(error.status).toBe(403)
    expect(isVersionsAdminOnly(error)).toBe(false)
  })

  it('refuses a raised minimum without a preview, and takes it with the preview of exactly that block', async () => {
    await signInAs('admin@example.com')
    const { head, block } = await liveHead()
    block.min_version.default = '1.2.0'
    block.min_version.ios = '1.3.9'

    const without = await refusal(
      publishClientUpdate('live', { baseReleaseId: head.releaseId, block, message: 'Raise' }),
    )
    expect(without.status).toBe(422)
    expect(isPreviewRequired(without)).toBe(true)

    const preview = await previewClientUpdate('live', {
      baseReleaseId: head.releaseId,
      minClientVersion: '1.2.0',
      block,
      client: CLIENT,
    })
    const published = await publishClientUpdate('live', {
      baseReleaseId: head.releaseId,
      block,
      previewId: preview.previewId,
      message: 'Raise the default minimum to 1.2.0',
    })

    expect(published.clientUpdate?.min_version.default).toBe('1.2.0')
    // The release's own minimum follows its block's default, as the server insists.
    expect(published.minClientVersion).toBe('1.2.0')
  })

  it('refuses a preview taken of a different block than the one being sent', async () => {
    await signInAs('admin@example.com')
    const { head, block } = await liveHead()
    const raised = structuredClone(block)
    raised.min_version.default = '1.3.0'
    const preview = await previewClientUpdate('live', {
      baseReleaseId: head.releaseId,
      minClientVersion: '1.3.0',
      block: raised,
      client: CLIENT,
    })

    // The block is edited after the preview: its token no longer matches.
    raised.message.default = 'Edited after the preview.'
    const error = await refusal(
      publishClientUpdate('live', {
        baseReleaseId: head.releaseId,
        block: raised,
        previewId: preview.previewId,
        message: 'x',
      }),
    )
    expect(isPreviewRequired(error)).toBe(true)
  })

  it('needs no preview to lower a minimum, so an incident is never slowed by one', async () => {
    await signInAs('admin@example.com')
    const { head, block } = await liveHead()
    block.min_version.ios = '1.0.0'

    const published = await publishClientUpdate('live', {
      baseReleaseId: head.releaseId,
      block,
      message: 'Lower the iOS minimum',
    })
    expect(published.clientUpdate?.min_version.ios).toBe('1.0.0')
  })

  it('removes the gate with a null block, again without a preview', async () => {
    await signInAs('admin@example.com')
    const { head } = await liveHead()

    const published = await publishClientUpdate('live', {
      baseReleaseId: head.releaseId,
      block: null,
      message: 'Remove the gate',
    })

    expect(published.clientUpdate).toBeNull()
    expect((await getHeadGate('live'))?.clientUpdate).toBeNull()
  })

  it('is refused when the channel moved since the head was read', async () => {
    await signInAs('admin@example.com')
    const head = (await getHeadGate('dev'))!
    const block: ClientUpdateBlock = {
      latest_version: '1.4.2',
      min_version: { default: head.minClientVersion },
      launcher: 'none',
      action: { type: 'none' },
      message: { default: 'Update to keep playing.' },
      support_url: null,
      store_links: {},
      steam_appid: null,
    }

    const error = await refusal(
      publishClientUpdate('dev', { baseReleaseId: head.releaseId - 1, block, message: 'x' }),
    )
    expect(error.status).toBe(409)
    expect(isStaleRelease(error)).toBe(true)
  })

  it('refuses a block the server finds invalid, naming the field', async () => {
    await signInAs('admin@example.com')
    const head = (await getHeadGate('dev'))!
    const error = await refusal(
      publishClientUpdate('dev', {
        baseReleaseId: head.releaseId,
        block: {
          latest_version: '1.4',
          min_version: { default: head.minClientVersion },
          launcher: 'none',
          action: { type: 'none' },
          message: { default: 'x' },
          support_url: null,
          store_links: {},
          steam_appid: null,
        },
        message: 'x',
      }),
    )
    expect(error.code).toBe('invalid_client_update')
    expect(fieldOf(error)).toBe('client_update.latest_version')
  })

  it('refuses an audit note over 500 characters', async () => {
    await signInAs('admin@example.com')
    const head = (await getHeadGate('dev'))!
    const error = await refusal(
      publishClientUpdate('dev', {
        baseReleaseId: head.releaseId,
        block: null,
        message: 'x'.repeat(501),
      }),
    )
    expect(error.status).toBe(400)
    // The server names the field, and it is the note, not a field of the block.
    expect(error.details).toEqual({ field: 'message' })
    expect(error.message).toMatch(/500/)
  })
})
