import { mount } from '@vue/test-utils'
import { defineComponent, h } from 'vue'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { readOpsStatus, type OpsStatus } from '@/api/ops'
import { useApplyFeedback, type ApplyFeedback } from '@/composables/useApplyFeedback'
import type { PollingTarget } from '@/composables/usePolling'

/**
 * Following a save to "applied": pending with a countdown, applied when ops says every
 * enforcer holds the revision, a warning at twice the expected time, polling every 3 s
 * after a save and every 30 s otherwise, and nothing left running after unmount.
 * Time is faked; the status is scripted.
 */

const target: PollingTarget = {
  visibilityState: 'visible',
  addEventListener: () => undefined,
  removeEventListener: () => undefined,
}

function status(over: Partial<OpsStatus> = {}): OpsStatus {
  return {
    effectiveMode: 'off',
    effectiveUntil: null,
    noticeId: null,
    snapshotRevision: 10,
    applied: true,
    appliedReason: 'applied',
    expectedApplySeconds: 35,
    enforcers: [
      {
        role: 'gateway',
        instance: 'gw-1',
        heldRevision: 10,
        lastSeen: '',
        ageSeconds: 2,
        ahead: false,
      },
    ],
    ...over,
  }
}

function host(fetchStatus: (signal: AbortSignal) => Promise<OpsStatus>) {
  const box: { feedback?: ApplyFeedback } = {}
  const wrapper = mount(
    defineComponent({
      setup() {
        box.feedback = useApplyFeedback({ fetchStatus, target })
        return () => h('div')
      },
    }),
  )
  return { wrapper, feedback: box.feedback as ApplyFeedback }
}

beforeEach(() => {
  vi.useFakeTimers()
  vi.setSystemTime(new Date('2026-10-27T12:00:00Z'))
})

afterEach(() => {
  vi.useRealTimers()
})

