import { mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { ToastHost } from '@/components/ui'
import {
  activeToasts,
  clearToasts,
  MAX_TOASTS,
  TOAST_TIMEOUT_MS,
  useToast,
} from '@/composables/useToast'

/**
 * The shared toast queue. What matters is that a message goes away by itself, that
 * an error outlasts a success, that a flood is capped and a repeat is not stacked,
 * and that the host announces errors assertively and everything else politely.
 */

beforeEach(() => {
  vi.useFakeTimers()
  clearToasts()
})

afterEach(() => {
  clearToasts()
  vi.useRealTimers()
})

describe('useToast', () => {
  it('shows a message and removes it after its own lifetime', () => {
    const toast = useToast()
    toast.success('Saved')
    expect(activeToasts().value.map((item) => item.message)).toEqual(['Saved'])

    vi.advanceTimersByTime(TOAST_TIMEOUT_MS.success - 1)
    expect(activeToasts().value).toHaveLength(1)
    vi.advanceTimersByTime(1)
    expect(activeToasts().value).toHaveLength(0)
  })

  it('keeps an error longer than a success, because it may need reading twice', () => {
    expect(TOAST_TIMEOUT_MS.error).toBeGreaterThan(TOAST_TIMEOUT_MS.success)

    const toast = useToast()
    toast.error('Could not save')
    toast.success('Saved')
    vi.advanceTimersByTime(TOAST_TIMEOUT_MS.success)
    expect(activeToasts().value.map((item) => item.kind)).toEqual(['error'])
  })

  it('does not stack the same message twice, and restarts its timer instead', () => {
    const toast = useToast()
    const first = toast.info('Copied')
    vi.advanceTimersByTime(TOAST_TIMEOUT_MS.info - 100)
    const second = toast.info('Copied')

    expect(second).toBe(first)
    expect(activeToasts().value).toHaveLength(1)
    vi.advanceTimersByTime(TOAST_TIMEOUT_MS.info - 100)
    expect(activeToasts().value).toHaveLength(1)
  })

  it('stacks the same words when the kind differs', () => {
    const toast = useToast()
    toast.warn('Check this')
    toast.error('Check this')
    expect(activeToasts().value).toHaveLength(2)
  })

  it('caps the list and drops the oldest first, so a loop cannot bury the page', () => {
    const toast = useToast()
    for (let index = 0; index < MAX_TOASTS + 3; index += 1) toast.info(`message ${index}`)

    const messages = activeToasts().value.map((item) => item.message)
    expect(messages).toHaveLength(MAX_TOASTS)
    expect(messages[0]).toBe('message 3')
    expect(messages.at(-1)).toBe(`message ${MAX_TOASTS + 2}`)
  })

  it('dismisses one by id and leaves the others, and cancels its timer', () => {
    const toast = useToast()
    const keep = toast.success('Keep')
    const drop = toast.success('Drop')
    toast.dismiss(drop)

    expect(activeToasts().value.map((item) => item.id)).toEqual([keep])
    // The cancelled timer must not fire and remove something else later.
    vi.advanceTimersByTime(TOAST_TIMEOUT_MS.success - 1)
    expect(activeToasts().value).toHaveLength(1)
  })
})

describe('ToastHost', () => {
  it('has both live regions in the DOM before anything is shown', () => {
    const wrapper = mount(ToastHost)
    expect(wrapper.find('[role="status"]').exists()).toBe(true)
    expect(wrapper.find('[role="alert"]').exists()).toBe(true)
    expect(wrapper.findAll('[data-testid="toast"]')).toHaveLength(0)
  })

  it('announces an error assertively and everything else politely', async () => {
    const wrapper = mount(ToastHost)
    const toast = useToast()
    toast.success('Saved')
    toast.error('Could not save')
    await wrapper.vm.$nextTick()

    expect(wrapper.get('[role="status"]').text()).toContain('Saved')
    expect(wrapper.get('[role="status"]').text()).not.toContain('Could not save')
    expect(wrapper.get('[role="alert"]').text()).toContain('Could not save')
    expect(wrapper.get('[role="alert"]').text()).not.toContain('Saved')
  })

  it('dismisses a toast from its close button', async () => {
    const wrapper = mount(ToastHost)
    useToast().info('Copied')
    await wrapper.vm.$nextTick()

    await wrapper.get('button[aria-label="Dismiss"]').trigger('click')
    expect(wrapper.findAll('[data-testid="toast"]')).toHaveLength(0)
    expect(activeToasts().value).toHaveLength(0)
  })
})
