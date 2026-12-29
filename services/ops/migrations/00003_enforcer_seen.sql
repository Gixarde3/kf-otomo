-- otomo:compat backward
-- otomo:compat-note new table only; the previous release keeps its in-memory record and never reads or writes it
-- Which snapshot revision each enforcer last said it held, shared by every copy of ops.
--
-- An enforcer's poll names the revision it holds in If-None-Match, and the status route
-- reads that record to tell "saved, pending" from "applied". In memory, the record was
-- per copy: an enforcer polling through a balancer reaches each copy only some of the
-- time, so /status answered "applied" or "no enforcer seen" depending on which copy
-- served it (design/38-replica-audit.md, ops). Each copy now upserts what it sees here
-- and the status route reads the union.
--
-- One row per role and instance. A copy writes a row when the revision changes and
-- otherwise at most every few seconds (enforcers.WriteEvery), so the table takes a few
-- writes a minute per enforcer, not one per poll. A write never moves last_seen
-- backwards, so a copy flushing late cannot undo a newer poll another copy recorded.
-- Rows that stopped polling are deleted after enforcers.Retention.

-- +goose Up
CREATE TABLE ops_enforcer_seen (
    role text NOT NULL,
    instance text NOT NULL,
    held_revision bigint NOT NULL,
    last_seen timestamptz NOT NULL,
    PRIMARY KEY (role, instance));

-- The status read and the prune both select by age.
CREATE INDEX ops_enforcer_seen_last_seen ON ops_enforcer_seen (last_seen);

-- +goose Down
DROP TABLE ops_enforcer_seen;
