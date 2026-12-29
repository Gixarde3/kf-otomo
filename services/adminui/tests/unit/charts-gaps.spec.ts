import { describe, expect, it } from 'vitest'

import { longNullRuns, MAX_BRIDGED_NULLS, zeroFillOutages } from '@/charts/gaps'

/**
 * Which null runs the chart leaves as a break. A short run is a dropped scrape
 * and is drawn through; a long one is an outage and stays blank.
 */

describe('longNullRuns', () => {
  it('draws through an isolated null', () => {
    expect(longNullRuns([1, 2, null, 4, 5], 0, 4)).toEqual([])
  })

  it('draws through a run up to the bridging limit', () => {
    const values = [1, ...Array<null>(MAX_BRIDGED_NULLS).fill(null), 2]
    expect(longNullRuns(values, 0, values.length - 1)).toEqual([])
  })

  it('brackets a run longer than the limit with its valued neighbours', () => {
    const values = [1, 2, null, null, null, 6, 7]
    expect(longNullRuns(values, 0, 6)).toEqual([[1, 5]])
  })

  it('reports each long run separately and ignores the short one between them', () => {
    const values = [1, null, null, null, 5, null, 7, null, null, null, 11]
    expect(longNullRuns(values, 0, 10)).toEqual([
      [0, 4],
      [6, 10],
    ])
  })

  it('needs no gap for a run at either end of the window', () => {
    const values = [null, null, null, 4, 5, null, null, null]
    expect(longNullRuns(values, 0, 7)).toEqual([])
  })

  it('stays inside the visible index range', () => {
    const values = [1, null, null, null, 5, 6]
    expect(longNullRuns(values, 4, 5)).toEqual([])
    expect(longNullRuns(values, 0, 5)).toEqual([[0, 4]])
  })

  it('honours an explicit limit', () => {
    expect(longNullRuns([1, null, 3], 0, 2, 0)).toEqual([[0, 2]])
  })
})

describe('zeroFillOutages', () => {
  it('fills a leading run, so a service with no early samples starts on zero', () => {
    expect(zeroFillOutages([null, null, 3, 4])).toEqual([0, 0, 3, 4])
  })

  it('fills a trailing run', () => {
    expect(zeroFillOutages([3, 4, null])).toEqual([3, 4, 0])
  })

  it('fills an interior run longer than the bridging limit', () => {
    const values = [5, ...Array<null>(MAX_BRIDGED_NULLS + 1).fill(null), 5]
    expect(zeroFillOutages(values)).toEqual([5, 0, 0, 0, 5])
  })

  it('leaves a short interior run null, so a dropped scrape is not a dip to zero', () => {
    expect(zeroFillOutages([5, null, 5])).toEqual([5, null, 5])
    expect(zeroFillOutages([5, null, null, 5])).toEqual([5, null, null, 5])
  })

  it('fills a series that is null throughout', () => {
    expect(zeroFillOutages([null, null, null])).toEqual([0, 0, 0])
  })

  it('keeps real zeros and values, and does not modify its input', () => {
    const input = [null, 0, 2, null]
    expect(zeroFillOutages(input)).toEqual([0, 0, 2, 0])
    expect(input).toEqual([null, 0, 2, null])
  })

  it('returns an empty array for an empty series', () => {
    expect(zeroFillOutages([])).toEqual([])
  })
})
