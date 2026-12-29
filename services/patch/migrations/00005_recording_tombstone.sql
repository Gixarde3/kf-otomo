-- otomo:compat backward
-- A tombstone for a player recording that staff deleted.
--
-- A player recording is named by its match id, so after staff delete one the host's client could
-- simply upload it again while the match is still inside the upload window. The tombstone keeps
-- the id refused. It is written by the staff delete only and is pruned after 30 days by the
-- retention sweep, which is far longer than any upload window (PATCH_PLAYER_UPLOAD_WINDOW,
-- 24 hours by default). It holds no player data: an id, a time and the staff account.
--
-- The existing recording_tags_count_check (at most 16 tags per row) also bounds the tags of a
-- player recording; a player upload carries at most 6 and staff approval may add more.

-- +goose Up
CREATE TABLE recording_tombstone (
    recording_id text        PRIMARY KEY,
    deleted_at   timestamptz NOT NULL DEFAULT now(),
    actor        text        NOT NULL
);

CREATE INDEX recording_tombstone_age_idx ON recording_tombstone (deleted_at);

-- +goose Down
DROP TABLE recording_tombstone;
