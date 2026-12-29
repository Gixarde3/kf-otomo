-- otomo:compat backward
-- The update gate an operator authors (02-ops-gates OG-9).
--
-- Two halves of one page, and this is the half nobody could type before. The cached
-- gate in ops_update_cache is a copy of what a channel's release says, written by the
-- reconciler (R57, OG-3). This table is the policy an operator states directly: for a
-- channel and a platform, the oldest client build that channel accepts, where to send
-- the player to update, what to tell them, and whether the gate refuses them or only
-- warns them.
--
-- One row per deployment, replaced whole, exactly like ops_maintenance and for the
-- same reasons: the audit row's before and after images are then complete statements
-- of the change, two operators saving at once are serialised into two revisions from
-- the shared sequence (R6), and a field the console leaves out cannot survive as a
-- stale value the operator never saw again.
--
-- `gates` is a jsonb array rather than a row per gate: the list is at most a few dozen
-- entries (channels x platforms), it is always read and written as one document, and
-- the API is the only thing that may write it. Channel and platform are validated in
-- Go, not by a CHECK here, because the platform list is a game's own and otomo is not
-- the place that decides what a platform is.

-- +goose Up
CREATE TABLE ops_update_gate (
    id smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    gates jsonb NOT NULL DEFAULT '[]',
    revision bigint NOT NULL,
    updated_by text NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now());

-- Seeded with the empty list, not with a gate: a deployment that has never been asked
-- to refuse anybody says so, and the revision comes from the sequence so the next
-- nextval cannot repeat it (decision G5).
INSERT INTO ops_update_gate (id, revision, updated_by)
VALUES (1, nextval('ops_snapshot_revision'), 'system');

-- +goose Down
DROP TABLE ops_update_gate;
