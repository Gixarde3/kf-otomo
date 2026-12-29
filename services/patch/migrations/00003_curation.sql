-- otomo:compat backward
-- Rule-driven curated lists: the snapshot a `patch.curation` rule leaves behind, and the
-- index its queries need.
--
-- A rule ("the most-watched recordings of the last 6 hours, refreshed every 3 hours") is
-- configuration, and lives in Config as the `patch.curation` document. What lives HERE is
-- its output: one row per rule, holding the ordered recording ids the rule selected the
-- last time it ran, when that was, and a hash of the rule that produced them.
--
-- Why a snapshot rather than a query per request. A list that is recomputed on every read
-- reorders under a player's finger and costs a scan of the window for every request; a list
-- that is computed once per `refresh` and held is stable, cheap to serve (a primary-key
-- read plus the ByIDs fetch the manual lists already use) and the same on every replica.
--
-- rule_hash is a digest of the parts of the rule that decide WHAT is selected (name, window,
-- limit, filters, order; not `enabled` and not `refresh`). A worker that sees a stored hash
-- different from the current rule's recomputes at once instead of waiting out the old
-- refresh, so an edited rule is reflected within one worker tick of being published.
--
-- recording_ids is an ordered text[] rather than a child table: it is read and written as a
-- unit, it is at most 500 long, and the order IS the content. It deliberately has no foreign
-- key to recording: a deleted recording is dropped at read time, exactly as a manual list
-- does, so a delete never has to rewrite a snapshot.
--
-- Concurrency is not expressed in the schema: the worker takes a transaction-scoped
-- advisory lock per list name before it evaluates, and the upsert in curation/store.go is
-- conditional on computed_at moving forward, so two replicas cannot both write one cycle
-- and an older result can never overwrite a newer one.

-- +goose Up
CREATE TABLE curation_snapshot (
    list_name     text PRIMARY KEY CHECK (list_name ~ '^[a-z][a-z0-9_.-]{0,63}$'),
    recording_ids text[] NOT NULL CHECK (coalesce(array_length(recording_ids, 1), 0) <= 500),
    computed_at   timestamptz NOT NULL,
    rule_hash     text NOT NULL CHECK (rule_hash ~ '^[0-9a-f]{64}$')
);

-- The window is a lookback on created_at, and every rule has one, so the window predicate is
-- the access path every rule shares. A btree on (created_at DESC, recording_id) serves it in
-- both shapes the planner may want:
--
--   * No meta ordering: ORDER BY created_at DESC, recording_id LIMIT n is exactly this
--     index's order, so the executor walks it from the newest row, applies the remaining
--     filters as it goes, and stops after n matches. A common tag fills the limit within a
--     few hundred rows.
--   * A meta ordering: the executor must see every row in the window before it can pick the
--     top n, so it range-scans this index over [now - window, now] and keeps a bounded
--     top-N heap. The cost is the number of recordings inside the window, which the
--     operator chose and which maxes out at the 366-day cap in curation/rule.go.
--
-- A rule with a rare `tag.equals` filter is better served by the existing GIN index on
-- tags (tags @> ARRAY[x]), and the planner will choose it from the statistics when it is;
-- the engine writes that predicate in the containment form for that reason. A tag.prefix
-- or a meta filter cannot use an index: they are applied to the rows the window already
-- bounds. Every evaluation also runs under a statement_timeout, so a pathological rule
-- fails with an error the staff API reports instead of holding a connection.
CREATE INDEX recording_created_idx ON recording (created_at DESC, recording_id);

-- +goose Down
DROP INDEX recording_created_idx;
DROP TABLE curation_snapshot;
