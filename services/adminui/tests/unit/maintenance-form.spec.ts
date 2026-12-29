import { describe, expect, it } from 'vitest'

import type { MaintenanceState } from '@/api/ops'
import {
  carriedFrom,
  closesMore,
  describeWindow,
  errorsFor,
  formFrom,
  hasChanges,
  newWriteExemptions,
  payloadFrom,
  toIso,
  toIsoIn,
  toLocalIn,
  toLocalInput,
  utcLabel,
  withZone,
  zoneChoices,
  type MaintenanceForm,
} from '@/liveops/maintenanceForm'

/**
 * The maintenance form's rules, without a component.
 *
 * Each case is a rule the service also enforces (`services/ops/internal/api/
 * maintenance.go`), so a mismatch here is either a form that lets a save through to
 * a 400 or a form that refuses something the service accepts — both worth failing on
 * before a browser is involved.
 */

function state(overrides: Partial<MaintenanceState> = {}): MaintenanceState {
  return {
    revision: 812,
    mode: 'off',
    blockLogin: false,
    startsAt: null,
    endsAt: null,
    warnLeadSeconds: 0,
    exemptClasses: ['auth.refresh', 'patch.read'],
    noticeId: null,
    title: { en: 'Scheduled maintenance', ja: 'メンテナンス' },
    message: { en: 'Back shortly.', ja: 'すぐ戻ります。' },
    updatedBy: 'system',
    updatedAt: '2026-10-20T09:00:00Z',
    ...overrides,
  }
}

/** The clock the schedule rules read, so the dates below stay in the future whenever this runs. */
const NOW = new Date('2026-10-27T12:00:00Z')

// The forms below are written in UTC so a date in a test is the instant it names, whatever
// zone the machine running the tests is in.
function form(overrides: Partial<MaintenanceForm> = {}): MaintenanceForm {
  return { ...formFrom(state(), 'UTC'), ...overrides }
}

function onlyProblems(overrides: Partial<MaintenanceForm>): string[] {
  return Object.values(errorsFor(form(overrides), NOW)).filter(
    (problem): problem is string => typeof problem === 'string',
  )
}

