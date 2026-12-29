-- otomo:compat breaking
-- otomo:compat-note old code writes progress_counter.value without best, violating CHECK best >= value
-- A counter that can go down, so a streak can be measured at its peak.
--
-- What was missing: progress_counter holds one number per (player, counter, period) and every write
-- adds a delta to it. That expresses a total — wins, kilometres, matches played — and nothing else.
-- A "current run length" counter is not a total: it is 5 while the run lasts and 0 the moment it ends,
-- and what a ladder over it means is "you once reached 5". Addition cannot express that, because
-- there is no arrangement of positive deltas that makes a number fall.
--
-- So a row keeps two numbers:
--
--   * value — the present value, which a gauge report sets outright and which may fall to zero;
--   * best  — the high-water mark, which never decreases.
--
-- A gauge track's step target is compared against best, not value, and the reason is the whole point
-- of the change: an achievement must stay earned. If the comparison were the present value, a player
-- who reached 5 and then fell back would read "reach 5: 0/5", and a
-- rung already claimed and paid would sit above a rung the service now says was never reached. The
-- peak is the fact the achievement records; the present value is only where the player is now, which
-- is what a game shows as "on a streak of 3".
--
-- Why a column and not a second table:
--
--   * Both numbers belong to one row and are written by one statement. The set is
--     `value = $4, best = GREATEST(best, $4)`, which is one lock, one write, and an invariant the
--     database can check — best >= value always. A side table would need the same lock, a join on
--     every read, and a second way for a counter to be half-written.
--   * Every reader already reads this row to decide what is claimable (store.counterState). Adding a
--     column keeps that one read; a side table would make the claim path a join it does not have.
--
-- What the choice gives up: `best` is meaningless for a cumulative counter — it equals `value`,
-- because a cumulative counter only rises. It is maintained for those rows anyway, by the same
-- GREATEST, so that a counter re-declared as a gauge starts from an honest peak rather than from
-- zero, and so that one read answers both modes without the reader knowing which it is looking at.
--
-- `best` is per (player, counter, period), like `value`, which is what makes a daily streak's peak
-- "today's best" and a lifetime one's peak "the player's best ever" — the lifetime term's period is
-- the constant 'all', so its row is never reset and its mark is never reset with it.
--
-- Existing rows work unchanged. The column is NOT NULL DEFAULT 0, which is a catalogue change rather
-- than a table rewrite in Postgres 11+, and the backfill sets best = value for every row written
-- before this migration: a cumulative counter's peak is what it has reached. The check constraint is
-- added after the backfill, so it validates against honest numbers on the first attempt.

-- +goose Up
ALTER TABLE progress_counter ADD COLUMN best bigint NOT NULL DEFAULT 0;
UPDATE progress_counter SET best = value;
ALTER TABLE progress_counter ADD CONSTRAINT progress_counter_best_nonnegative CHECK (best >= 0);
-- The one invariant a gauge cannot break: a present value above the peak is not a peak. It is also
-- what makes "never decreases" enforceable rather than a promise the Go code keeps by hand.
ALTER TABLE progress_counter ADD CONSTRAINT progress_counter_best_covers_value CHECK (best >= value);

-- The op set grows once more: a gauge set is its own keyed call, kept apart from 'progress' so the
-- same key on the two routes is a key reuse rather than an answer in the other route's shape.
-- Dropped and re-added by name because 00001 declared the constraint inline on the column and
-- Postgres named it idempotency_op_check.
ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','consume','attrs','advance','gauge'));

-- +goose Down
ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
-- NOT VALID for the same reason 00002's and 00003's rollbacks are: a database that has already
-- served a gauge call holds rows this older constraint would refuse, and a rollback that fails on
-- existing rows is a rollback an operator cannot use. New rows are checked; the older ones stay.
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','consume','attrs','advance')) NOT VALID;
ALTER TABLE progress_counter DROP CONSTRAINT progress_counter_best_covers_value;
ALTER TABLE progress_counter DROP CONSTRAINT progress_counter_best_nonnegative;
ALTER TABLE progress_counter DROP COLUMN best;
