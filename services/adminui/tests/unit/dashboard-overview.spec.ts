import { describe, expect, it } from 'vitest'

import type { ServiceOverview } from '@/api/dashboard'
import {
  byRequestFlow,
  countHealth,
  errorLevel,
  formatErrors,
  formatLatency,
  formatRate,
  groupServices,
  isObservability,
  observabilitySummary,
  rowTraffic,
  serviceHealth,
  sumSeries,
} from '@/dashboard/overview'

function service(over: Partial<ServiceOverview> = {}): ServiceOverview {
  return {
    name: 'gateway',
    up: true,
    ready: true,
    reason: '',
    rps: 1,
    errorRatio: 0,
    p95Ms: 5,
    version: 'abc1234',
    ...over,
  }
}

describe('serviceHealth: the four states', () => {
  it('is Healthy when up and ready', () => {
    expect(serviceHealth(service())).toBe('ok')
  })

  it('is Degraded when up but not ready, with the service saying why', () => {
    expect(serviceHealth(service({ ready: false, reason: 'not_ready: database' }))).toBe('warn')
  })

  it('is Down when not up', () => {
    expect(serviceHealth(service({ up: false, ready: false }))).toBe('danger')
  })

  it.each(['not probed', 'not probed yet', 'Not probed'])(
    'is Not monitored, never amber, when the Dashboard says "%s"',
    (reason) => {
      expect(serviceHealth(service({ ready: false, reason }))).toBe('neutral')
      expect(serviceHealth(service({ up: false, ready: false, reason }))).toBe('neutral')
    },
  )

  it('does not mistake a real not-ready reason that merely mentions probing', () => {
    expect(serviceHealth(service({ ready: false, reason: 'readiness probed: failing' }))).toBe(
      'warn',
    )
  })
})

describe('counts and groups', () => {
  const list = [
    service({ name: 'config' }),
    service({ name: 'patch', up: false, ready: false }),
    service({ name: 'admin-auth', ready: false, reason: 'db' }),
    service({ name: 'loki', ready: false, reason: 'not probed' }),
    service({ name: 'node_exporter' }),
  ]

  it('summarises the four states', () => {
    expect(countHealth(list)).toEqual({ healthy: 2, degraded: 1, down: 1, notMonitored: 1 })
  })

  it('splits the observability stack from the game services', () => {
    for (const name of [
      'alloy',
      'cadvisor',
      'loki',
      'node_exporter',
      'postgres_exporter',
      'prometheus',
    ]) {
      expect(isObservability(name), name).toBe(true)
    }
    for (const name of ['gateway', 'auth', 'config', 'dashboard', 'allocator']) {
      expect(isObservability(name), name).toBe(false)
    }
    const groups = groupServices(list)
    expect(groups.observability.map((s) => s.name)).toEqual(['loki', 'node_exporter'])
    expect(groups.game.map((s) => s.name)).toEqual(['admin-auth', 'config', 'patch'])
  })

  it('orders by request flow, with unknown services after the known ones, by name', () => {
    const names = ['zeta', 'config', 'gateway', 'alpha', 'auth', 'gateway_dev'].map((name) =>
      service({ name }),
    )
    expect(names.sort(byRequestFlow).map((s) => s.name)).toEqual([
      'gateway',
      'gateway_dev',
      'auth',
      'config',
      'alpha',
      'zeta',
    ])
  })

  it('says all running, or what is wrong, for the collapsed stack', () => {
    expect(observabilitySummary([service({ name: 'loki' }), service({ name: 'alloy' })])).toBe(
      '2 services · all running',
    )
    expect(
      observabilitySummary([service({ name: 'loki', up: false, ready: false }), service()]),
    ).toBe('2 services · 1 down')
  })
})

describe('reading a row', () => {
  it('says "not collected" once when every figure is missing', () => {
    expect(rowTraffic(service({ rps: null, errorRatio: null, p95Ms: null }))).toEqual({
      kind: 'not-collected',
    })
  })

  it('says idle for no traffic, not a row of zeros', () => {
    expect(rowTraffic(service({ rps: 0, errorRatio: 0, p95Ms: 0 })).kind).toBe('idle')
  })

  it('always carries units', () => {
    const traffic = rowTraffic(service({ rps: 0.2, errorRatio: 0, p95Ms: 5 }))
    expect(traffic).toMatchObject({ rate: '0.2 req/s', errors: '0 errors', latency: 'p95 5 ms' })
    expect(formatRate(120.4)).toBe('120 req/s')
    expect(formatLatency(1500)).toBe('1.5 s')
    expect(formatErrors(0.004)).toBe('0.4% errors')
    expect(formatErrors(0.00001)).toBe('<0.1% errors')
  })

  it('names a missing figure instead of showing a dash or a zero', () => {
    expect(rowTraffic(service({ p95Ms: null }))).toMatchObject({ latency: 'p95 not measured' })
    expect(formatErrors(null)).toBe('errors not measured')
  })

  it('colours errors only above a threshold', () => {
    expect(errorLevel(0.002)).toBe('none')
    expect(errorLevel(0.01)).toBe('warn')
    expect(errorLevel(0.05)).toBe('danger')
    expect(errorLevel(null)).toBe('none')
  })

  it('sums request-rate columns per point and keeps a gap a gap', () => {
    expect(sumSeries([{ values: [1, null, null] }, { values: [2, 3, null] }])).toEqual([3, 3, null])
  })
})
