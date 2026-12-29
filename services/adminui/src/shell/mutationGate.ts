import { shallowRef } from 'vue'

import { setMutationGate, type MutationInfo } from '@/api/client'
import { ApiError } from '@/api/errors'
import { useEnvironmentStore } from '@/stores/environment'

/**
 * The one place every change to an environment passes through.
 *
 * The API client asks this before any call that changes something (`setMutationGate`). Two
 * rules, both about not changing the wrong thing:
 *
 *  1. Changes are refused until the page has asked the server which environment it is and
 *     been told the one that was chosen (`environment.mayChange`). A page showing a mismatch,
 *     or one that has not checked yet, cannot change anything.
 *  2. In a production environment, or one that would not say what it is, each change waits
 *     for the person to type the word `production`, in a dialog that names the environment
 *     and what is about to be sent.
 *
 * The gate sits at the client rather than in each page so that no page, present or future,
 * can forget it. A screen that has already asked for the word itself (the maintenance and
 * update-gate saves, grants, disbanding a party) calls `preapproveNextChange` after it has
 * the word, so the person types it once and not twice.
 */

export interface ConfirmationRequest {
  environmentName: string
  environmentLabel: string
  /** Plain description of the environment, for the dialog's text. */
  environmentPlain: string
  method: string
  path: string
}

interface Waiting extends ConfirmationRequest {
  resolve: () => void
  reject: (reason: ApiError) => void
}

const current = shallowRef<Waiting | null>(null)
const queue: Waiting[] = []

/** How long a word typed in a screen's own dialog stays good for the call that follows it. */
const PREAPPROVAL_MS = 5000
let preapprovedUntil = 0

/** The change waiting for its word, if any. The host component draws it. */
export function waitingConfirmation() {
  return current
}

/** Called by the host when the person types the word (true) or cancels (false). */
export function answerConfirmation(confirmed: boolean): void {
  const waiting = current.value
  if (waiting === null) return
  current.value = queue.shift() ?? null
  if (confirmed) {
    waiting.resolve()
    return
  }
  waiting.reject(
    new ApiError({
      status: 0,
      code: 'environment_confirmation_declined',
      message: `Nothing was changed: the change to ${waiting.environmentLabel} was cancelled.`,
      requestId: null,
    }),
  )
}

/**
 * For a screen that has just collected the word `production` itself: lets the next change
 * through without asking again. Valid for a few seconds and for one call only.
 */
export function preapproveNextChange(): void {
  preapprovedUntil = Date.now() + PREAPPROVAL_MS
}

function takePreapproval(): boolean {
  const ok = Date.now() <= preapprovedUntil
  preapprovedUntil = 0
  return ok
}

function ask(request: ConfirmationRequest): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    const waiting: Waiting = { ...request, resolve, reject }
    if (current.value === null) current.value = waiting
    else queue.push(waiting)
  })
}

async function gate(info: MutationInfo): Promise<void> {
  const env = useEnvironmentStore()
  if (info.environment.key !== env.scope.key) {
    throw new ApiError({
      status: 0,
      code: 'environment_mismatch',
      message: 'That change was meant for a different environment than the one on screen.',
      requestId: null,
    })
  }
  if (!env.mayChange) {
    throw new ApiError({
      status: 0,
      code: 'environment_unverified',
      message:
        env.verification === 'mismatch'
          ? 'Changes are blocked: this page is not talking to the environment you chose.'
          : 'Changes are paused until this page has confirmed which environment it is talking to.',
      requestId: null,
    })
  }
  if (!env.requiresConfirmation) return
  if (takePreapproval()) return
  await ask({
    environmentName: env.name,
    environmentLabel: `${env.label} (${env.name})`,
    environmentPlain: env.guardedProfile,
    method: info.method,
    path: info.path,
  })
}

/** Installed once, at start-up. */
export function installMutationGate(): void {
  setMutationGate(gate)
}

/** Back to nothing waiting; for tests. */
export function resetMutationGate(): void {
  current.value = null
  queue.length = 0
  preapprovedUntil = 0
}
