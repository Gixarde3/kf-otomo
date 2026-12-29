import { mount } from '@vue/test-utils'
import { h } from 'vue'
import { describe, expect, it } from 'vitest'

import { ApiError } from '@/api/errors'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { ViewState } from '@/components/ui'

/**
 * The one ladder every data view shows: loading, forbidden, failure, empty,
 * content. What is pinned here is not the look but what can be on screen at once.
 * A page that loads something must never show its content beside a refusal, a
 * spinner or an empty message, and a 403 must never carry the server's words or
 * read like an empty list, because the person on the other end may not be allowed
 * to know that anything is there.
 */

const SECRET = 'SECRET-ROW-balance.weapons'

function content() {
  return () => h('p', { 'data-testid': 'content' }, SECRET)
}

function forbidden(): FailureMessage {
  return describeFailure(
    new ApiError({
      status: 403,
      code: 'insufficient_role',
      message: 'the admin role is required to read namespace server.tuning',
      requestId: 'req_403',
    }),
  )
}

function broken(): FailureMessage {
  return describeFailure(
    new ApiError({ status: 500, code: 'internal', message: 'boom', requestId: 'req_500' }),
  )
}

function mountState(props: Record<string, unknown>, slots: Record<string, unknown> = {}) {
  return mount(ViewState, { props, slots: { default: content(), ...slots } as never })
}

describe('describeFailure', () => {
  it('marks a refused role, and nothing else, as forbidden', () => {
    expect(forbidden().forbidden).toBe(true)
    expect(broken().forbidden).toBe(false)
    expect(
      describeFailure(new ApiError({ status: 401, code: 'expired', message: 'x', requestId: null }))
        .forbidden,
    ).toBe(false)
    expect(describeFailure(new Error('not ours')).forbidden).toBe(false)
  })
})

describe('ViewState', () => {
  it('shows the content when nothing is wrong', () => {
    const wrapper = mountState({})
    expect(wrapper.get('[data-testid="content"]').text()).toBe(SECRET)
  })

  it('shows only the loading state while loading, with what it is waiting for', () => {
    const wrapper = mountState({ loading: true, loadingLabel: 'Loading namespaces...' })
    expect(wrapper.find('[data-testid="state-loading"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('Loading namespaces...')
    expect(wrapper.text()).not.toContain(SECRET)
  })

  it('does not keep showing the previous answer while a reload is under way', () => {
    // A view that already has rows and starts a refresh: loading wins.
    const wrapper = mountState({ loading: true, empty: false, failure: null })
    expect(wrapper.find('[data-testid="content"]').exists()).toBe(false)
  })

  it('shows a refusal with fixed wording and none of the server words', () => {
    const wrapper = mountState({ failure: forbidden() })

    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('You do not have access to this')
    // The server named the resource it refused; the page must not repeat it.
    expect(wrapper.text()).not.toContain('server.tuning')
    expect(wrapper.text()).not.toContain('admin role is required')
    expect(wrapper.text()).not.toContain('insufficient_role')
    // The request id is what support needs and it says nothing about the data.
    expect(wrapper.text()).toContain('req_403')
    expect(wrapper.text()).not.toContain(SECRET)
  })

  it('shows a refusal as a refusal even when the view also believes the list is empty', () => {
    // An unauthorised role must never be told "nothing here".
    const wrapper = mountState({
      failure: forbidden(),
      empty: true,
      emptyTitle: 'No namespaces yet',
    })
    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('No namespaces yet')
  })

  it('has no retry on a refusal, because a refresh cannot change a role', () => {
    const wrapper = mountState({ failure: forbidden() })
    // The request id has its own copy button, so look for the retry by its label.
    const labels = wrapper.findAll('button').map((button) => button.text())
    expect(labels).not.toContain('Try again')
  })

  it('shows any other failure with its summary and a retry that the view can act on', async () => {
    const wrapper = mountState({ failure: broken() })

    expect(wrapper.find('[data-testid="state-forbidden"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('That did not work.')
    expect(wrapper.text()).toContain('req_500')
    expect(wrapper.text()).not.toContain(SECRET)

    const retry = wrapper.findAll('button').find((button) => button.text() === 'Try again')
    expect(retry).toBeDefined()
    await retry?.trigger('click')
    expect(wrapper.emitted('retry')).toHaveLength(1)
  })

  it('shows the empty state only for a successful answer that held nothing', () => {
    const wrapper = mountState({
      empty: true,
      emptyTitle: 'Nothing recorded',
      emptyDetail: 'No audited action matches.',
    })
    expect(wrapper.text()).toContain('Nothing recorded')
    expect(wrapper.text()).toContain('No audited action matches.')
    expect(wrapper.text()).not.toContain(SECRET)
  })

  it('offers the way forward in the empty state, and only there', () => {
    const slots = { 'empty-actions': () => h('button', 'Create the first one') }

    const empty = mountState({ empty: true }, slots)
    expect(empty.text()).toContain('Create the first one')

    const populated = mountState({ empty: false }, slots)
    expect(populated.text()).not.toContain('Create the first one')

    const refused = mountState({ empty: true, failure: forbidden() }, slots)
    expect(refused.text()).not.toContain('Create the first one')
  })
})