describe('useApplyFeedback', () => {
  it('is idle and does nothing until begun', async () => {
    const fetchStatus = vi.fn(() => Promise.resolve(status()))
    const { wrapper, feedback } = host(fetchStatus)
    await vi.advanceTimersByTimeAsync(120_000)
    expect(fetchStatus).not.toHaveBeenCalled()
    expect(feedback.phase.value).toBe('idle')
    wrapper.unmount()
  })

  it('goes from pending to applied when the enforcers catch up', async () => {
    let current = status()
    const fetchStatus = vi.fn(() => Promise.resolve(current))
    const { wrapper, feedback } = host(fetchStatus)
    feedback.begin()
    await vi.advanceTimersByTimeAsync(0)
    expect(feedback.status.value?.snapshotRevision).toBe(10)

    // The save moved the snapshot to 11; the gateway still holds 10.
    current = status({
      snapshotRevision: 11,
      applied: false,
      appliedReason: 'enforcers_behind',
      enforcers: [
        {
          role: 'gateway',
          instance: 'gw-1',
          heldRevision: 10,
          lastSeen: '',
          ageSeconds: 2,
          ahead: false,
        },
      ],
    })
    feedback.markSaved(11)
    await vi.advanceTimersByTimeAsync(0)
    expect(feedback.phase.value).toBe('pending')
    expect(feedback.remainingSeconds.value).toBe(35)

    await vi.advanceTimersByTimeAsync(9_000)
    expect(feedback.phase.value).toBe('pending')
    expect(feedback.remainingSeconds.value).toBe(26)
    expect(feedback.progress.value).toBeCloseTo(9 / 35)

    current = status({ snapshotRevision: 11, applied: true })
    await vi.advanceTimersByTimeAsync(3_000)
    expect(feedback.phase.value).toBe('applied')
    expect(feedback.appliedAt.value).toBe(Date.now())

    // Applied: the 3 s poll is over; only the 30 s one remains.
    fetchStatus.mockClear()
    await vi.advanceTimersByTimeAsync(9_000)
    expect(fetchStatus).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(21_000)
    expect(fetchStatus).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('does not take an earlier, unrelated revision for this save', async () => {
    // A colleague's change at 14 is long applied; this save was given 15.
    let current = status({ snapshotRevision: 14, applied: true })
    const fetchStatus = vi.fn(() => Promise.resolve(current))
    const { wrapper, feedback } = host(fetchStatus)
    feedback.begin()
    await vi.advanceTimersByTimeAsync(0)
    feedback.markSaved(15)
    await vi.advanceTimersByTimeAsync(6_000)
    expect(feedback.status.value?.applied).toBe(true)
    expect(feedback.phase.value).toBe('pending')

    // ops has built 15 but an enforcer still holds 14: not applied either.
    current = status({ snapshotRevision: 15, applied: false })
    await vi.advanceTimersByTimeAsync(3_000)
    expect(feedback.phase.value).toBe('pending')

    current = status({ snapshotRevision: 15, applied: true })
    await vi.advanceTimersByTimeAsync(3_000)
    expect(feedback.phase.value).toBe('applied')
    wrapper.unmount()
  })

  it('does not depend on a baseline: a status read that is 30 s old, missing or failed changes nothing', async () => {
    // The only read before the save fails, so there is no baseline to compare with.
    let calls = 0
    let current = status({ snapshotRevision: 10, applied: true })
    const fetchStatus = vi.fn(() => {
      calls += 1
      return calls === 1 ? Promise.reject(new Error('503')) : Promise.resolve(current)
    })
    const { wrapper, feedback } = host(fetchStatus)
    feedback.begin()
    await vi.advanceTimersByTimeAsync(0)
    expect(feedback.failed.value).toBe(true)
    expect(feedback.status.value).toBeNull()

    feedback.markSaved(11)
    await vi.advanceTimersByTimeAsync(0)
    // The first answer after the save is the old, fully applied revision 10.
    expect(feedback.phase.value).toBe('pending')

    current = status({ snapshotRevision: 11, applied: true })
    await vi.advanceTimersByTimeAsync(3_000)
    expect(feedback.phase.value).toBe('applied')
    wrapper.unmount()
  })

  it('ignores a slow answer to a read that began before the save', async () => {
    let release: (value: OpsStatus) => void = () => undefined
    let first = true
    const fetchStatus = vi.fn(() => {
      if (first) {
        first = false
        return new Promise<OpsStatus>((resolve) => {
          release = resolve
        })
      }
      return Promise.resolve(status({ snapshotRevision: 10, applied: true }))
    })
    const { wrapper, feedback } = host(fetchStatus)
    feedback.begin()
    feedback.markSaved(11)
    release(status({ snapshotRevision: 10, applied: true }))
    await vi.advanceTimersByTimeAsync(0)
    expect(feedback.phase.value).toBe('pending')
    wrapper.unmount()
  })

  it('warns when still pending after twice the expected time, and still lands a late applied', async () => {
    let current = status()
    const fetchStatus = vi.fn(() => Promise.resolve(current))
    const { wrapper, feedback } = host(fetchStatus)
    feedback.begin()
    await vi.advanceTimersByTimeAsync(0)
    current = status({ snapshotRevision: 11, applied: false, appliedReason: 'enforcers_behind' })
    feedback.markSaved(11)

    await vi.advanceTimersByTimeAsync(69_000)
    expect(feedback.phase.value).toBe('pending')
    await vi.advanceTimersByTimeAsync(2_000)
    expect(feedback.phase.value).toBe('timeout')

    // The fast poll stopped at the warning; the 30 s poll still runs and still notices.
    current = status({ snapshotRevision: 11, applied: true })
    await vi.advanceTimersByTimeAsync(30_000)
    expect(feedback.phase.value).toBe('applied')
    wrapper.unmount()
  })

  it('polls every 3 s after a save and flags an enforcer silent for over 90 s', async () => {
    const quiet = status({
      snapshotRevision: 11,
      applied: false,
      enforcers: [
        {
          role: 'gateway',
          instance: 'gw-1',
          heldRevision: 11,
          lastSeen: '',
          ageSeconds: 4,
          ahead: false,
        },
        {
          role: 'session',
          instance: '',
          heldRevision: 10,
          lastSeen: '',
          ageSeconds: 200,
          ahead: false,
        },
      ],
    })
    const fetchStatus = vi.fn(() => Promise.resolve(quiet))
    const { wrapper, feedback } = host(fetchStatus)
    feedback.begin()
    await vi.advanceTimersByTimeAsync(0)
    feedback.markSaved(11)
    await vi.advanceTimersByTimeAsync(0)
    fetchStatus.mockClear()
    await vi.advanceTimersByTimeAsync(9_000)
    expect(fetchStatus).toHaveBeenCalledTimes(3)
    expect(feedback.staleEnforcers.value.map((entry) => entry.role)).toEqual(['session'])
    wrapper.unmount()
  })

  it('keeps the last status and says so when a read fails', async () => {
    let fail = false
    const fetchStatus = vi.fn(() =>
      fail ? Promise.reject(new Error('503')) : Promise.resolve(status()),
    )
    const { wrapper, feedback } = host(fetchStatus)
    feedback.begin()
    await vi.advanceTimersByTimeAsync(0)
    fail = true
    await vi.advanceTimersByTimeAsync(30_000)
    expect(feedback.failed.value).toBe(true)
    expect(feedback.status.value?.snapshotRevision).toBe(10)
    wrapper.unmount()
  })

  it('stops every timer and request when the component unmounts', async () => {
    const signals: AbortSignal[] = []
    const fetchStatus = vi.fn((signal: AbortSignal) => {
      signals.push(signal)
      return Promise.resolve(status({ snapshotRevision: 11, applied: false }))
    })
    const { wrapper, feedback } = host(fetchStatus)
    feedback.begin()
    feedback.markSaved(11)
    await vi.advanceTimersByTimeAsync(7_000)
    expect(vi.getTimerCount()).toBeGreaterThan(0)

    wrapper.unmount()
    expect(vi.getTimerCount()).toBe(0)
    const calls = fetchStatus.mock.calls.length
    await vi.advanceTimersByTimeAsync(300_000)
    expect(fetchStatus.mock.calls.length).toBe(calls)
  })
})

describe('readOpsStatus', () => {
  it('reads the applied fields', () => {
    const read = readOpsStatus(
      {
        snapshot: { revision: 5 },
        maintenance: { effective_mode: 'hard' },
        snapshot_revision: 6,
        applied: false,
        applied_reason: 'enforcers_behind',
        expected_apply_seconds: 40,
        enforcers: [
          { role: 'auth', instance: 'a-1', held_revision: 5, last_seen: 't', age_seconds: 1.5 },
          {
            role: 'gateway',
            instance: 'g-1',
            held_revision: 7,
            last_seen: 't',
            age_seconds: 1,
            ahead: true,
          },
        ],
      },
      '/s',
    )
    expect(read).toMatchObject({
      effectiveMode: 'hard',
      snapshotRevision: 6,
      applied: false,
      appliedReason: 'enforcers_behind',
      expectedApplySeconds: 40,
      enforcers: [
        { role: 'auth', instance: 'a-1', heldRevision: 5, ageSeconds: 1.5, ahead: false },
        { role: 'gateway', instance: 'g-1', heldRevision: 7, ahead: true },
      ],
    })
  })

  it('tolerates an ops that predates them', () => {
    const read = readOpsStatus({ snapshot: { revision: 5 }, maintenance: {} }, '/s')
    expect(read).toMatchObject({
      snapshotRevision: 5,
      applied: false,
      expectedApplySeconds: 65,
      enforcers: [],
    })
  })
})
