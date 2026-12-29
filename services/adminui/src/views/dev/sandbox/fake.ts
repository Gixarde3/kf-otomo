/**
 * Helpers for the sandbox examples, which run on fake data with no API behind them.
 *
 * Every example waits a moment before it "saves" or "loads", so that the busy
 * states (a dialog that cannot be dismissed, a spinner, a disabled button) are
 * visible long enough to judge. Real screens will have a real round trip in the
 * same place.
 */

/** Long enough to see a busy state, short enough not to be tedious. */
export const FAKE_LATENCY_MS = 700

export function sleep(ms: number = FAKE_LATENCY_MS): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms))
}
