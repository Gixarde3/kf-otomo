import { shallowRef } from 'vue'

/**
 * Transient messages: "Saved", "Release rolled back", "Could not save".
 *
 * Pages used to render their own `<p class="..__toast">` and clear it with their
 * own timer, so each had its own position, its own lifetime and, usually, no
 * announcement for a screen reader. This is one queue the whole console shares;
 * `ToastHost` draws it, once, in the shell.
 *
 * Module state rather than provide/inject so that code that is not a component
 * (an action helper that has just finished) can raise one. The queue is a
 * `shallowRef` of an immutable array, replaced on every change, which is all the
 * host needs to re-render.
 *
 * A message is not stored forever: it dismisses itself, an error lingers longer
 * than a success because it is the one a person may need to read twice, and the
 * list is capped so a loop that fails a hundred times cannot bury the page.
 */

export type ToastKind = 'success' | 'info' | 'warn' | 'error'

export interface Toast {
  id: number
  kind: ToastKind
  message: string
}

/** How long each kind stays, in milliseconds. */
export const TOAST_TIMEOUT_MS: Record<ToastKind, number> = {
  success: 4000,
  info: 5000,
  warn: 7000,
  error: 9000,
}

/** The most shown at once. The oldest goes first. */
export const MAX_TOASTS = 4

/**
 * The environment a success is about, when the console can work in more than one
 * ("Live game (production)"). A success toast then says where the change landed, so a
 * saved edit is never ambiguous about which environment took it. Null on an installation
 * with one environment, where the toast is exactly what the caller wrote.
 */
let environmentLabel: string | null = null

export function setToastEnvironment(label: string | null): void {
  environmentLabel = label
}

const toasts = shallowRef<readonly Toast[]>([])
const timers = new Map<number, ReturnType<typeof setTimeout>>()
let nextId = 1

export function activeToasts() {
  return toasts
}

function cancelTimer(id: number): void {
  const timer = timers.get(id)
  if (timer !== undefined) clearTimeout(timer)
  timers.delete(id)
}

export function dismissToast(id: number): void {
  cancelTimer(id)
  toasts.value = toasts.value.filter((toast) => toast.id !== id)
}

export function clearToasts(): void {
  for (const timer of timers.values()) clearTimeout(timer)
  timers.clear()
  toasts.value = []
}

function schedule(id: number, kind: ToastKind): void {
  cancelTimer(id)
  timers.set(
    id,
    setTimeout(() => dismissToast(id), TOAST_TIMEOUT_MS[kind]),
  )
}

/**
 * Shows a message and returns its id. The same message of the same kind, while
 * still showing, is not stacked: its timer restarts instead, so a double-clicked
 * button does not produce two identical toasts.
 */
export function showToast(kind: ToastKind, rawMessage: string): number {
  const message =
    kind === 'success' && environmentLabel !== null
      ? `${rawMessage} — ${environmentLabel}`
      : rawMessage
  const existing = toasts.value.find((toast) => toast.kind === kind && toast.message === message)
  if (existing !== undefined) {
    schedule(existing.id, kind)
    return existing.id
  }

  const toast: Toast = { id: nextId++, kind, message }
  let next = [...toasts.value, toast]
  while (next.length > MAX_TOASTS) {
    const [oldest, ...rest] = next
    cancelTimer(oldest.id)
    next = rest
  }
  toasts.value = next
  schedule(toast.id, kind)
  return toast.id
}

/** The calls a component or helper makes. */
export function useToast() {
  return {
    success: (message: string) => showToast('success', message),
    info: (message: string) => showToast('info', message),
    warn: (message: string) => showToast('warn', message),
    error: (message: string) => showToast('error', message),
    dismiss: dismissToast,
  }
}
