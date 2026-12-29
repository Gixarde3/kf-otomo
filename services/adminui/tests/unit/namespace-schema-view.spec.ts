/* eslint-disable vue/one-component-per-file -- the host and the editor stub share this test file. */
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { http, HttpResponse } from 'msw'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter, RouterView, type Router } from 'vue-router'
import { defineComponent, h } from 'vue'
import { describe, expect, it, vi } from 'vitest'

import { server } from '@/mocks/server'
import { useSessionStore } from '@/stores/session'
import NamespaceSchemaView from '@/views/config/NamespaceSchemaView.vue'

/**
 * The schema page: who may edit, what a refused save shows, and the
 * lost-update guard.
 *
 * The CodeMirror editor is replaced by a textarea stub that keeps the same
 * contract (a `modelValue` string, a `readonly` flag, an `update:modelValue`
 * event) so the page's logic can be driven without measuring a real editor. The
 * API is the shared fixture server.
 */

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: true,
  IonButtons: true,
  IonBackButton: true,
  // The merge editor's own modal: stubbed as a plain element so its slot renders,
  // which is where the conflict's path, values and result live.
  IonModal: { template: '<div><slot /></div>' },
}

const RawJsonEditorStub = defineComponent({
  name: 'RawJsonEditor',
  props: {
    modelValue: { type: String, default: '' },
    readonly: { type: Boolean, default: false },
    ariaLabel: { type: String, default: '' },
  },
  emits: ['update:modelValue'],
  setup(props, { emit }) {
    return () =>
      h('textarea', {
        'data-testid': 'raw-editor',
        'aria-label': props.ariaLabel,
        readonly: props.readonly,
        value: props.modelValue,
        onInput: (event: Event) =>
          emit('update:modelValue', (event.target as HTMLTextAreaElement).value),
      })
  },
})

const Host = defineComponent({ components: { RouterView }, template: '<router-view />' })

interface Mounted {
  wrapper: VueWrapper
  router: Router
  view: VueWrapper
}

async function mountSchema(roles: string[]): Promise<Mounted> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useSessionStore()
  store.user = { id: 'usr_test', name: 'Test Operator', roles }
  store.status = 'authenticated'

  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/config', name: 'config-namespaces', component: { template: '<div />' } },
      {
        path: '/config/namespaces/:namespace',
        name: 'config-namespace-editor',
        component: { template: '<div />' },
      },
      {
        path: '/config/namespaces/:name/schema',
        name: 'config-namespace-schema',
        component: NamespaceSchemaView,
      },
    ],
  })
  await router.push('/config/namespaces/balance.weapons/schema')
  await router.isReady()

  const wrapper = mount(Host, {
    global: {
      plugins: [router, pinia],
      stubs: { ...IONIC_STUBS, RawJsonEditor: RawJsonEditorStub },
      renderStubDefaultSlot: true,
    },
  })
  await flushPromises()
  return { wrapper, router, view: wrapper.findComponent(NamespaceSchemaView) }
}

async function editAndSave(view: VueWrapper, json: string): Promise<void> {
  await view.get('[data-testid="schema-edit"]').trigger('click')
  await view.get('[data-testid="raw-editor"]').setValue(json)
  await view.get('[data-testid="schema-save"]').trigger('click')
  await flushPromises()
}

