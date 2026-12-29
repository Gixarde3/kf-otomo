import { mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import ThemeToggle from '@/components/ThemeToggle.vue'
import { currentTheme, initTheme, setTheme, THEME_STORAGE_KEY, toggleTheme } from '@/theme/theme'

/**
 * Light and dark, both first class: the OS preference decides until a person
 * chooses, and a choice is stored and wins from then on.
 */

function stubMatchMedia(dark: boolean): void {
  vi.stubGlobal(
    'matchMedia',
    vi.fn().mockImplementation(() => ({
      matches: dark,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    })),
  )
}

describe('theme', () => {
  beforeEach(() => {
    window.localStorage.clear()
    document.documentElement.removeAttribute('data-theme')
    document.documentElement.classList.remove('ion-palette-dark')
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('follows a dark OS preference when nothing is stored', () => {
    stubMatchMedia(true)
    initTheme()
    expect(document.documentElement.dataset.theme).toBe('dark')
    expect(document.documentElement.classList.contains('ion-palette-dark')).toBe(true)
  })

  it('follows a light OS preference when nothing is stored', () => {
    stubMatchMedia(false)
    initTheme()
    expect(document.documentElement.dataset.theme).toBe('light')
    expect(document.documentElement.classList.contains('ion-palette-dark')).toBe(false)
  })

  it('lets a stored choice win over the OS preference', () => {
    stubMatchMedia(true)
    window.localStorage.setItem(THEME_STORAGE_KEY, 'light')
    initTheme()
    expect(currentTheme.value).toBe('light')
    expect(document.documentElement.dataset.theme).toBe('light')
  })

  it('ignores a stored value that is not a theme', () => {
    stubMatchMedia(true)
    window.localStorage.setItem(THEME_STORAGE_KEY, 'purple')
    initTheme()
    expect(currentTheme.value).toBe('dark')
  })

  it('stores a toggle and flips the classes', () => {
    stubMatchMedia(true)
    initTheme()
    toggleTheme()
    expect(window.localStorage.getItem(THEME_STORAGE_KEY)).toBe('light')
    expect(document.documentElement.classList.contains('ion-palette-dark')).toBe(false)
    setTheme('dark')
    expect(window.localStorage.getItem(THEME_STORAGE_KEY)).toBe('dark')
    expect(document.documentElement.classList.contains('ion-palette-dark')).toBe(true)
  })

  it('still switches for the session when storage throws', () => {
    stubMatchMedia(false)
    initTheme()
    const spy = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new Error('blocked')
    })
    expect(() => toggleTheme()).not.toThrow()
    expect(currentTheme.value).toBe('dark')
    spy.mockRestore()
  })

  it('labels the toggle with what a press will do', async () => {
    stubMatchMedia(false)
    initTheme()
    const wrapper = mount(ThemeToggle)
    expect(wrapper.get('button').attributes('aria-label')).toBe('Switch to dark theme')
    await wrapper.get('button').trigger('click')
    expect(wrapper.get('button').attributes('aria-label')).toBe('Switch to light theme')
  })
})
