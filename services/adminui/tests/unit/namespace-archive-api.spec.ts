import { HttpResponse, http } from 'msw'
import { describe, expect, it } from 'vitest'

import { archiveNamespace, listNamespaces, unarchiveNamespace } from '@/api/config'
import { ApiError } from '@/api/errors'
import { describeFailure } from '@/api/messages'
import { server } from '@/mocks/server'

/**
 * The archive half of the Config client. Namespaces cannot be deleted, so these three
 * calls are the whole lifecycle: hide, show, restore. The default list must stay the
 * working set, and the paths and bodies are the ones services/config/internal/api/archive.go
 * serves.
 */

const ITEM = {
  name: 'ui.motd',
  audience: 'client',
  description: 'banner',
  latest_version: 2,
  draft: { revision: 3, updated_at: '2026-10-01T00:00:00Z', has_unpublished_changes: false },
  archived_at: null,
}

describe('listNamespaces and archived namespaces', () => {
  it('asks for the working set unless told otherwise', async () => {
    let seen = ''
    server.use(
      http.get('/api/admin/config/namespaces', ({ request }) => {
        seen = new URL(request.url).search
        return HttpResponse.json({ namespaces: [ITEM] })
      }),
    )

    await listNamespaces()
    expect(seen).toBe('')
    await listNamespaces({ includeArchived: false })
    expect(seen).toBe('')
    await listNamespaces({ includeArchived: true })
    expect(seen).toBe('?include_archived=1')
  })

  it('reads the archive state, and leaves it absent for an active namespace', async () => {
    server.use(
      http.get('/api/admin/config/namespaces', () =>
        HttpResponse.json({
          namespaces: [
            ITEM,
            {
              ...ITEM,
              name: 'sample.old',
              archived_at: '2026-11-06T10:00:00Z',
              archived_by_name: 'Ana Ruiz',
              archive_reason: 'sample data',
            },
          ],
        }),
      ),
    )

    const [active, archived] = await listNamespaces({ includeArchived: true })
    expect(active.archivedAt).toBeUndefined()
    expect(active.archiveReason).toBeUndefined()
    expect(archived).toMatchObject({
      archivedAt: '2026-11-06T10:00:00Z',
      archivedByName: 'Ana Ruiz',
      archiveReason: 'sample data',
    })
  })

  it('the fixture API hides an archived namespace until asked, and restores it', async () => {
    await archiveNamespace('balance.units', 'retired')

    const names = (list: { name: string }[]) => list.map((n) => n.name)
    expect(names(await listNamespaces())).not.toContain('balance.units')
    const all = await listNamespaces({ includeArchived: true })
    expect(all.find((n) => n.name === 'balance.units')).toMatchObject({ archiveReason: 'retired' })

    await unarchiveNamespace('balance.units')
    expect(names(await listNamespaces())).toContain('balance.units')
  })
})

describe('archiveNamespace and unarchiveNamespace', () => {
  it('POSTs to the namespace, encoded, with the trimmed reason', async () => {
    const seen: { path: string; body: unknown }[] = []
    server.use(
      http.post('/api/admin/config/namespaces/:ns/archive', async ({ request }) => {
        seen.push({ path: new URL(request.url).pathname, body: await request.json() })
        return HttpResponse.json({ ...ITEM, archived_at: '2026-11-06T10:00:00Z' })
      }),
    )

    const archived = await archiveNamespace('a b/c', '  sample data  ')
    expect(seen[0].path).toBe('/api/admin/config/namespaces/a%20b%2Fc/archive')
    expect(seen[0].body).toEqual({ reason: 'sample data' })
    expect(archived.archivedAt).toBe('2026-11-06T10:00:00Z')

    await archiveNamespace('ui.motd')
    expect(seen[1].body).toEqual({})
  })

  it('unarchive POSTs to /unarchive and returns the active namespace', async () => {
    let path = ''
    server.use(
      http.post('/api/admin/config/namespaces/:ns/unarchive', ({ request }) => {
        path = new URL(request.url).pathname
        return HttpResponse.json(ITEM)
      }),
    )

    const back = await unarchiveNamespace('ui.motd', 'needed again')
    expect(path).toBe('/api/admin/config/namespaces/ui.motd/unarchive')
    expect(back.archivedAt).toBeUndefined()
  })

  it('surfaces an unknown namespace as a 404 ApiError', async () => {
    const error = await archiveNamespace('no.such.ns').catch((e: unknown) => e)
    expect(error).toBeInstanceOf(ApiError)
    expect((error as ApiError).status).toBe(404)
  })

  it('explains the archived refusal in words', async () => {
    server.use(
      http.post('/api/admin/config/namespaces/:ns/archive', () =>
        HttpResponse.json(
          { error: { code: 'namespace_archived', message: 'x', request_id: 'r1' } },
          { status: 409 },
        ),
      ),
    )
    const error = await archiveNamespace('ui.motd').catch((e: unknown) => e)
    expect(describeFailure(error).summary).toContain('archived')
  })
})
