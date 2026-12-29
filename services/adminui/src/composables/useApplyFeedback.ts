import { computed, getCurrentInstance, onBeforeUnmount, ref } from 'vue'

import {
  DEFAULT_EXPECTED_APPLY_SECONDS,
  ENFORCER_STALE_SECONDS,
  type EnforcerSeen,
  type OpsStatus,
} from '@/api/ops'
import { usePolling, type PollingTarget } from '@/composables/usePolling'

/**
 * "Saved" is not "applied": ops rebuilds its snapshot within seconds, and the gateway,
 * auth and session enforcers pick it up on their own refresh (about 65 s in the worst case: the enforcer reports a revision held one poll after fetching it). This
 * follows one save from there to the moment every enforcer reports holding it, from the
 * status ops serves (`applied`, `enforcers[]`), so a person who lifts maintenance can see
 * when players are actually let back in.
 *
 * Applied means every enforcer holds the revision that includes this save (the one the PUT
 * returned), not merely that ops reports itself caught up.
 *
 * Phases: `idle` (nothing saved), `pending` (saved, not yet applied), `applied`, and
 * `timeout` (pending for more than twice the expected time, which is worth a warning, not
 * a verdict: polling carries on and a late `applied` still lands).
 *
 * Polling: every 3 s after a save until applied or timed out, and every 30 s whenever it
 * has begun, so the table stays current and a restart of an enforcer is noticed. Both
 * stop when the component unmounts.
 */

export type ApplyPhase = 'idle' | 'pending' | 'applied' | 'timeout'

export const FAST_POLL_MS = 3_000
export const SLOW_POLL_MS = 30_000
/** Pending longer than this many times the expected time is a warning. */
export const TIMEOUT_FACTOR = 2

export interface UseApplyFeedbackOptions {
  fetchStatus: (signal: AbortSignal) => Promise<OpsStatus>
  fastMs?: number
  slowMs?: number
  /** Injectable for tests, as `usePolling`'s is. */
  target?: PollingTarget
}

export function useApplyFeedback(options: UseApplyFeedbackOptions) {
  const status = ref<OpsStatus | null>(null)
  const phase = ref<ApplyPhase>('idle')
  const savedAt = ref<number | null>(null)
  const appliedAt = ref<number | null>(null)
  /** True when the last status read failed; the page keeps what it last had. */
  const failed = ref(false)
  const now = ref(Date.now())
  /**
   * The revision the save itself was given. ops draws every maintenance and update gate
   * revision from one sequence and serves the greatest as the snapshot's, so a snapshot
   * at or past this one holds this save, and an earlier unrelated change cannot stand in.
   */
  let target = 0
  let ticker: ReturnType<typeof setInterval> | null = null

  const expectedSeconds = computed(
    () => status.value?.expectedApplySeconds ?? DEFAULT_EXPECTED_APPLY_SECONDS,
  )
  const elapsedSeconds = computed(() =>
    savedAt.value === null ? 0 : Math.max(0, (now.value - savedAt.value) / 1000),
  )
  const remainingSeconds = computed(() =>
    Math.max(0, Math.ceil(expectedSeconds.value - elapsedSeconds.value)),
  )
  const progress = computed(() => Math.min(1, elapsedSeconds.value / expectedSeconds.value))
  const staleEnforcers = computed<EnforcerSeen[]>(() =>
    (status.value?.enforcers ?? []).filter((entry) => entry.ageSeconds > ENFORCER_STALE_SECONDS),
  )
  /**
   * Enforcers holding a revision above ops's own: they refuse the current policy, so no
   * save reaches them until ops issues a revision above theirs. Shown whether or not this
   * screen saved anything, since it means the policy on the page is not the one in force.
   */
  const aheadEnforcers = computed<EnforcerSeen[]>(() =>
    (status.value?.enforcers ?? []).filter((entry) => entry.ahead),
  )

  function stopTicker(): void {
    if (ticker !== null) {
      clearInterval(ticker)
      ticker = null
    }
  }

  function settle(next: ApplyPhase): void {
    phase.value = next
    if (next !== 'pending') {
      stopTicker()
      fast.stop()
    }
  }

  async function poll(signal: AbortSignal): Promise<void> {
    let read: OpsStatus
    try {
      read = await options.fetchStatus(signal)
    } catch {
      if (!signal.aborted) failed.value = true
      return
    }
    if (signal.aborted) return
    failed.value = false
    status.value = read
    now.value = Date.now()
    if (phase.value !== 'pending' && phase.value !== 'timeout') return
    if (read.applied && read.snapshotRevision >= target) {
      appliedAt.value = Date.now()
      settle('applied')
    } else if (
      phase.value === 'pending' &&
      elapsedSeconds.value > TIMEOUT_FACTOR * read.expectedApplySeconds
    ) {
      settle('timeout')
    }
  }

  const fast = usePolling({
    fn: poll,
    intervalMs: options.fastMs ?? FAST_POLL_MS,
    target: options.target,
    autoStart: false,
  })
  const slow = usePolling({
    fn: poll,
    intervalMs: options.slowMs ?? SLOW_POLL_MS,
    target: options.target,
    autoStart: false,
  })

  /** Start the slow poll. Call once the screen has loaded, not before: a refused read never polls. */
  function begin(): void {
    slow.start()
  }

  /**
   * A save went through: follow it until the enforcers hold it. `revision` is the one the
   * PUT answered with for the record it wrote.
   */
  function markSaved(revision: number): void {
    target = revision
    savedAt.value = Date.now()
    now.value = savedAt.value
    appliedAt.value = null
    phase.value = 'pending'
    stopTicker()
    ticker = setInterval(() => {
      now.value = Date.now()
      // Time alone can move pending to timeout, so a stalled status read still warns.
      if (
        phase.value === 'pending' &&
        elapsedSeconds.value > TIMEOUT_FACTOR * expectedSeconds.value
      ) {
        settle('timeout')
      }
    }, 1000)
    fast.stop()
    fast.start()
  }

  function stopAll(): void {
    stopTicker()
    fast.stop()
    slow.stop()
  }
  if (getCurrentInstance() !== null) onBeforeUnmount(stopAll)

  return {
    status,
    phase,
    savedAt,
    appliedAt,
    failed,
    expectedSeconds,
    elapsedSeconds,
    remainingSeconds,
    progress,
    staleEnforcers,
    aheadEnforcers,
    begin,
    markSaved,
    stop: stopAll,
  }
}

export type ApplyFeedback = ReturnType<typeof useApplyFeedback>