describe('NamespaceSchemaView edit gating', () => {
  it('shows an admin the Edit control', async () => {
    const { view } = await mountSchema(['admin'])
    expect(view.find('[data-testid="schema-edit"]').exists()).toBe(true)
    expect(view.get('[data-testid="raw-editor"]').element.hasAttribute('readonly')).toBe(true)
  })

  it('never shows Edit to a viewer', async () => {
    const { view } = await mountSchema(['viewer'])
    expect(view.find('[data-testid="schema-edit"]').exists()).toBe(false)
    expect(view.find('[data-testid="schema-save"]').exists()).toBe(false)
  })

  it('lets live_ops edit, and their save is a proposal rather than a version', async () => {
    const { view } = await mountSchema(['live_ops'])
    await view.get('[data-testid="schema-edit"]').trigger('click')

    expect(view.get('[data-testid="schema-save"]').text()).toBe('Propose change')
    expect(view.find('[data-testid="schema-proposes"]').exists()).toBe(true)
    expect(view.find('[data-testid="schema-proposal-message"]').exists()).toBe(true)
  })

  it('sends a live_ops save to Review as a schema proposal and saves nothing', async () => {
    const { view } = await mountSchema(['live_ops'])
    await view.get('[data-testid="schema-edit"]').trigger('click')
    const raw = view.get('[data-testid="raw-editor"]')
    const original = (raw.element as HTMLTextAreaElement).value
    const loaded = JSON.parse(original) as Record<string, unknown>

    const sent: { body: Record<string, unknown> | null; patched: boolean } = {
      body: null,
      patched: false,
    }
    server.use(
      http.patch('/api/admin/config/namespaces/balance.weapons/schema', () => {
        sent.patched = true
        return HttpResponse.json({}, { status: 403 })
      }),
      http.post('/api/admin/config/proposals', async ({ request }) => {
        sent.body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json(
          {
            id: 31,
            kind: 'schema',
            channel: '',
            namespace: 'balance.weapons',
            status: 'pending',
            message: 'Name the table',
            payload: sent.body.payload,
            base_release_id: 0,
            base_schema_version: 3,
            summary: { changes: 1, warnings: [], breaking: [] },
            author_id: 'usr_test',
            author_name: 'Test Operator',
            created_at: '2026-09-22T10:00:00Z',
          },
          { status: 201 },
        )
      }),
    )

    await raw.setValue(JSON.stringify({ ...loaded, title: 'Weapons' }, null, 2))
    await view.get('[data-testid="schema-proposal-message"]').setValue('Name the table')
    await view.get('[data-testid="schema-save"]').trigger('click')
    await flushPromises()

    expect(sent.patched).toBe(false)
    expect(sent.body).toMatchObject({
      kind: 'schema',
      namespace: 'balance.weapons',
      payload: {
        changes: [{ op: 'set', path: ['title'], value: 'Weapons' }],
        message: 'Name the table',
      },
    })
    expect(view.get('[data-testid="schema-toast"]').text()).toContain('Proposal 31 sent to Review')
    // Nothing was saved, so the page shows the schema as it was.
    expect((view.get('[data-testid="raw-editor"]').element as HTMLTextAreaElement).value).toBe(
      original,
    )
    expect(view.find('[data-testid="schema-save"]').exists()).toBe(false)
  })
})

// Before the save paths: these never save, and they read the fixture schema as seeded.
describe('NamespaceSchemaView visual editor', () => {
  function rawSchema(view: VueWrapper): Record<string, { properties: Record<string, unknown> }> {
    const text = (view.get('[data-testid="raw-editor"]').element as HTMLTextAreaElement).value
    return { root: JSON.parse(text) as { properties: Record<string, unknown> } }
  }

  it('lists the schema fields read-only until Edit', async () => {
    const { view } = await mountSchema(['admin'])
    const visual = view.get('[data-testid="visual-schema-editor"]')
    expect(visual.find('[data-testid="schema-field-damage"]').exists()).toBe(true)
    expect(visual.find('[data-testid="add-field"]').exists()).toBe(false)
    const name = visual.get('[data-testid="schema-field-damage"] [data-testid="field-name"]')
    expect(name.element.hasAttribute('readonly')).toBe(true)
  })

  it('writes a visual edit into the JSON', async () => {
    const { view } = await mountSchema(['admin'])
    await view.get('[data-testid="schema-edit"]').trigger('click')

    const max = view.get('[data-testid="schema-field-damage"] [data-testid="field-max"]')
    await max.setValue('250')
    await max.trigger('change')
    await view
      .get('[data-testid="schema-field-ammo"] [data-testid="field-required"]')
      .setValue(true)

    const schema = rawSchema(view).root as { properties: { damage: object }; required: string[] }
    expect(schema.properties.damage).toMatchObject({ maximum: 250, minimum: 0 })
    expect(schema.required).toEqual(['name', 'damage', 'range', 'ammo'])
  })

  it('redraws from a JSON edit and locks while the JSON does not parse', async () => {
    const { view } = await mountSchema(['admin'])
    await view.get('[data-testid="schema-edit"]').trigger('click')
    const raw = view.get('[data-testid="raw-editor"]')

    const next = JSON.stringify({ type: 'object', properties: { speed: { type: 'number' } } })
    await raw.setValue(next)
    expect(view.find('[data-testid="schema-field-speed"]').exists()).toBe(true)
    expect(view.find('[data-testid="schema-field-damage"]').exists()).toBe(false)

    await raw.setValue('{ "type": ')
    expect(view.get('[data-testid="schema-visual-locked"]').text()).toContain('Fix the JSON')
    // The last schema that parsed is still shown, and cannot be edited.
    expect(view.find('[data-testid="schema-field-speed"]').exists()).toBe(true)
    expect(view.find('[data-testid="add-field"]').exists()).toBe(false)
  })

  it('adds a table whose settings write x-otomo-key, labels and a reference', async () => {
    const { view } = await mountSchema(['admin'])
    await view.get('[data-testid="schema-edit"]').trigger('click')

    await view.get('[data-testid="add-field-type"]').setValue('table')
    await view.get('[data-testid="add-field"]').trigger('submit')
    const table = view.get('[data-testid="table-field"]')

    await table.get('[data-testid="add-column-type"]').setValue('integer')
    await table.get('[data-testid="add-column"]').trigger('submit')
    await view.get('[data-testid="table-key"]').setValue('column')

    const settings = view.get('[data-testid="column-settings-column"]')
    await settings.get('[data-testid="label-add"]').trigger('click')
    await settings.get('[data-testid="label-value"]').setValue('7')
    const label = settings.get('[data-testid="label-text"]')
    await label.setValue('Burn')
    await label.trigger('change')

    const namespace = view.get(
      '[data-testid="column-settings-column"] [data-testid="ref-namespace"]',
    )
    await namespace.setValue('balance.abilities')
    await namespace.trigger('change')

    const field = (rawSchema(view).root.properties as Record<string, Record<string, unknown>>).field
    expect(field).toEqual({
      type: 'array',
      'x-otomo-key': 'column',
      items: {
        type: 'object',
        properties: {
          column: {
            type: 'integer',
            'x-otomo-labels': { '7': 'Burn' },
            'x-otomo-ref': { namespace: 'balance.abilities', table: '/rows' },
          },
        },
      },
    })
  })
})

