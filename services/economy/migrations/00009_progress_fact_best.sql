-- otomo:compat backward
-- A fact track's high-water mark, so a streak can be measured at its peak.
--
-- progress_fact holds one number per (player, track, period). For a count, a sum or a max that number
-- only rises, so the track's best is its value and nothing more needs storing. A streak is a number
-- that falls to zero when the run ends, and a step over it means "you once reached 5": the peak is
-- what an achievement records. So the row keeps the peak beside the value, as progress_counter has
-- since 00005 for gauges:
--
--   * value - the present run, which a reset sets back to 0;
--   * best  - the high-water mark of this row (this period), which never decreases.
--
-- Both are written by one statement, `value = value + 1, best = GREATEST(best, value + 1)`, under the
-- row's lock, which is what makes a streak safe against two reports racing: the increment is done by
-- the database on the row it holds locked, never by a caller that read the value first.
--
-- It is maintained for every row, not only streak ones, for the reason 00005 gives: a count that is
-- later re-declared as a streak starts from an honest peak. There is deliberately no CHECK that
-- best >= value: a deployment rolled back to the previous release writes rows without the column and
-- a constraint would refuse its inserts. Readers of a streak take GREATEST(best, value).
--
-- The column is NOT NULL DEFAULT 0, a catalogue change rather than a rewrite in Postgres 11+, and the
-- backfill sets best = value for the rows written before it.

-- +goose Up
ALTER TABLE progress_fact ADD COLUMN best bigint NOT NULL DEFAULT 0 CHECK (best >= 0);
UPDATE progress_fact SET best = value;

-- +goose Down
ALTER TABLE progress_fact DROP COLUMN best;
