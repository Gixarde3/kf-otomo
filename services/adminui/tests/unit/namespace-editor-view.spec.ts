import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'
import { defineComponent, h } from 'vue'
import { http, HttpResponse } from 'msw'
import { describe, expect, it, vi } from 'vitest'

import SchemaField from '@/config/SchemaField.vue'
import { server } from '@/mocks/server'
import VersionsTab from '@/config/VersionsTab.vue'
import { useSessionStore } from '@/stores/session'
import NamespaceEditorView from '@/views/config/NamespaceEditorView.vue'

/**
 * The editor's role gating and its URL-backed version selection.
 *
 * The CodeMirror editor is a textarea stub with the same contract, and Ionic is
 * stubbed: the interesting facts are which controls exist for a role, whether a
 * field is disabled, and what a selection writes into the URL. The rows and the
 * diff come from the shared fixture API.
 */

const IONIC_STUBS = {
  IonPage: true,
  IonHeader: true,
  IonToolbar: true,
  IonMenuButton: true,
  IonBackButton: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: true,
  IonButtons: true,
  IonSegment: true,
  IonSegmentButton: true,
  IonModal: true,
  IonItem: true,
  IonLabel: true,
  IonList: true,
  IonNote: true,
  IonInput: true,
  IonSelect: true,
  IonSelectOption: true,
  IonToggle: true,
  IonText: true,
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

interface Mounted {
  wrapper: VueWrapper
  router: Router
}

async function mountEditor(roles: string[], path: string): Promise<Mounted> {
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
        component: NamespaceEditorView,
      },
      {
        path: '/config/namespaces/:name/schema',
        name: 'config-namespace-schema',
        component: { template: '<div />' },
      },
    ],
  })
  await router.push(path)
  await router.isReady()

  const wrapper = mount(NamespaceEditorView, {
    global: {
      plugins: [router, pinia],
      stubs: { ...IONIC_STUBS, RawJsonEditor: RawJsonEditorStub },
      renderStubDefaultSlot: true,
    },
  })
  await flushPromises()
  return { wrapper, router }
}

describe('NamespaceEditorView role gating', () => {
  it('renders a viewer a read-only editor with no mutating controls', async () => {
    const { wrapper } = await mountEditor(['viewer'], '/config/namespaces/balance.weapons')

    expect(wrapper.find('[data-testid="save-draft"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="create-version"]').exists()).toBe(false)

    const fields = wrapper.findAllComponents(SchemaField)
    expect(fields.length).toBeGreaterThan(0)
    expect(fields.every((field) => field.props('disabled') === true)).toBe(true)
  })

  it('gives a viewer the JSON tab read-only', async () => {
    const { wrapper } = await mountEditor(['viewer'], '/config/namespaces/balance.weapons?tab=raw')

    const editor = wrapper.get('[data-testid="raw-editor"]')
    expect(editor.element.hasAttribute('readonly')).toBe(true)
  })

  it('lets live_ops edit and cut a version', async () => {
    const { wrapper } = await mountEditor(['live_ops'], '/config/namespaces/balance.weapons')

    expect(wrapper.find('[data-testid="save-draft"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="create-version"]').exists()).toBe(true)
    const fields = wrapper.findAllComponents(SchemaField)
    expect(fields.length).toBeGreaterThan(0)
    expect(fields.every((field) => field.props('disabled') === false)).toBe(true)
  })
})

describe('NamespaceEditorView versions tab', () => {
  it('reads a version diff deep link back out of the URL', async () => {
    const { wrapper, router } = await mountEditor(
      ['viewer'],
      '/config/namespaces/balance.weapons?tab=versions&from=10&to=draft',
    )

    expect(router.currentRoute.value.query.tab).toBe('versions')
    expect(router.currentRoute.value.query.from).toBe('10')
    expect(router.currentRoute.value.query.to).toBe('draft')

    const versions = wrapper.findComponent(VersionsTab)
    expect(versions.exists()).toBe(true)
    expect(versions.props('from')).toBe('10')
    expect(versions.props('to')).toBe('draft')
  })

  it('writes a row selection into the URL and replaces the older ref', async () => {
    const { wrapper, router } = await mountEditor(
      ['viewer'],
      '/config/namespaces/balance.weapons?tab=versions',
    )
    const versions = wrapper.findComponent(VersionsTab)

    versions.vm.$emit('select', '10')
    await flushPromises()
    expect(router.currentRoute.value.query.from).toBe('10')
    expect(router.currentRoute.value.query.to).toBeUndefined()

    versions.vm.$emit('select', '11')
    await flushPromises()
    expect(router.currentRoute.value.query.from).toBe('10')
    expect(router.currentRoute.value.query.to).toBe('11')
    expect(router.currentRoute.value.query.tab).toBe('versions')

    // A third pick keeps the two most recent, so `10` is dropped and the newest
    // click is always the `to` side.
    versions.vm.$emit('select', 'draft')
    await flushPromises()
    expect(router.currentRoute.value.query.from).toBe('11')
    expect(router.currentRoute.value.query.to).toBe('draft')
  })
})