describe('NamespaceSchemaView save paths', () => {
  it('shows a server 400 above the editor and keeps the text', async () => {
    const { view } = await mountSchema(['admin'])
    const bad = JSON.stringify({ type: 12 }, null, 2)

    await editAndSave(view, bad)

    const error = view.get('[data-testid="schema-server-error"]')
    expect(error.text()).toContain('not a valid JSON Schema')
    // At the top, by the Save button: below a long schema it would be off screen.
    const order = error.element.compareDocumentPosition(
      view.get('[data-testid="raw-editor"]').element,
    )
    expect(order & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    // The editor still holds the document that was refused.
    expect((view.get('[data-testid="raw-editor"]').element as HTMLTextAreaElement).value).toBe(bad)
    expect(view.find('[data-testid="schema-toast"]').exists()).toBe(false)
  })

  it('shows a JSON parse error with its line and does not call the server', async () => {
    const { view } = await mountSchema(['admin'])
    let patchCalled = false
    server.use(
      http.patch('/api/admin/config/namespaces/balance.weapons/schema', () => {
        patchCalled = true
        return HttpResponse.json({}, { status: 200 })
      }),
    )

    await editAndSave(view, '{"a": 1,,}')

    expect(view.get('[data-testid="schema-parse-error"]').text()).toContain('Line 1')
    expect(patchCalled).toBe(false)
  })

  it('sends the loaded version as a change set and opens the merge editor on conflicts', async () => {
    const { view } = await mountSchema(['admin'])
    await view.get('[data-testid="schema-edit"]').trigger('click')

    // Edit the loaded schema by one keyword, so the change set is one change.
    const loaded = JSON.parse(
      (view.get('[data-testid="raw-editor"]').element as HTMLTextAreaElement).value,
    ) as Record<string, unknown>
    await view
      .get('[data-testid="raw-editor"]')
      .setValue(JSON.stringify({ ...loaded, title: 'Weapons' }, null, 2))

    // A holder rather than a bare `let`: an assignment inside the interceptor's
    // callback is not something the compiler's control-flow analysis follows.
    const sent: { body: Record<string, unknown> | null } = { body: null }
    server.use(
      // Config refuses the set under its row lock: an admin saved v4 after this
      // page loaded v3, and they also touched `title`.
      http.patch('/api/admin/config/namespaces/balance.weapons/schema', async ({ request }) => {
        sent.body = (await request.json()) as Record<string, unknown>
        return HttpResponse.json(
          {
            error: {
              code: 'conflicts',
              message: 'some parts of the schema changed since you loaded it',
              request_id: 'req_test',
              details: {
                schema: {
                  namespace: 'balance.weapons',
                  schema_version: 4,
                  schema: { ...loaded, title: 'Weapon' },
                  created_by: 'usr_other',
                  created_by_name: 'Ana Ruiz',
                  created_at: '2026-09-22T10:00:00Z',
                },
                conflicts: [
                  {
                    change: 0,
                    path: ['title'],
                    op: 'set',
                    was: loaded.title ?? null,
                    current: 'Weapon',
                    was_present: loaded.title !== undefined,
                    current_present: true,
                    reason: 'this element changed since this editor loaded it',
                    last_changed_by: { revision: 4, actor: 'Ana Ruiz' },
                  },
                ],
                saves: [
                  {
                    revision: 4,
                    actor: 'Ana Ruiz',
                    at: '2026-09-22T10:00:00Z',
                    base_version: 3,
                  },
                ],
              },
            },
          },
          { status: 409 },
        )
      }),
    )

    await view.get('[data-testid="schema-save"]').trigger('click')
    await flushPromises()

    // The version this page loaded travels with the changes, not inside them.
    expect(sent.body?.base_schema_version).toBe(3)
    expect(Array.isArray(sent.body?.changes)).toBe(true)

    // The merge editor shows the element, their value and who has it; no
    // reload-or-overwrite choice exists for a schema any more (design/18 §2.5).
    const dialog = view.get('[data-testid="merge-conflicts"]')
    expect(dialog.text()).toContain('title')
    expect(dialog.text()).toContain('Ana Ruiz')
    expect(dialog.text()).toContain('Weapon')
    expect(view.find('[data-testid="schema-conflict-save-anyway"]').exists()).toBe(false)
  })

  it('lists the broken keys or references Config refused, located', async () => {
    const { view } = await mountSchema(['admin'])
    server.use(
      http.patch('/api/admin/config/namespaces/balance.weapons/schema', () =>
        HttpResponse.json(
          {
            error: {
              code: 'validation_failed',
              message: "the schema's keys or references are broken: ...",
              request_id: 'req_test',
              details: {
                errors: [
                  {
                    source: 'schema',
                    pointer: '/properties/rows/x-otomo-key',
                    message: 'the key names column "nope", which the table does not have',
                  },
                ],
              },
            },
          },
          { status: 400 },
        ),
      ),
    )

    await editAndSave(view, JSON.stringify({ type: 'object', title: 'x' }, null, 2))

    expect(view.get('[data-testid="schema-server-error"]').text()).toContain('keys or references')
    expect(view.get('[data-testid="schema-findings"]').text()).toContain(
      'schema /properties/rows/x-otomo-key',
    )
    expect(view.find('[data-testid="schema-breaking"]').exists()).toBe(false)
  })

  it('warns about a breaking change and saves anyway only when asked', async () => {
    const { view } = await mountSchema(['admin'])
    const urls: string[] = []
    server.use(
      http.patch('/api/admin/config/namespaces/balance.weapons/schema', ({ request }) => {
        urls.push(request.url)
        if (!request.url.includes('accept_breaking=true')) {
          return HttpResponse.json(
            {
              error: {
                code: 'breaking_change',
                message: 'this schema would make 1 value(s) in existing data invalid',
                request_id: 'req_test',
                details: {
                  errors: [
                    { source: 'draft', pointer: '/rows/2', message: "missing property 'name'" },
                  ],
                  warnings: [],
                },
              },
            },
            { status: 409 },
          )
        }
        return HttpResponse.json({
          namespace: 'balance.weapons',
          schema_version: 9,
          schema: { type: 'object', title: 'y' },
          created_by: 'usr_test',
          created_by_name: 'Test Operator',
          created_at: '2026-11-27T10:00:00Z',
          saves: [],
          warnings: [{ source: 'draft', pointer: '/rows/2', message: "missing property 'name'" }],
        })
      }),
    )

    await editAndSave(view, JSON.stringify({ type: 'object', title: 'y' }, null, 2))

    const panel = view.get('[data-testid="schema-breaking"]')
    expect(panel.text()).toContain("draft /rows/2: missing property 'name'")
    // Nothing was saved: the editor is still open on the admin's text.
    expect(view.find('[data-testid="schema-toast"]').exists()).toBe(false)
    expect(urls).toHaveLength(1)

    await view.get('[data-testid="schema-save-anyway"]').trigger('click')
    await flushPromises()

    expect(urls[1]).toContain('accept_breaking=true')
    expect(view.get('[data-testid="schema-toast"]').text()).toContain('Schema v9 saved')
    expect(view.get('[data-testid="schema-warnings"]').text()).toContain('/rows/2')
    expect(view.find('[data-testid="schema-breaking"]').exists()).toBe(false)
  })

  it('saves as the next version and returns to read-only', async () => {
    // Last in the file: this one moves the fixture's schema version.
    const { view } = await mountSchema(['admin'])

    await editAndSave(view, JSON.stringify({ type: 'object' }, null, 2))

    expect(view.get('[data-testid="schema-toast"]').text()).toContain('Schema v4 saved')
    expect(view.get('[data-testid="raw-editor"]').element.hasAttribute('readonly')).toBe(true)
    expect(view.find('[data-testid="schema-edit"]').exists()).toBe(true)
  })
})

describe('NamespaceSchemaView unsaved-changes guard', () => {
  it('asks before leaving with edits and honours the answer', async () => {
    const { view, router } = await mountSchema(['admin'])
    await view.get('[data-testid="schema-edit"]').trigger('click')
    await view.get('[data-testid="raw-editor"]').setValue(JSON.stringify({ type: 'object' }))

    const confirm = vi.fn().mockReturnValue(false)
    vi.stubGlobal('confirm', confirm)
    await router.push('/config')
    expect(router.currentRoute.value.name).toBe('config-namespace-schema')

    confirm.mockReturnValue(true)
    await router.push('/config')
    expect(router.currentRoute.value.name).toBe('config-namespaces')
    vi.unstubAllGlobals()
  })
})
