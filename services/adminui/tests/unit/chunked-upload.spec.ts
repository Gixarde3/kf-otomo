import { HttpResponse, http } from 'msw'
import { afterEach, describe, expect, it } from 'vitest'

import { chunkRetry, uploadPackChunked } from '@/api/config'
import { Sha256, sha256OfBlob } from '@/config/sha256'
import { server } from '@/mocks/server'

const UPLOADS = '/api/admin/config/assets/uploads'

async function webSha(bytes: Uint8Array<ArrayBuffer>): Promise<string> {
  const digest = await crypto.subtle.digest('SHA-256', bytes)
  return [...new Uint8Array(digest)].map((b) => b.toString(16).padStart(2, '0')).join('')
}

describe('the streaming SHA-256', () => {
  it('matches the published vectors and WebCrypto across block boundaries', async () => {
    const enc = new TextEncoder()
    expect(new Sha256().update(enc.encode('')).hex()).toBe(
      'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
    )
    expect(new Sha256().update(enc.encode('abc')).hex()).toBe(
      'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad',
    )
    for (const size of [55, 56, 63, 64, 65, 1000, 70000]) {
      const bytes = Uint8Array.from({ length: size }, (_, i) => (i * 31 + 7) & 0xff)
      expect(await sha256OfBlob(new Blob([bytes]), { sliceBytes: 97 })).toBe(await webSha(bytes))
    }
  })
})

describe('a chunked upload', () => {
  afterEach(() => {
    chunkRetry.pauseMs = 1000
  })

  it('resumes after a dropped connection and a lost answer, then completes', async () => {
    chunkRetry.pauseMs = 1
    const bytes = Uint8Array.from({ length: 23 }, (_, i) => i)
    let received: number[] = []
    let puts = 0
    const session = () => ({
      upload_id: 'ab'.repeat(16),
      received_bytes: received.length,
      chunk_max_bytes: 5,
      status: 'open',
    })
    server.use(
      http.post(UPLOADS, () => HttpResponse.json(session(), { status: 201 })),
      http.get(`${UPLOADS}/:id`, () => HttpResponse.json(session())),
      http.put(`${UPLOADS}/:id`, async ({ request }) => {
        puts += 1
        const start = Number(/^bytes (\d+)-/.exec(request.headers.get('Content-Range') ?? '')?.[1])
        const body = [...new Uint8Array(await request.arrayBuffer())]
        if (puts === 2) return HttpResponse.error() // the connection drops: nothing stored
        if (start !== received.length) {
          return HttpResponse.json(
            {
              error: {
                code: 'upload_offset_mismatch',
                message: 'x',
                request_id: 'r',
                details: { received_bytes: received.length },
              },
            },
            { status: 409 },
          )
        }
        received = received.concat(body)
        if (puts === 4) return HttpResponse.error() // stored, but the answer is lost
        return HttpResponse.json(session())
      }),
      http.post(`${UPLOADS}/:id/complete`, () =>
        HttpResponse.json(
          {
            ...session(),
            status: 'complete',
            created: true,
            asset: {
              asset_id: 'a1',
              pack_id: 'a1',
              name: 'big_pack',
              sha256: 'f'.repeat(64),
              size: 23,
              uploaded_by: 'x',
              uploaded_at: '2026-11-25T00:00:00Z',
            },
          },
          { status: 201 },
        ),
      ),
    )
    const phases: string[] = []
    const result = await uploadPackChunked('big_pack', new Blob([bytes]), {
      onPhase: (p) => phases.push(p),
    })

    expect(received).toEqual([...bytes])
    expect(result.created).toBe(true)
    expect(result.pack.name).toBe('big_pack')
    expect(phases).toEqual(['hashing', 'uploading'])
  })
})
