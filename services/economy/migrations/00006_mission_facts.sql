-- otomo:compat backward
-- Fact-track progress: one row per (player, track, period) for a track that listens to a declared
-- fact.
--
-- progress_counter is untouched. A counter is an implicit fact (counter.<name>.advanced with the
-- integer field value), so /progress keeps writing the rows a live deployment already holds while a
-- track that names a declared fact accumulates here. A track uses exactly one of the two
-- accumulators, which is why the two tables can coexist without a migration of existing progress.
--
-- The value column is a running scalar: count and sum add to it, max keeps the largest contribution
-- seen in the period. A condition that a report fails writes nothing, so an event that did not match
-- cannot move a max.
--
-- The op set grows once more. A fact report is a keyed call like a progress report, but the result it
-- stores has a different shape, so it needs its own op: reusing one key for both must be an
-- idempotency-reuse refusal, not a replay of the wrong body.

-- +goose Up
CREATE TABLE progress_fact (
    player_id  uuid NOT NULL,
    track_id   text NOT NULL CHECK (track_id <> ''),
    period     text NOT NULL CHECK (period <> ''),
    value      bigint NOT NULL DEFAULT 0 CHECK (value >= 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (player_id, track_id, period)
);

ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','gauge','consume','attrs','advance','fact'));

-- +goose Down
ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
-- NOT VALID for the same reason the earlier rollbacks are: a database that has already served a fact
-- report holds rows this older constraint refuses, and a rollback that fails on existing rows is a
-- rollback an operator cannot use. New rows are checked; 00001's table carries the old ones away.
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','gauge','consume','attrs','advance')) NOT VALID;
DROP TABLE progress_fact;
