-- otomo:compat backward
-- Recorded content: the index behind Patch's recording routes.
--
-- A recording is one opaque blob produced at runtime by a game server (a match replay,
-- a demo, a log bundle) plus the metadata that lets a client find it again: the id the
-- producer chose, a kind/format string, the byte size, the SHA-256 of the bytes and an
-- opaque JSON object the platform stores but never reads.
--
-- This schema is Patch's own. It deliberately lives in its own database rather than in
-- Config's: Config's database is the release-authoring store and Patch reaches it as the
-- read-only role patch_ro, so a recording, which Patch must insert and delete, cannot go
-- there without weakening the rule that a compromised Patch container cannot change a
-- release.
--
-- recording_id is text, not a uuid: the id is the producer's, not the platform's, and a
-- game's match id is not always a uuid. The CHECK pins it to a conservative alphabet so a
-- value from a client can be logged, put in a URL path and used in a header without an
-- escaping rule per caller.
--
-- sha256 is not unique. Two recordings of the same bytes (a retried upload under a new id,
-- or an empty-but-valid replay) may share a digest, and the bytes are stored once under
-- that digest; see internal/recording/blobs.go.
--
-- meta is jsonb rather than text so that an idempotent re-upload can compare it with = and
-- get a semantic answer ("{ \"a\": 1 }" and "{\"a\":1}" are the same object) instead of a
-- textual one. Nothing in the service ever queries inside it.

-- +goose Up
CREATE TABLE recording (
    recording_id text PRIMARY KEY CHECK (recording_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    kind         text NOT NULL CHECK (kind ~ '^[a-z0-9][a-z0-9_.-]{0,63}$'),
    byte_size    bigint NOT NULL CHECK (byte_size > 0),
    sha256       text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    meta         jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at   timestamptz NOT NULL DEFAULT now()
);

-- recording_player is the "which recordings was I in" index. A row per player per
-- recording, deleted with its recording, and the primary key is what makes adding the
-- same player twice a no-op instead of an error.
CREATE TABLE recording_player (
    recording_id text NOT NULL REFERENCES recording (recording_id) ON DELETE CASCADE,
    player_id    text NOT NULL CHECK (player_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    PRIMARY KEY (recording_id, player_id)
);

-- A player's list is the only query that does not start from an id, so it gets the index:
-- player_id first (the caller), recording_id second (the tie-break and the join).
CREATE INDEX recording_player_player_idx ON recording_player (player_id, recording_id);

-- +goose Down
DROP TABLE recording_player;
DROP TABLE recording;
