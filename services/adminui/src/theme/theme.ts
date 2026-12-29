/**
 * Light and dark, both first class.
 *
 * The rule is small: a stored choice wins; with none, the OS preference decides
 * and keeps deciding while it changes. Choosing from the toggle stores the choice
 * and stops following the OS, which is what a person who picked a theme expects.
 *
 * The choice is applied as `data-theme` (what `tokens.css` keys on) and as
 * Ionic's `ion-palette-dark` class (so Ionic's own palette agrees). Storage can
 * throw or be absent (private windows, blocked site data); the theme then simply
 * follows the OS and the toggle works for the session.
 */

import { ref } from 'vue'

export type ThemeName = 'light' | 'dark'

export const THEME_STORAGE_KEY = 'otomo.theme'

const DARK_QUERY = '(prefers-color-scheme: dark)'

function readStored(): ThemeName | null {
  try {
    const value = window.localStorage.getItem(THEME_STORAGE_KEY)
    return value === 'light' || value === 'dark' ? value : null
  } catch {
    return null
  }
}

function writeStored(theme: ThemeName): void {
  try {
    window.localStorage.setItem(THEME_STORAGE_KEY, theme)
  } catch {
    // Not persisted; the choice still holds for this page.
  }
}

function osPreference(): ThemeName {
  if (typeof window.matchMedia !== 'function') return 'light'
  return window.matchMedia(DARK_QUERY).matches ? 'dark' : 'light'
}

/** The theme currently applied, reactive so the toggle can label itself. */
export const currentTheme = ref<ThemeName>('light')

function apply(theme: ThemeName): void {
  currentTheme.value = theme
  const root = document.documentElement
  root.dataset.theme = theme
  root.classList.toggle('ion-palette-dark', theme === 'dark')
}

/** Call once at startup, before the app mounts. */
export function initTheme(): void {
  apply(readStored() ?? osPreference())
  if (typeof window.matchMedia !== 'function') return
  window.matchMedia(DARK_QUERY).addEventListener('change', () => {
    // A stored choice is a decision; only an unset one follows the OS.
    if (readStored() === null) apply(osPreference())
  })
}

export function setTheme(theme: ThemeName): void {
  writeStored(theme)
  apply(theme)
}

export function toggleTheme(): void {
  setTheme(currentTheme.value === 'dark' ? 'light' : 'dark')
}
