/* eslint-disable vue/one-component-per-file -- several small local stubs share this test file. */
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { defineComponent, h } from 'vue'
import { describe, expect, it, vi } from 'vitest'

import type { ValidationIssue } from '@/api/config'
import type { DocumentChange } from '@/config/diff'
import type { FormField, TablePresentation } from '@/config/presentation'
import TableControl from '@/config/TableControl.vue'
import balanceUnits from '@/mocks/fixtures/namespace-balance-units.json'

/**
 * The grid's behaviour, with the virtualiser replaced by one that draws every
 * row (as in logs-view.spec): what a cell emits, what row operations emit, and
 * where problems and unsaved changes show. Layout and scrolling are the e2e
 * suite's job.
 */

vi.mock('@tanstack/vue-virtual', async () => {
  const { computed, unref } = await import('vue')
  return {
    useVirtualizer: (options: unknown) =>
      computed(() => {
        const resolved = unref(options) as { count: number }
        return {
          getVirtualItems: () =>
            Array.from({ length: resolved.count }, (_value, index) => ({
              index,
              key: index,
              start: index * 36,
              size: 36,
            })),
          getTotalSize: () => resolved.count * 36,
        }
      }),
  }
})

const IonButtonStub = defineComponent({
  name: 'IonButton',
  props: { disabled: { type: Boolean, default: false } },
  emits: ['click'],
  setup(props, { slots, emit, attrs }) {
    return () =>
      h(
        'button',
        { ...attrs, disabled: props.disabled, onClick: () => emit('click') },
        slots.default?.(),
      )
  },
})

const RawJsonEditorStub = defineComponent({
  name: 'RawJsonEditor',
  props: { modelValue: { type: String, default: '' } },
  setup(props) {
    return () => h('textarea', { 'data-testid': 'raw-editor', value: props.modelValue })
  },
})

const schema = balanceUnits.schema.body.properties.rows as Record<string, unknown>
const rows = balanceUnits.draft.document.rows as Record<string, unknown>[]

const field: FormField = { name: 'rows', label: 'Units', required: true, schema }

function mountTable(
  options: {
    value?: unknown[]
    issues?: ValidationIssue[]
    changes?: DocumentChange[]
    presentation?: TablePresentation
    disabled?: boolean
  } = {},
): VueWrapper {
  return mount(TableControl, {
    props: {
      field,
      pointer: '/rows',
      value: options.value ?? rows,
      issues: options.issues ?? [],
      changes: options.changes ?? [],
      presentation: options.presentation,
      disabled: options.disabled ?? false,
    },
    global: {
      stubs: {
        IonButton: IonButtonStub,
        IonItem: true,
        IonInput: true,
        IonNote: true,
        IonText: true,
        IonSelect: true,
        IonSelectOption: true,
        IonToggle: true,
        RawJsonEditor: RawJsonEditorStub,
      },
    },
  })
}

function lastEmitted(wrapper: VueWrapper): unknown[] {
  const events = wrapper.emitted('update:value') ?? []
  return events[events.length - 1]?.[0] as unknown[]
}

function cell(wrapper: VueWrapper, position: number, column: string) {
  return wrapper.find(`[data-cell="${position}:${column}"]`)
}

