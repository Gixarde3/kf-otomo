/**
 * Which stretches of a series are drawn as a break in the line.
 *
 * uPlot with `spanGaps: false` breaks the line on both sides of a null, so one
 * missed sample looks like a chunk cut out of an otherwise continuous line. A
 * short run of nulls is a late or dropped scrape, not an outage, so it is drawn
 * through; a longer run is real missing data and stays a visible gap. The null
 * itself is still a null (the legend reads it as an em dash): only the stroke
 * bridges it, nothing is interpolated into the data.
 */

/** The most consecutive nulls that are drawn through rather than left blank. */
export const MAX_BRIDGED_NULLS = 2

/**
 * The index pairs `[before, after]` that bracket every null run longer than
 * `maxBridged`, within `[from, to]` inclusive. `before` and `after` are the
 * neighbouring points that have a value; a run touching either end of the window
 * has no neighbour on that side, needs no gap (the line just starts or stops
 * there), and is left out.
 */
export function longNullRuns(
  values: ArrayLike<number | null | undefined>,
  from: number,
  to: number,
  maxBridged: number = MAX_BRIDGED_NULLS,
): [number, number][] {
  const runs: [number, number][] = []
  let runStart = -1

  for (let index = Math.max(from, 0); index <= Math.min(to, values.length - 1); index += 1) {
    const isNull = values[index] === null || values[index] === undefined
    if (isNull) {
      if (runStart === -1) runStart = index
      continue
    }
    if (runStart !== -1) {
      const length = index - runStart
      if (runStart > from && length > maxBridged) runs.push([runStart - 1, index])
      runStart = -1
    }
  }

  return runs
}

/**
 * Fills the nulls that mean "nothing happened" with zero, for a series where that
 * is true: a request rate, where a service that is up and idle has no samples
 * rather than samples of 0 (a counter does not exist until its first increment).
 *
 * Only the runs the chart would leave blank are filled: a run at either end of
 * the window, and a run longer than `maxBridged` in the middle. A short interior
 * run is a dropped scrape, not an outage, and filling it would draw a false dip
 * to zero in the middle of busy traffic; it stays null and the chart draws
 * through it.
 *
 * Returns a new array; the input is not modified.
 */
export function zeroFillOutages(
  values: readonly (number | null)[],
  maxBridged: number = MAX_BRIDGED_NULLS,
): (number | null)[] {
  const filled = [...values]
  let runStart = -1

  for (let index = 0; index <= values.length; index += 1) {
    const isNull = index < values.length && values[index] === null
    if (isNull) {
      if (runStart === -1) runStart = index
      continue
    }
    if (runStart !== -1) {
      const touchesEdge = runStart === 0 || index === values.length
      if (touchesEdge || index - runStart > maxBridged) filled.fill(0, runStart, index)
      runStart = -1
    }
  }

  return filled
}
