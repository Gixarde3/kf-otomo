import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import { ApiError } from '@/api/errors'
import { controlFor, isInlineKind } from '@/config/controls'
import {
  imageAssetName,
  imageFileProblem,
  imageTypeOf,
  isImageHash,
  MAX_IMAGE_BYTES,
} from '@/config/images'
import ImageField from '@/config/ImageField.vue'
import { iconColumnOf, rowIcon, searchRows, tableColumns } from '@/config/table'

/**
 * Row icons (design/17 UI-33): the rules mirrored from Config's images.go, the
 * control an `x-otomo-image` column gets, and the upload control's contract.
 */

const { uploadImage } = vi.hoisted(() => ({ uploadImage: vi.fn() }))
vi.mock('@/api/config', () => ({
  uploadImage,
  imageObjectUrl: () => Promise.resolve('blob:icon'),
}))

const PNG = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, 1, 2])
const WEBP = new TextEncoder().encode('RIFF\x10\x00\x00\x00WEBPVP8 ')
const HASH = 'ab'.repeat(32)

describe('imageTypeOf', () => {
  it('knows PNG and WebP by their signatures and nothing else', () => {
    expect(imageTypeOf(PNG)).toBe('image/png')
    expect(imageTypeOf(WEBP)).toBe('image/webp')
    expect(imageTypeOf(PNG.subarray(0, 7))).toBeNull()
    expect(imageTypeOf(new TextEncoder().encode('RIFF\x10\x00\x00\x00WAVEfmt '))).toBeNull()
    expect(imageTypeOf(new TextEncoder().encode('GIF89a......'))).toBeNull()
    expect(imageTypeOf(new TextEncoder().encode('<svg xmlns="">'))).toBeNull()
    expect(imageTypeOf(new Uint8Array())).toBeNull()
  })
})

describe('imageFileProblem', () => {
  it('accepts a PNG or WebP within the limit and names why anything else is refused', async () => {
    expect(await imageFileProblem(new Blob([PNG]))).toBeNull()
    expect(await imageFileProblem(new Blob([WEBP]))).toBeNull()
    expect(await imageFileProblem(new Blob(['<svg/>']))).toMatch(/PNG or WebP/)
    const big = new Blob([PNG, new Uint8Array(MAX_IMAGE_BYTES)])
    expect(await imageFileProblem(big)).toMatch(/too large/)
  })
})

describe('imageAssetName', () => {
  it('folds a file name into Config’s asset name grammar', () => {
    expect(imageAssetName('Knight Portrait.PNG')).toBe('knight_portrait')
    expect(imageAssetName('7-archer.webp')).toBe('icon_7_archer')
    expect(imageAssetName('.png')).toBe('icon')
    expect(imageAssetName(`${'a'.repeat(80)}.png`)).toHaveLength(64)
    for (const name of ['Knight Portrait.PNG', '7-archer.webp', '.png', '__.png']) {
      expect(imageAssetName(name)).toMatch(/^[a-z][a-z0-9_]{0,63}$/)
    }
  })
})

describe('isImageHash', () => {
  it('accepts only Config’s one spelling of a SHA-256', () => {
    expect(isImageHash(HASH)).toBe(true)
    expect(isImageHash(HASH.toUpperCase())).toBe(false)
    expect(isImageHash(HASH.slice(1))).toBe(false)
    expect(isImageHash(undefined)).toBe(false)
  })
})

describe('the image control', () => {
  it('is chosen for a string marked x-otomo-image, and edited in the cell', () => {
    expect(controlFor({ type: 'string', 'x-otomo-image': true })).toBe('image')
    expect(isInlineKind('image')).toBe(true)
  })

  it('ignores the keyword anywhere it does not describe a plain string', () => {
    expect(controlFor({ type: 'integer', 'x-otomo-image': true })).toBe('integer')
    expect(controlFor({ type: 'string', 'x-otomo-image': 'yes' })).toBe('string')
    expect(controlFor({ type: 'string', enum: ['a'], 'x-otomo-image': true })).toBe('enum')
  })
})

const tableSchema = {
  type: 'array',
  items: {
    type: 'object',
    properties: {
      id: { type: 'integer' },
      name: { type: 'string' },
      portrait: { type: 'string', 'x-otomo-image': true },
      banner: { type: 'string', 'x-otomo-image': true },
    },
  },
}

describe('row icons', () => {
  it('take the first image column, in column order', () => {
    const columns = tableColumns(tableSchema, undefined)
    expect(iconColumnOf(columns)).toBe('portrait')
    expect(iconColumnOf(tableColumns(tableSchema, { columns: ['banner'] }))).toBe('banner')
    expect(rowIcon({ portrait: HASH }, 'portrait')).toBe(HASH)
    expect(rowIcon({ portrait: HASH }, null)).toBeUndefined()
  })

  it('are absent from a table with no image column', () => {
    const plain = {
      type: 'array',
      items: { type: 'object', properties: { id: { type: 'integer' } } },
    }
    expect(iconColumnOf(tableColumns(plain, undefined))).toBeNull()
  })

  it('are not searched by default, since nobody types a hash', () => {
    const columns = tableColumns(tableSchema, undefined)
    const rows = [{ id: 1, name: 'Knight', portrait: HASH }]
    expect(searchRows(rows, columns, undefined, 'abab')).toEqual([])
    expect(searchRows(rows, columns, undefined, 'knight')).toEqual([0])
  })
})