describe('TableControl', () => {
  it('draws one row per record and a typed control per column', () => {
    const wrapper = mountTable()
    expect(wrapper.findAll('[data-row]')).toHaveLength(rows.length)
    expect(cell(wrapper, 0, 'role').element.tagName).toBe('SELECT')
    expect(cell(wrapper, 0, 'flying').attributes('type')).toBe('checkbox')
    expect(cell(wrapper, 0, 'released').attributes('type')).toBe('date')
    // Containers open the panel rather than being guessed at.
    expect(cell(wrapper, 0, 'tags').element.tagName).toBe('BUTTON')
    // `readOnly` in the schema is honoured.
    expect(cell(wrapper, 0, 'id').attributes('readonly')).toBeDefined()
  })

  it('emits the whole array with one cell changed, leaving the rest as they were', async () => {
    const wrapper = mountTable()
    await cell(wrapper, 2, 'hp').setValue('710')
    const next = lastEmitted(wrapper)
    expect(next[2]).toEqual({ ...rows[2], hp: 710 })
    expect(next[0]).toEqual(rows[0])
  })

  it('keeps a half-typed number on screen without writing it', async () => {
    const wrapper = mountTable()
    await cell(wrapper, 0, 'speed').setValue('-')
    expect(wrapper.emitted('update:value')).toBeUndefined()
    expect((cell(wrapper, 0, 'speed').element as HTMLInputElement).value).toBe('-')
  })

  it('removes the key when a text cell is emptied, and writes enum members as values', async () => {
    const wrapper = mountTable()
    await cell(wrapper, 1, 'name').setValue('')
    expect(lastEmitted(wrapper)[1]).not.toHaveProperty('name')
    await cell(wrapper, 1, 'role').setValue('"support"')
    expect((lastEmitted(wrapper)[1] as { role: string }).role).toBe('support')
  })

  it('puts back the value a cell had when Escape is pressed', async () => {
    const wrapper = mountTable()
    const input = cell(wrapper, 0, 'hp')
    await input.trigger('focus')
    await input.setValue('5')
    await wrapper.setProps({ value: lastEmitted(wrapper) })
    await input.trigger('keydown', { key: 'Escape' })
    expect((lastEmitted(wrapper)[0] as { hp: number }).hp).toBe(rows[0].hp)
  })

  it('asks before deleting a row, then emits the array without it', async () => {
    const wrapper = mountTable()
    await wrapper.findAll('[data-testid="table-delete-row"]')[3].trigger('click')
    expect(wrapper.emitted('update:value')).toBeUndefined()
    await wrapper.find('[data-testid="table-confirm-delete"]').trigger('click')
    const next = lastEmitted(wrapper)
    expect(next).toHaveLength(rows.length - 1)
    expect(next.map((row) => (row as { id: number }).id)).not.toContain(4)
  })

  it('adds a row from defaults, the layout and the next key', async () => {
    const wrapper = mountTable({ presentation: { newRow: { role: 'tank' } } })
    await wrapper.find('[data-testid="table-add-row"]').trigger('click')
    const next = lastEmitted(wrapper)
    expect(next[next.length - 1]).toEqual({ id: 13, speed: 6, flying: false, role: 'tank' })
  })

  it('respects the row policy and a disabled editor', () => {
    const locked = mountTable({ presentation: { rows: { add: false, delete: false } } })
    expect(locked.find('[data-testid="table-add-row"]').attributes('disabled')).toBeDefined()
    expect(locked.findAll('[data-testid="table-delete-row"]')).toHaveLength(0)

    const disabled = mountTable({ disabled: true })
    expect(disabled.findAll('[data-testid="table-delete-row"]')).toHaveLength(0)
    expect(cell(disabled, 0, 'name').attributes('readonly')).toBeDefined()
  })

  it('lists every problem under the table by row, and marks the cell', () => {
    const wrapper = mountTable({
      presentation: { label: 'name' },
      issues: [
        { pointer: '/rows/4/hp', message: 'must be <= 5000' },
        { pointer: '/rows', message: 'must have at least 1 item' },
        { pointer: '/notes', message: 'not mine' },
      ],
    })
    const strip = wrapper.find('.table-control__issues').text()
    expect(strip).toContain('5 · Bulwark · hp')
    expect(strip).toContain('must have at least 1 item')
    expect(strip).not.toContain('not mine')
    expect(cell(wrapper, 4, 'hp').element.parentElement?.className).toContain('--invalid')
  })

  it('marks the cells an unsaved change touches', () => {
    const wrapper = mountTable({
      changes: [{ pointer: '/rows/1/speed', kind: 'changed', before: 8, after: 9 }],
    })
    expect(cell(wrapper, 1, 'speed').element.parentElement?.className).toContain('--dirty')
    expect(cell(wrapper, 1, 'hp').element.parentElement?.className).not.toContain('--dirty')
  })

  it('filters by search without changing which record each row edits', async () => {
    const wrapper = mountTable({ presentation: { search: ['name'] } })
    await wrapper.find('input[type="search"]').setValue('oracle')
    expect(wrapper.findAll('[data-row]')).toHaveLength(1)
    await cell(wrapper, 0, 'hp').setValue('760')
    // Position 0 of the filtered list is document row 9.
    expect((lastEmitted(wrapper)[9] as { hp: number }).hp).toBe(760)
  })

  it('opens a container cell in the side panel', async () => {
    const wrapper = mountTable({ presentation: { label: 'name' } })
    await cell(wrapper, 0, 'tags').trigger('click')
    await flushPromises()
    expect(wrapper.find('aside.table-control__panel').exists()).toBe(true)
    expect(wrapper.find('aside').text()).toContain('1 · Warden · Tags')
  })

  it('hides and shows columns from the chooser', async () => {
    const wrapper = mountTable({ presentation: { columns: ['name', 'hp'] } })
    expect(cell(wrapper, 0, 'speed').exists()).toBe(false)
    const speed = wrapper
      .findAll('.table-control__chooser')
      .find((label) => label.text() === 'Speed')
    await speed?.find('input').trigger('change')
    expect(cell(wrapper, 0, 'speed').exists()).toBe(true)
  })
})