describe('errorsFor', () => {
  it('accepts the record as it was loaded', () => {
    expect(onlyProblems({})).toEqual([])
  })

  it('requires a message while the gate is on, and not while it is off', () => {
    expect(onlyProblems({ mode: 'hard', message: '   ' })).toEqual([
      'Say something: players see this while the game is closed.',
    ])
    expect(onlyProblems({ mode: 'warning', message: '' })).toHaveLength(1)
    expect(onlyProblems({ mode: 'off', message: '' })).toEqual([])
  })

  it('caps the message and the title', () => {
    expect(onlyProblems({ mode: 'hard', message: 'a'.repeat(2001) })[0]).toContain('2000')
    expect(onlyProblems({ title: 'a'.repeat(201) })[0]).toContain('200')
    expect(onlyProblems({ title: 'a'.repeat(200) })).toEqual([])
  })

  it('treats the schedule as a pair, in order', () => {
    expect(onlyProblems({ startsAt: '2026-10-28T02:00', endsAt: '' })).toEqual([
      'Choose when maintenance ends, or clear the start.',
    ])
    expect(onlyProblems({ startsAt: '', endsAt: '2026-10-28T03:00' })).toEqual([
      'Choose when maintenance starts, or clear the end.',
    ])
    expect(onlyProblems({ startsAt: '2026-10-28T03:00', endsAt: '2026-10-28T02:00' })).toEqual([
      'It must end after it starts.',
    ])
    // Equal ends are not "after", so they are refused too.
    expect(onlyProblems({ startsAt: '2026-10-28T02:00', endsAt: '2026-10-28T02:00' })).toHaveLength(
      1,
    )
    expect(onlyProblems({ startsAt: '2026-10-28T02:00', endsAt: '2026-10-28T02:30' })).toEqual([])
  })

  it('holds a window to 24 hours, as the service does (R20)', () => {
    expect(onlyProblems({ startsAt: '2026-10-28T00:00', endsAt: '2026-10-29T00:00' })).toEqual([])
    expect(onlyProblems({ startsAt: '2026-10-28T00:00', endsAt: '2026-10-29T00:01' })).toEqual([
      'A window can last at most 24 hours.',
    ])
  })

  it('refuses a window that is already over, but not one that only just ended', () => {
    expect(onlyProblems({ startsAt: '2026-10-27T10:00', endsAt: '2026-10-27T11:00' })).toEqual([
      'That window is already over. Choose a later one.',
    ])
    // Ends this very minute: the service still calls it current (it allows a minute's slack).
    expect(onlyProblems({ startsAt: '2026-10-27T11:00', endsAt: '2026-10-27T12:00' })).toEqual([])
    // Ended a minute ago or more: over.
    expect(onlyProblems({ startsAt: '2026-10-27T11:00', endsAt: '2026-10-27T11:59' })).toHaveLength(
      1,
    )
    // Started in the past and still running is fine.
    expect(onlyProblems({ startsAt: '2026-10-27T11:00', endsAt: '2026-10-27T13:00' })).toEqual([])
  })

  it('judges the times in the zone they are written in', () => {
    // 07:00 to 08:00 in Singapore is 23:00 to 00:00 UTC the evening before: over by NOW.
    expect(
      onlyProblems({
        timeZone: 'Asia/Singapore',
        startsAt: '2026-10-27T07:00',
        endsAt: '2026-10-27T08:00',
      }),
    ).toHaveLength(1)
    // 21:00 to 22:00 in Singapore is 13:00 to 14:00 UTC: still ahead.
    expect(
      onlyProblems({
        timeZone: 'Asia/Singapore',
        startsAt: '2026-10-27T21:00',
        endsAt: '2026-10-27T22:00',
      }),
    ).toEqual([])
  })

  it('holds the warning lead to 0..3600 whole seconds', () => {
    expect(onlyProblems({ warnLeadSeconds: -1 })).toHaveLength(1)
    expect(onlyProblems({ warnLeadSeconds: 3601 })).toHaveLength(1)
    expect(onlyProblems({ warnLeadSeconds: Number.NaN })).toHaveLength(1)
    expect(onlyProblems({ warnLeadSeconds: 3600 })).toEqual([])
  })

  it('refuses an exemption list longer than the service takes', () => {
    expect(
      onlyProblems({ exemptions: Array.from({ length: 65 }, (_, i) => `c.${i}`) })[0],
    ).toContain('At most 64')
  })

  it('caps the audit note', () => {
    expect(onlyProblems({ reason: 'x'.repeat(501) })[0]).toContain('500')
  })
})

describe('hasChanges', () => {
  it('is false for the record as loaded, and true once anything differs', () => {
    expect(hasChanges(formFrom(state(), 'UTC'), state())).toBe(false)
    expect(hasChanges(form({ message: 'Different.' }), state())).toBe(true)
    expect(hasChanges(form({ mode: 'hard', message: 'Down.' }), state())).toBe(true)
    // A note on its own is a change: it is the reason the audit trail will keep.
    expect(hasChanges(form({ reason: 'platform upgrade' }), state())).toBe(true)
  })

  it('counts an exemption ticked or cleared, in any order', () => {
    expect(hasChanges(form({ exemptions: ['patch.read', 'auth.refresh'] }), state())).toBe(false)
    expect(
      hasChanges(form({ exemptions: ['auth.refresh', 'patch.read', 'session.read'] }), state()),
    ).toBe(true)
  })

  it('does not count switching the zone a saved window is read in', () => {
    const scheduled = state({
      mode: 'hard',
      startsAt: '2026-10-28T02:00:00Z',
      endsAt: '2026-10-28T03:00:00Z',
    })
    const moved = withZone(formFrom(scheduled, 'UTC'), 'Asia/Tokyo')
    expect(moved.startsAt).toBe('2026-10-28T11:00')
    expect(hasChanges(moved, scheduled)).toBe(false)
  })
})

