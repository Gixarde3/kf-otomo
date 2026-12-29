-- otomo:compat backward
-- otomo:compat-note new table only; the previous code ignores it, so pending proposals wait unseen until the release that has them is back
-- +goose Up
-- Change proposals: live_ops propose a release, a promotion or a rollback, an admin
-- approves it (design/02-config.md §5, "Proposals").
--
-- `payload` is the exact request body the matching direct route would take (a publish
-- body, a promote body or a rollback body), validated on submit and re-validated on
-- approve; the channel and, for a promote, the implied source channel come from the row.
-- `base_release_id` is the channel head the proposal was written against: approving a
-- proposal whose channel has moved on marks it `stale` instead of applying it.
-- `diff_summary` is a snapshot of the before and after manifests plus counts, so a
-- reviewer reads what the proposer saw even after the channel has moved.
--
-- Rows are never deleted; every transition also writes an audit_log entry in the same
-- transaction. The author and reviewer names are denormalised for the same reason
-- audit_log's are.
CREATE TABLE config_proposal (
    id                 bigserial PRIMARY KEY,
    kind               text NOT NULL CHECK (kind IN ('release', 'promote', 'rollback')),
    channel            text NOT NULL CHECK (channel IN ('dev', 'staging', 'live')),
    payload            jsonb NOT NULL,
    base_release_id    bigint NOT NULL REFERENCES release (release_id),
    diff_summary       jsonb NOT NULL,
    author_id          text NOT NULL,
    author_name        text NOT NULL,
    status             text NOT NULL DEFAULT 'pending'
                       CHECK (status IN ('pending', 'approved', 'rejected', 'withdrawn',
                                         'applied', 'failed', 'stale')),
    reviewer_id        text,
    reviewer_name      text,
    decision_reason    text,
    created_at         timestamptz NOT NULL DEFAULT now(),
    decided_at         timestamptz,
    applied_release_id bigint REFERENCES release (release_id),
    error              text
);

CREATE INDEX config_proposal_status_id_idx ON config_proposal (status, id DESC);
CREATE INDEX config_proposal_channel_id_idx ON config_proposal (channel, id DESC);

-- +goose Down
DROP TABLE config_proposal;
