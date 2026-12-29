-- otomo:compat backward
-- Player-uploaded recordings and their moderation.
--
-- Until now a recording was produced only by a game server through the internal route. Matches
-- are peer-hosted now, so the host player's client is the only place a replay exists and the
-- host uploads it. That adds four things the index did not need before:
--
--   uploader, origin   who stored it and by which route. origin 'server' is the existing
--                      internal route (and what every existing row is); 'player' is the host
--                      upload. uploader is the player id for a player upload and NULL for a
--                      server one. Both are facts the platform sets, never client input.
--   release_id         the release the uploading client ran. Stored so a viewer can refuse a
--                      replay made by a build it cannot read; it is a claim by the client and
--                      is never used for authorisation.
--   visibility         who may read the bytes and see the row in a list. 'participants' (the
--                      default) keeps today's rule. 'public_pending' is the uploader asking for
--                      a wider audience and changes nothing for anyone but staff, who see it
--                      in the moderation queue. 'public' is set only by staff approval.
--   hidden, pinned     staff switches. hidden withdraws a row from every player route. pinned
--                      exempts it from the retention sweep.
--
-- Existing rows keep behaving exactly as before: origin 'server', visibility 'participants'.
-- The list routes still show a server recording to every player; the new rule is only that a
-- player-origin recording is listed to others once it is 'public' and not hidden.

-- +goose Up
ALTER TABLE recording
    ADD COLUMN origin      text    NOT NULL DEFAULT 'server'
        CHECK (origin IN ('server', 'player')),
    ADD COLUMN uploader    text
        CHECK (uploader IS NULL OR uploader ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    ADD COLUMN release_id  bigint  CHECK (release_id IS NULL OR release_id > 0),
    ADD COLUMN visibility  text    NOT NULL DEFAULT 'participants'
        CHECK (visibility IN ('participants', 'public_pending', 'public')),
    ADD COLUMN hidden      boolean NOT NULL DEFAULT false,
    ADD COLUMN pinned      boolean NOT NULL DEFAULT false,
    ADD COLUMN moderated_by text,
    ADD COLUMN moderated_at timestamptz;

-- A player upload always names its uploader; a server upload never does.
ALTER TABLE recording
    ADD CONSTRAINT recording_origin_uploader_check
    CHECK ((origin = 'player') = (uploader IS NOT NULL));

-- "Everything this player uploaded", for the erase hook and the daily quota's neighbours.
CREATE INDEX recording_uploader_idx ON recording (uploader, created_at DESC) WHERE uploader IS NOT NULL;

-- The moderation queue reads rows that are waiting for a decision. Partial, so it stays tiny.
CREATE INDEX recording_pending_idx ON recording (created_at DESC) WHERE visibility = 'public_pending';

-- Retention reads the oldest unpinned rows.
CREATE INDEX recording_retention_idx ON recording (created_at) WHERE NOT pinned;

-- One row per player per recording they reported. The primary key makes a repeat report an
-- idempotent no-op instead of a way to inflate the count.
--
-- reason is a closed code, not free text: a report is a signal for staff, and a free-text
-- field that other players can write into a staff screen is an injection surface for nothing.
-- note is the optional free text, short, stored as text and rendered as text.
CREATE TABLE recording_report (
    recording_id text        NOT NULL REFERENCES recording (recording_id) ON DELETE CASCADE,
    reporter     text        NOT NULL CHECK (reporter ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    reason       text        NOT NULL CHECK (reason IN ('cheating', 'abuse', 'inappropriate', 'spam', 'other')),
    note         text        NOT NULL DEFAULT '' CHECK (char_length(note) <= 280),
    created_at   timestamptz NOT NULL DEFAULT now(),
    resolved_at  timestamptz,
    resolved_by  text,
    PRIMARY KEY (recording_id, reporter)
);

CREATE INDEX recording_report_open_idx ON recording_report (recording_id) WHERE resolved_at IS NULL;
CREATE INDEX recording_report_reporter_idx ON recording_report (reporter, created_at DESC);

-- What a staff member did to a recording. No foreign key: the record of a deletion has to
-- outlive the row it is about.
CREATE TABLE recording_moderation_log (
    log_id       bigserial   PRIMARY KEY,
    recording_id text        NOT NULL,
    actor        text        NOT NULL,
    action       text        NOT NULL CHECK (action IN ('hide', 'unhide', 'approve', 'dismiss', 'delete', 'unpublish')),
    note         text        NOT NULL DEFAULT '' CHECK (char_length(note) <= 280),
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX recording_moderation_log_idx ON recording_moderation_log (recording_id, log_id DESC);

-- Per-player daily upload accounting. The day is UTC. The counters are what the quota check
-- reserves against before any byte is read, and what a failed upload gives back.
CREATE TABLE recording_upload_quota (
    player_id text   NOT NULL,
    day       date   NOT NULL,
    uploads   int    NOT NULL DEFAULT 0 CHECK (uploads >= 0),
    bytes     bigint NOT NULL DEFAULT 0 CHECK (bytes >= 0),
    PRIMARY KEY (player_id, day)
);

-- +goose Down
DROP TABLE recording_upload_quota;
DROP TABLE recording_moderation_log;
DROP TABLE recording_report;
DROP INDEX recording_retention_idx;
DROP INDEX recording_pending_idx;
DROP INDEX recording_uploader_idx;
ALTER TABLE recording DROP CONSTRAINT recording_origin_uploader_check;
ALTER TABLE recording
    DROP COLUMN moderated_at,
    DROP COLUMN moderated_by,
    DROP COLUMN pinned,
    DROP COLUMN hidden,
    DROP COLUMN visibility,
    DROP COLUMN release_id,
    DROP COLUMN uploader,
    DROP COLUMN origin;