describe('payloadFrom', () => {
  it('sends the console locale, and carries the others untouched', () => {
    const loaded = state()
    const payload = payloadFrom(formFrom(loaded, 'UTC'), carriedFrom(loaded))

    expect(payload.mode).toBe('off')
    expect(payload.message).toEqual({ en: 'Back shortly.', ja: 'すぐ戻ります。' })
    expect(payload.title).toEqual({ en: 'Scheduled maintenance', ja: 'メンテナンス' })
    // No reason typed, so none sent: the service supplies its own default.
    expect(payload.reason).toBeUndefined()
  })

  it('replaces the console locale and leaves the others alone', () => {
    const loaded = state()
    const payload = payloadFrom(
      { ...formFrom(loaded, 'UTC'), message: '  Down for a fix.  ', title: '' },
      carriedFrom(loaded),
    )

    expect(payload.message).toEqual({ en: 'Down for a fix.', ja: 'すぐ戻ります。' })
    // An emptied title in the console's locale is removed, not stored as "".
    expect(payload.title).toEqual({ ja: 'メンテナンス' })
  })

  it('sends the schedule as RFC 3339, and null when it is cleared', () => {
    const loaded = state({ startsAt: '2026-10-28T02:00:00Z', endsAt: '2026-10-28T02:30:00Z' })
    const payload = payloadFrom(formFrom(loaded, 'UTC'), carriedFrom(loaded))
    expect(payload.startsAt).toBe('2026-10-28T02:00:00.000Z')
    expect(payload.endsAt).toBe('2026-10-28T02:30:00.000Z')

    const cleared = payloadFrom(
      { ...formFrom(loaded, 'UTC'), startsAt: '', endsAt: '' },
      carriedFrom(loaded),
    )
    expect(cleared.startsAt).toBeNull()
    expect(cleared.endsAt).toBeNull()
  })

  it('sends the audit note only when one was typed', () => {
    const loaded = state()
    const payload = payloadFrom(
      { ...formFrom(loaded, 'UTC'), reason: '  a platform upgrade ' },
      carriedFrom(loaded),
    )
    expect(payload.reason).toBe('a platform upgrade')
  })

  it('sends the ticked exemptions, sorted', () => {
    const loaded = state()
    const payload = payloadFrom(
      { ...formFrom(loaded, 'UTC'), exemptions: ['session.read', 'patch.read'] },
      carriedFrom(loaded),
    )
    expect(payload.exemptClasses).toEqual(['patch.read', 'session.read'])
  })

  it('saves a schedule typed in another zone as the UTC instant it is', () => {
    const loaded = state()
    const payload = payloadFrom(
      {
        ...formFrom(loaded, 'Asia/Singapore'),
        startsAt: '2026-10-28T10:00',
        endsAt: '2026-10-28T11:00',
      },
      carriedFrom(loaded),
    )
    expect(payload.startsAt).toBe('2026-10-28T02:00:00.000Z')
    expect(payload.endsAt).toBe('2026-10-28T03:00:00.000Z')
  })
})

