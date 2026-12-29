import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { HttpResponse, http } from 'msw'
import { describe, expect, it, vi } from 'vitest'

import { server } from '@/mocks/server'
import ConflictDialog from '@/config/ConflictDialog.vue'
import CreateVersionDialog from '@/config/CreateVersionDialog.vue'

/**
 * The create-version dialog against the shared fixture API.
 *
 * The fixture's `balance.weapons` draft is byte-for-byte version 11. With that
 * preview the dialog refuses up front ("nothing to version"); the server-side
 * `no_changes` and `stale_revision` refusals are races the preview cannot see, so
 * those tests show a changed preview (`previewWithAChange`) and let the server
 * refuse. `ui.presentation`'s draft has diverged from version 6, so it is the
 * success case. The 201 test runs last because it moves that fixture's history.
 */

// The preview says the draft differs from the latest version, as it would have
// when the dialog opened, before someone else's save made the two equal.
function previewWithAChange(): void {
  server.use(
    http.get('*/api/admin/config/namespaces/balance.weapons/diff', () =>
      HttpResponse.json({
        from: { ref: '11', document: { range: 21 } },
        to: { ref: 'draft', document: { range: 18.5 } },
        changes: [{ op: 'replace', path: '/range', from: 21, to: 18.5 }],
      }),
    ),
  )
}

const IONIC_STUBS = {
  IonModal: true,
  IonHeader: true,
  IonToolbar: true,
  IonTitle: true,
  IonButtons: true,
  IonContent: true,
  IonSpinner: true,
  IonButton: true,
  IonItem: true,
  IonLabel: true,
  IonList: true,
  IonNote: true,
}

async function mountDialog(namespace = 'balance.weapons', revision = 12): Promise<VueWrapper> {
  const wrapper = mount(CreateVersionDialog, {
    props: { isOpen: true, namespace, revision, localChanges: [] },
    global: { stubs: IONIC_STUBS, renderStubDefaultSlot: true },
  })
  await flushPromises()
  return wrapper
}

async function typeAndSubmit(wrapper: VueWrapper, message: string): Promise<void> {
  await wrapper.get('[data-testid="create-version-message"]').setValue(message)
  await wrapper.get('[data-testid="create-version-submit"]').trigger('click')
  await flushPromises()
}

describe('CreateVersionDialog nothing to version', () => {
  it('disables submit and says why when the draft equals the latest version', async () => {
    const wrapper = await mountDialog('balance.weapons', 12)
    await wrapper.get('[data-testid="create-version-message"]').setValue('A message')
    await flushPromises()

    expect(wrapper.get('[data-testid="create-version-nothing"]').text()).toContain(
      'Nothing to version',
    )
    expect(
      wrapper.get('[data-testid="create-version-submit"]').attributes('disabled'),
    ).toBeDefined()
  })
})

describe('CreateVersionDialog message rule', () => {
  it('blocks an empty or whitespace-only message and says why', async () => {
    previewWithAChange()
    const wrapper = await mountDialog()

    const submit = wrapper.get('[data-testid="create-version-submit"]')
    expect(submit.attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-testid="create-version-message-hint"]').text()).toContain('required')

    await wrapper.get('[data-testid="create-version-message"]').setValue('   ')
    expect(submit.attributes('disabled')).toBeDefined()

    await wrapper.get('[data-testid="create-version-message"]').setValue('Nerf the Arc Rifle')
    expect(submit.attributes('disabled')).toBeUndefined()
  })
})

// Config words the message from the diff (names, counts and key paths, never values), so the
// dialog opens with something to edit instead of an empty box.
function previewSuggesting(message: string): void {
  server.use(
    http.get('*/api/admin/config/namespaces/balance.weapons/diff', () =>
      HttpResponse.json({
        from: { ref: '11', document: { range: 21 } },
        to: { ref: 'draft', document: { range: 18.5 } },
        changes: [{ op: 'replace', path: '/range', from: 21, to: 18.5 }],
        suggested_message: message,
      }),
    ),
  )
}

describe('CreateVersionDialog suggested message', () => {
  it('opens with the suggestion filled in, marked as suggested, and ready to submit', async () => {
    previewSuggesting('Update balance.weapons (1 changed)')
    const wrapper = await mountDialog()

    const box = wrapper.get('[data-testid="create-version-message"]')
    expect((box.element as HTMLTextAreaElement).value).toBe('Update balance.weapons (1 changed)')
    expect(wrapper.find('[data-testid="create-version-message-suggested"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="create-version-message-reset"]').exists()).toBe(false)
    expect(
      wrapper.get('[data-testid="create-version-submit"]').attributes('disabled'),
    ).toBeUndefined()
  })

  it('keeps what the person typed, offers the suggestion back, and restores it on request', async () => {
    previewSuggesting('Update balance.weapons (1 changed)')
    const wrapper = await mountDialog()

    await wrapper.get('[data-testid="create-version-message"]').setValue('Nerf the Arc Rifle')
    expect(wrapper.find('[data-testid="create-version-message-suggested"]').exists()).toBe(false)

    await wrapper.get('[data-testid="create-version-message-reset"]').trigger('click')
    const box = wrapper.get('[data-testid="create-version-message"]')
    expect((box.element as HTMLTextAreaElement).value).toBe('Update balance.weapons (1 changed)')
    expect(wrapper.find('[data-testid="create-version-message-suggested"]').exists()).toBe(true)
  })

  it('still requires a message when the suggestion is cleared', async () => {
    previewSuggesting('Update balance.weapons (1 changed)')
    const wrapper = await mountDialog()

    await wrapper.get('[data-testid="create-version-message"]').setValue('')
    expect(wrapper.get('[data-testid="create-version-message-hint"]').text()).toContain('required')
    expect(
      wrapper.get('[data-testid="create-version-submit"]').attributes('disabled'),
    ).toBeDefined()
  })

  it('suggests an initial-version message for a namespace with no versions yet', async () => {
    server.use(
      http.get('*/api/admin/config/namespaces/balance.weapons/versions', () =>
        HttpResponse.json({ versions: [] }),
      ),
    )
    const wrapper = await mountDialog()

    const box = wrapper.get('[data-testid="create-version-message"]')
    expect((box.element as HTMLTextAreaElement).value).toBe('Initial version of balance.weapons')
  })
})

