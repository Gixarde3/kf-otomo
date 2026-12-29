-- otomo:compat backward
-- otomo:compat-note a new table and a new view only; the previous code never reads either, so pending schema proposals wait unseen until the release that has them is back
-- +goose Up
-- Schema proposals (design/02-config.md §5c, "Schema proposals"): a live_ops member edits a
-- namespace's schema and an admin approves it into the next schema_version.
--
-- They live beside config_proposal rather than in it: a schema proposal has no channel and
-- no base release, and the previous release scans both of those columns as NOT NULL, so a
-- row without them in config_proposal would break its proposals list after a rollback.
-- The id comes from config_proposal's sequence, so one id names one proposal of either
-- table and the /proposals routes stay a single surface.
--
-- `payload` is the exact body PATCH /namespaces/{ns}/schema takes (a change set against
-- base_schema_version), validated on submit by a dry run and applied on approve the same
-- way the PATCH applies it: the change set merges onto the schema as it is then, and a
-- change that collides with a save made since marks the proposal `stale`.
-- `diff_summary` holds the schema before and after the dry run, what the save warned
-- about, and the existing data the change would break, so the reviewer reads what the
-- proposer saw.
CREATE TABLE config_schema_proposal (
    id                     bigint PRIMARY KEY DEFAULT nextval('config_proposal_id_seq'),
    namespace              text NOT NULL REFERENCES config_namespace (name),
    payload                jsonb NOT NULL,
    base_schema_version    integer NOT NULL CHECK (base_schema_version > 0),
    diff_summary           jsonb NOT NULL,
    author_id              text NOT NULL,
    author_name            text NOT NULL,
    author_kind            text NOT NULL DEFAULT 'staff' CHECK (author_kind IN ('staff', 'service_account')),
    author_sa              text,
    status                 text NOT NULL DEFAULT 'pending'
                           CHECK (status IN ('pending', 'approved', 'rejected', 'withdrawn',
                                             'applied', 'failed', 'stale')),
    reviewer_id            text,
    reviewer_name          text,
    decision_reason        text,
    created_at             timestamptz NOT NULL DEFAULT now(),
    decided_at             timestamptz,
    applied_schema_version integer,
    error                  text
);

CREATE INDEX config_schema_proposal_status_id_idx ON config_schema_proposal (status, id DESC);
CREATE INDEX config_schema_proposal_namespace_id_idx ON config_schema_proposal (namespace, id DESC);

-- Every proposal of either kind, in one shape, for the list and the single read.
CREATE VIEW config_proposal_all AS
SELECT id, kind, channel, NULL::text AS namespace, payload, base_release_id,
       NULL::integer AS base_schema_version, diff_summary, author_id, author_name,
       author_kind, author_sa, status, reviewer_id, reviewer_name, decision_reason,
       created_at, decided_at, applied_release_id, NULL::integer AS applied_schema_version, error
  FROM config_proposal
UNION ALL
SELECT id, 'schema', NULL::text, namespace, payload, NULL::bigint,
       base_schema_version, diff_summary, author_id, author_name,
       author_kind, author_sa, status, reviewer_id, reviewer_name, decision_reason,
       created_at, decided_at, NULL::bigint, applied_schema_version, error
  FROM config_schema_proposal;

-- +goose Down
DROP VIEW config_proposal_all;
DROP TABLE config_schema_proposal;