describe('time zones', () => {
  it('converts a wall-clock time to the UTC instant, either side of a daylight change', () => {
    // New York is UTC-4 until 1 Nov 2026 and UTC-5 after it.
    expect(toIsoIn('2026-10-31T20:00', 'America/New_York')).toBe('2026-11-01T00:00:00.000Z')
    expect(toIsoIn('2026-11-01T20:00', 'America/New_York')).toBe('2026-11-02T01:00:00.000Z')
    expect(toIsoIn('2026-10-28T10:00', 'Asia/Singapore')).toBe('2026-10-28T02:00:00.000Z')
  })

  it('writes an instant back as the same wall-clock time', () => {
    expect(toLocalIn('2026-11-02T01:00:00Z', 'America/New_York')).toBe('2026-11-01T20:00')
    expect(toLocalIn('2026-10-28T02:00:00Z', 'Asia/Singapore')).toBe('2026-10-28T10:00')
  })

  it('shows the UTC value that will be saved', () => {
    expect(utcLabel('2026-10-28T10:00', 'Asia/Singapore')).toBe('2026-10-28 02:00 UTC')
    expect(utcLabel('', 'UTC')).toBe('')
    expect(utcLabel('nonsense', 'UTC')).toBe('')
  })

  it('refuses a zone the runtime does not know rather than guessing', () => {
    expect(toIsoIn('2026-10-28T10:00', 'Mars/Olympus')).toBeNull()
  })

  it('keeps the instant when the zone changes, and leaves an empty field empty', () => {
    const moved = withZone(form({ startsAt: '2026-10-28T02:00', endsAt: '' }), 'Asia/Singapore')
    expect(moved.timeZone).toBe('Asia/Singapore')
    expect(moved.startsAt).toBe('2026-10-28T10:00')
    expect(moved.endsAt).toBe('')
  })

  it('lists the zone in use and the common ones, each once', () => {
    const zones = zoneChoices('UTC')
    expect(zones[0]).toBe('UTC')
    expect(new Set(zones).size).toBe(zones.length)
    expect(zones).toContain('Asia/Singapore')
  })

  it('keeps the browser-zone helpers the rest of the app used', () => {
    const iso = '2026-10-28T02:00:00Z'
    const local = toLocalInput(iso)
    expect(local).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/)
    expect(new Date(toIso(local) ?? '').getTime()).toBe(new Date(iso).getTime())
    expect(toLocalInput(null)).toBe('')
    expect(toLocalInput('not a date')).toBe('')
    expect(toIso('')).toBeNull()
    expect(toIso('nonsense')).toBeNull()
  })
})

describe('closesMore', () => {
  it('is true for off to warning or hard, warning to hard, and new logins newly refused', () => {
    expect(closesMore(state({ mode: 'off' }), form({ mode: 'warning' }))).toBe(true)
    expect(closesMore(state({ mode: 'off' }), form({ mode: 'hard' }))).toBe(true)
    expect(closesMore(state({ mode: 'warning' }), form({ mode: 'hard' }))).toBe(true)
    expect(closesMore(state({ mode: 'hard' }), form({ mode: 'hard', blockLogin: true }))).toBe(true)
  })

  it('is false for loosening or for editing words, so an incident is never slowed', () => {
    expect(closesMore(state({ mode: 'hard' }), form({ mode: 'off' }))).toBe(false)
    expect(closesMore(state({ mode: 'hard' }), form({ mode: 'warning' }))).toBe(false)
    expect(
      closesMore(
        state({ mode: 'hard', blockLogin: true }),
        form({ mode: 'hard', blockLogin: true }),
      ),
    ).toBe(false)
  })
})

describe('newWriteExemptions', () => {
  const writes = ['session.write', 'economy.write']

  it('names the write classes this save would newly exempt', () => {
    expect(
      newWriteExemptions(state(), form({ exemptions: ['session.write', 'patch.read'] }), writes),
    ).toEqual(['session.write'])
  })

  it('ignores a write class that was already exempt', () => {
    const loaded = state({ exemptClasses: ['session.write'] })
    expect(newWriteExemptions(loaded, form({ exemptions: ['session.write'] }), writes)).toEqual([])
  })
})

describe('describeWindow', () => {
  it('says the game is open when the gate is off', () => {
    expect(describeWindow(state(), 'UTC')).toEqual(['The game is open. No window is in force.'])
  })

  it('says an unscheduled window is in force from the save', () => {
    expect(describeWindow(state({ mode: 'hard' }), 'UTC')[0]).toContain(
      'from the moment it was saved',
    )
  })

  it('gives the effective start in the zone asked for, and when the warning begins', () => {
    const lines = describeWindow(
      state({
        mode: 'hard',
        startsAt: '2026-10-28T02:00:00Z',
        endsAt: '2026-10-28T03:00:00Z',
        warnLeadSeconds: 600,
      }),
      'Asia/Singapore',
    )
    expect(lines).toEqual([
      'Players are warned from 2026-10-28 09:50 Asia/Singapore.',
      'Players are blocked from 2026-10-28 10:00 Asia/Singapore until 2026-10-28 11:00 Asia/Singapore.',
    ])
  })
})
