/**
 * The client-side rules for row icons (design/17 UI-33).
 *
 * Config owns the authority (services/config/internal/api/images.go): it stores an
 * image only when its first bytes are a PNG or WebP signature, at most 4 MiB, and it
 * serves one back only on the same terms. These mirror those rules so a wrong file is
 * refused before it is sent, and so the mock handler can enforce the same rules.
 */

/** Config's `MaxImageBytes`. */
export const MAX_IMAGE_BYTES = 4 * 1024 * 1024

/** What the file picker offers. The server checks the bytes, not this. */
export const IMAGE_ACCEPT = 'image/png,image/webp'

const SHA256_RE = /^[0-9a-f]{64}$/

/** A value an image column can hold: Config's one spelling of a SHA-256. */
export function isImageHash(value: unknown): value is string {
  return typeof value === 'string' && SHA256_RE.test(value)
}

const PNG_SIGNATURE = [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]

/** `image/png`, `image/webp`, or null, from a file's first twelve bytes. */
export function imageTypeOf(head: Uint8Array): 'image/png' | 'image/webp' | null {
  if (head.length >= 8 && PNG_SIGNATURE.every((byte, index) => head[index] === byte)) {
    return 'image/png'
  }
  const ascii = (from: number, to: number): string =>
    String.fromCharCode(...head.subarray(from, to))
  if (head.length >= 12 && ascii(0, 4) === 'RIFF' && ascii(8, 12) === 'WEBP') return 'image/webp'
  return null
}

/** A sentence saying why the file cannot be an icon, or null when it can. */
export async function imageFileProblem(file: Blob): Promise<string | null> {
  if (file.size > MAX_IMAGE_BYTES) {
    return `That image is too large. An icon may be at most ${MAX_IMAGE_BYTES / 1024 / 1024} MiB.`
  }
  const head = new Uint8Array(await file.slice(0, 12).arrayBuffer())
  return imageTypeOf(head) === null ? 'An icon must be a PNG or WebP file.' : null
}

/**
 * The asset name for an uploaded icon: the file name without its extension, folded
 * into Config's name grammar (`^[a-z][a-z0-9_]{0,63}$`). A name that would not start
 * with a letter gets an `icon_` prefix. The name only labels the asset in the list;
 * the column stores the hash.
 */
export function imageAssetName(fileName: string): string {
  const base = fileName
    .replace(/\.(png|webp)$/i, '')
    .toLowerCase()
    .replace(/[^a-z0-9_]/g, '_')
  const named = /^[a-z]/.test(base) ? base : `icon_${base}`
  return named.slice(0, 64).replace(/_+$/, '') || 'icon'
}