describe('NamespaceEditorView chrome', () => {
  it('has a normal tab bar under the title and no back arrow (the breadcrumb is the way back)', async () => {
    const { wrapper } = await mountEditor(['live_ops'], '/config/namespaces/balance.weapons')

    const tabs = wrapper.findAll('[role="tab"]')
    expect(tabs.map((tab) => tab.text())).toEqual(['Form', 'JSON', 'Versions'])
    expect(wrapper.get('[data-testid="tab-form"]').attributes('aria-selected')).toBe('true')
    expect(wrapper.findComponent({ name: 'IonBackButton' }).exists()).toBe(false)

    await wrapper.get('[data-testid="tab-raw"]').trigger('click')
    expect(wrapper.get('[data-testid="tab-raw"]').attributes('aria-selected')).toBe('true')
    expect(wrapper.find('[data-testid="raw-editor"]').exists()).toBe(true)
  })

  it('shows a neutral chip when clean, and a pending-changes counter when dirty', async () => {
    const { wrapper } = await mountEditor(['live_ops'], '/config/namespaces/balance.weapons')

    const chip = wrapper.get('[data-testid="status-unsaved"]')
    expect(chip.text()).toBe('No unsaved changes')
    expect(chip.classes()).not.toContain('editor__chip--pending')

    wrapper.findComponent(SchemaField).vm.$emit('update:value', 'Ranger')
    await flushPromises()
    const dirty = wrapper.get('[data-testid="status-unsaved"]')
    expect(dirty.text()).toBe('1 pending change')
    expect(dirty.classes()).toContain('editor__chip--pending')
  })

  it('marks the edited field and shows what it was', async () => {
    const { wrapper } = await mountEditor(['live_ops'], '/config/namespaces/balance.weapons')
    expect(wrapper.find('[data-testid="field-was"]').exists()).toBe(false)

    // The first field in the fixture's form is Damage: saved 40, schema default 30.
    wrapper.findComponent(SchemaField).vm.$emit('update:value', 55)
    await flushPromises()
    expect(wrapper.findAll('[data-edited="true"]')).toHaveLength(1)
    expect(wrapper.get('[data-testid="field-was"]').text()).toBe('was 40 · default 30')
  })
})

describe('NamespaceEditorView saving from the JSON tab', () => {
  it('saves a draft Config warns about, and says what Create version will refuse', async () => {
    const { wrapper } = await mountEditor(
      ['live_ops'],
      '/config/namespaces/balance.weapons?tab=raw',
    )
    // Repeated keys and dangling references are warnings, not errors: the draft
    // must still save (design/17 D3), and the warning says why a version will not.
    server.use(
      http.post('/api/admin/config/namespaces/balance.weapons/draft/validate', () =>
        HttpResponse.json({
          valid: true,
          schema_version: 1,
          errors: [],
          warnings: [{ pointer: '/rows/1/id', message: 'id 1 is already used by /rows/0' }],
        }),
      ),
    )

    const editor = wrapper.get('[data-testid="raw-editor"]')
    const current = JSON.parse((editor.element as HTMLTextAreaElement).value) as Record<
      string,
      unknown
    >
    await editor.setValue(JSON.stringify({ ...current, damage: 41 }, null, 2))
    await wrapper.get('[data-testid="save-draft"]').trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('Saved at')
    expect(wrapper.get('[data-testid="table-warnings"]').text()).toContain('/rows/1/id')
    expect(wrapper.find('[data-testid="raw-issues"]').exists()).toBe(false)
  })
})

describe('NamespaceEditorView live feedback in the JSON tab', () => {
  it('lists a repeated key above the JSON as it is typed, before any save', async () => {
    const { wrapper } = await mountEditor(['live_ops'], '/config/namespaces/balance.units?tab=raw')

    const editor = wrapper.get('[data-testid="raw-editor"]')
    const current = JSON.parse((editor.element as HTMLTextAreaElement).value) as {
      rows: Record<string, unknown>[]
    }
    const repeated = { ...current, rows: [...current.rows, { ...current.rows[0] }] }
    await editor.setValue(JSON.stringify(repeated, null, 2))
    await flushPromises()

    const panel = wrapper.get('[data-testid="table-warnings"]')
    expect(panel.text()).toContain(`/rows/${current.rows.length}/id`)
    expect(panel.text()).toContain('is already used by /rows/0')
    // Above the editor, so a long document cannot push it off screen.
    const order = panel.element.compareDocumentPosition(editor.element)
    expect(order & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
  })
})

describe('NamespaceEditorView schema button', () => {
  it('offers an admin "Edit schema" and goes to the schema page', async () => {
    const { wrapper, router } = await mountEditor(['admin'], '/config/namespaces/balance.weapons')

    const button = wrapper.get('[data-testid="open-schema"]')
    expect(button.text()).toBe('Edit schema')
    await button.trigger('click')
    await flushPromises()

    expect(router.currentRoute.value.name).toBe('config-namespace-schema')
    expect(router.currentRoute.value.params.name).toBe('balance.weapons')
  })

  it('offers everyone else "View schema", since only an admin can change one', async () => {
    const { wrapper } = await mountEditor(['viewer'], '/config/namespaces/balance.weapons')
    expect(wrapper.get('[data-testid="open-schema"]').text()).toBe('View schema')
  })

  it('asks before leaving unsaved edits, and stays when told to', async () => {
    const { wrapper, router } = await mountEditor(
      ['admin'],
      '/config/namespaces/balance.weapons?tab=raw',
    )
    const editor = wrapper.get('[data-testid="raw-editor"]')
    const current = JSON.parse((editor.element as HTMLTextAreaElement).value) as Record<
      string,
      unknown
    >
    await editor.setValue(
      JSON.stringify({ ...current, damage: Number(current.damage) + 1 }, null, 2),
    )

    const confirm = vi.fn().mockReturnValue(false)
    vi.stubGlobal('confirm', confirm)
    await wrapper.get('[data-testid="open-schema"]').trigger('click')
    await flushPromises()
    vi.unstubAllGlobals()

    expect(confirm).toHaveBeenCalledOnce()
    expect(router.currentRoute.value.name).toBe('config-namespace-editor')
  })
})