describe('CreateVersionDialog message states', () => {
  it('does not say a message is required while there is nothing to version', async () => {
    const wrapper = await mountDialog('balance.weapons', 12) // the draft equals version 11

    expect(wrapper.find('[data-testid="create-version-nothing"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="create-version-message-hint"]').exists()).toBe(false)
  })

  it('counts characters only near the limit', async () => {
    previewSuggesting('Update balance.weapons (1 changed)')
    const wrapper = await mountDialog()
    expect(wrapper.find('[data-testid="create-version-message-count"]').exists()).toBe(false)

    await wrapper.get('[data-testid="create-version-message"]').setValue('x'.repeat(460))
    expect(wrapper.get('[data-testid="create-version-message-count"]').text()).toBe('460 / 500')
  })

  it('offers the suggestion in the hint and puts focus back in the box when it is used', async () => {
    previewSuggesting('Update balance.weapons (1 changed)')
    const wrapper = await mountDialog()
    const box = wrapper.get('[data-testid="create-version-message"]')
    const focus = vi.spyOn(box.element as HTMLTextAreaElement, 'focus')

    await box.setValue('')
    expect(wrapper.get('[data-testid="create-version-message-hint"]').text()).toContain(
      'press Use suggestion',
    )
    await wrapper.get('[data-testid="create-version-message-reset"]').trigger('click')

    expect(focus).toHaveBeenCalled()
  })

  it('refreshes an untouched suggestion instead of submitting it when the newer draft is versioned', async () => {
    let diffs = 0
    let posts = 0
    server.use(
      http.get('*/api/admin/config/namespaces/balance.weapons/diff', () => {
        diffs += 1
        return HttpResponse.json({
          from: { ref: '11', document: { range: 21 } },
          to: { ref: 'draft', document: { range: 18.5 } },
          changes: [{ op: 'replace', path: '/range', from: 21, to: 18.5 }],
          suggested_message: `Update balance.weapons (${diffs} changed)`,
        })
      }),
      http.post('*/api/admin/config/namespaces/balance.weapons/versions', () => {
        posts += 1
        return HttpResponse.json(
          { error: { code: 'stale_revision', message: 'moved on', request_id: 'req_test' } },
          { status: 409 },
        )
      }),
    )
    const wrapper = await mountDialog('balance.weapons', 12)
    await wrapper.get('[data-testid="create-version-submit"]').trigger('click')
    await flushPromises()

    wrapper.findComponent(ConflictDialog).vm.$emit('overwrite')
    await flushPromises()

    // The message was the suggestion for the OLD draft: nothing is sent until it is re-read.
    expect(posts).toBe(1)
    expect(diffs).toBe(2)
    const box = wrapper.get('[data-testid="create-version-message"]').element as HTMLTextAreaElement
    expect(box.value).toBe('Update balance.weapons (2 changed)')
  })
})

describe('CreateVersionDialog submit paths', () => {
  it('shows the no_changes refusal inline rather than as a conflict', async () => {
    previewWithAChange()
    const wrapper = await mountDialog('balance.weapons', 12)

    await typeAndSubmit(wrapper, 'A message')

    const error = wrapper.get('[data-testid="create-version-error"]').text()
    expect(error).toContain('Nothing to version')
    expect(error).toContain('version 11')
    // no_changes is not the reload-or-overwrite question.
    expect(wrapper.findComponent(ConflictDialog).exists()).toBe(false)
  })

  it('opens the conflict dialog when the draft moved under the reviewed revision', async () => {
    previewWithAChange()
    server.use(
      http.post('/api/admin/config/namespaces/balance.weapons/versions', () =>
        HttpResponse.json(
          {
            error: {
              code: 'stale_revision',
              message: 'the draft has moved on since revision 12',
              request_id: 'req_test',
            },
          },
          { status: 409 },
        ),
      ),
    )
    const wrapper = await mountDialog('balance.weapons', 12)

    await typeAndSubmit(wrapper, 'A message')

    const conflict = wrapper.findComponent(ConflictDialog)
    expect(conflict.exists()).toBe(true)
    expect(conflict.props('serverRevision')).toBe(12)
    expect(wrapper.text()).toContain('Someone else changed the draft')
    expect(wrapper.text()).toContain('Version the newer draft')
  })

  it('creates a version and reports the number on the 201 path', async () => {
    // Last: this one moves the fixture's version history.
    const wrapper = await mountDialog('ui.presentation', 7)

    await typeAndSubmit(wrapper, 'Describe the weapons list again')

    expect(wrapper.emitted('created')?.[0]).toEqual([7])
    expect(wrapper.find('[data-testid="create-version-error"]').exists()).toBe(false)
  })
})