describe('ImageField', () => {
  beforeEach(() => uploadImage.mockReset())

  async function choose(wrapper: ReturnType<typeof mount>, file: File): Promise<void> {
    const input = wrapper.get('[data-testid="image-file"]').element as HTMLInputElement
    Object.defineProperty(input, 'files', { value: [file], configurable: true })
    await wrapper.get('[data-testid="image-file"]').trigger('change')
    await flushPromises()
  }

  it('uploads the chosen file in image mode and writes its hash', async () => {
    uploadImage.mockResolvedValue({ pack: { sha256: HASH }, created: true })
    const wrapper = mount(ImageField, { props: { value: undefined, label: 'Icon' } })
    await choose(wrapper, new File([PNG], 'Knight.png', { type: 'image/png' }))
    expect(uploadImage).toHaveBeenCalledWith('knight', expect.any(File))
    expect(wrapper.emitted('update:value')).toEqual([[HASH]])
  })

  it('refuses a file that is not a PNG or WebP without sending it', async () => {
    const wrapper = mount(ImageField, { props: { value: undefined, label: 'Icon' } })
    await choose(wrapper, new File(['<svg/>'], 'icon.svg', { type: 'image/svg+xml' }))
    expect(uploadImage).not.toHaveBeenCalled()
    expect(wrapper.emitted('update:value')).toBeUndefined()
    expect(wrapper.get('[role="alert"]').text()).toMatch(/PNG or WebP/)
  })

  it('in a table cell, says why a file was refused in a toast and outlines the cell', async () => {
    const { activeToasts, clearToasts } = await import('@/composables/useToast')
    clearToasts()
    const wrapper = mount(ImageField, {
      props: { value: undefined, label: 'Icon, 3 · Mender', compact: true },
    })
    await choose(wrapper, new File(['<svg/>'], 'icon.svg', { type: 'image/svg+xml' }))
    expect(uploadImage).not.toHaveBeenCalled()
    expect(wrapper.classes()).toContain('image-field--problem')
    expect(activeToasts().value.map((toast) => toast.message)).toContainEqual(
      'Icon, 3 · Mender: icon.svg was not used. An icon must be a PNG or WebP file.',
    )
  })

  it('in a table cell, says so when Config refuses a file the browser let through', async () => {
    // Config checks the bytes again on upload: an older client, or a check that
    // drifted, still meets a refusal that has to be said out loud.
    const { activeToasts, clearToasts } = await import('@/composables/useToast')
    clearToasts()
    uploadImage.mockRejectedValueOnce(
      new ApiError({
        status: 415,
        code: 'unsupported_image',
        message: 'An image upload must be a PNG or WebP file.',
        requestId: 'req_test',
      }),
    )
    const wrapper = mount(ImageField, {
      props: { value: undefined, label: 'Icon, 3 · Mender', compact: true },
    })
    await choose(wrapper, new File([PNG], 'mender.png', { type: 'image/png' }))

    expect(uploadImage).toHaveBeenCalledOnce()
    expect(wrapper.emitted('update:value')).toBeUndefined()
    expect(wrapper.classes()).toContain('image-field--problem')
    expect(wrapper.attributes('title')).toBe('An image upload must be a PNG or WebP file.')
    expect(activeToasts().value.map((toast) => toast.message)).toContainEqual(
      'Icon, 3 · Mender: mender.png was not used. An image upload must be a PNG or WebP file.',
    )
    expect(wrapper.get('[data-testid="image-upload"]').attributes('disabled')).toBeUndefined()

    // A failure with no answer from Config gets a sentence of its own.
    uploadImage.mockRejectedValueOnce(new TypeError('Failed to fetch'))
    await choose(wrapper, new File([PNG], 'mender.png', { type: 'image/png' }))
    expect(activeToasts().value.map((toast) => toast.message)).toContainEqual(
      'Icon, 3 · Mender: mender.png was not used. The image could not be uploaded. Try again.',
    )

    // The next upload that succeeds clears the outline.
    uploadImage.mockResolvedValueOnce({ pack: { sha256: HASH }, created: true })
    await choose(wrapper, new File([PNG], 'mender.png', { type: 'image/png' }))
    expect(wrapper.classes()).not.toContain('image-field--problem')
    expect(wrapper.emitted('update:value')).toEqual([[HASH]])
  })

  it('in the form, shows a refusal from Config under the control', async () => {
    uploadImage.mockRejectedValueOnce(
      new ApiError({
        status: 413,
        code: 'body_too_large',
        message: 'An image may be at most 4 MiB.',
        requestId: null,
      }),
    )
    const wrapper = mount(ImageField, { props: { value: undefined, label: 'Icon' } })
    await choose(wrapper, new File([PNG], 'big.png', { type: 'image/png' }))
    expect(wrapper.get('[role="alert"]').text()).toBe('An image may be at most 4 MiB.')
  })

  it('clears the value, and offers no controls when disabled', async () => {
    const wrapper = mount(ImageField, { props: { value: HASH, label: 'Icon' } })
    await flushPromises()
    expect(wrapper.get('img').attributes('src')).toBe('blob:icon')
    await wrapper.get('[data-testid="image-clear"]').trigger('click')
    expect(wrapper.emitted('update:value')).toEqual([[undefined]])

    const readOnly = mount(ImageField, { props: { value: HASH, label: 'Icon', disabled: true } })
    expect(readOnly.find('[data-testid="image-upload"]').exists()).toBe(false)
    expect(readOnly.find('[data-testid="image-clear"]').exists()).toBe(false)
  })
})
