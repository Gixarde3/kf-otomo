-- otomo:compat backward
-- +goose Up
-- Player data rights (design/41-player-data-rights.md): a player's age and consent state,
-- and the export and erasure requests Session orchestrates across every service that holds
-- player data. All three tables are new, so an older Session ignores them.

-- One row per player who has an age state other than the default. No row reads as
-- age_state 'unknown' with no consent, which is what every player had before this table, so
-- adding it changes nobody's behaviour. There is no foreign key to player_profile: the state
-- may be set before the profile exists (a game asks its age question first), and erasure
-- deletes both.
CREATE TABLE player_age (
    player_id       uuid PRIMARY KEY,
    age_state       text NOT NULL CHECK (age_state IN ('unknown', 'minor', 'verified_adult')),
    set_by          text NOT NULL CHECK (set_by IN ('player', 'game_server', 'staff')),
    consent_granted boolean NOT NULL DEFAULT false,
    consent_by      text CHECK (consent_by IN ('guardian', 'platform', 'staff', 'game_server')),
    consent_at      timestamptz,
    updated_at      timestamptz NOT NULL DEFAULT now(),
    -- A consent that is granted says by whom and when; one that is not says neither.
    CHECK ((consent_granted AND consent_by IS NOT NULL AND consent_at IS NOT NULL)
        OR (NOT consent_granted AND consent_by IS NULL AND consent_at IS NULL))
);

-- One export or erasure of one player. The row is the durable record of the request: the
-- worker claims it with a lease (lease_until), so a request a crash interrupted is picked up
-- again once the lease runs out, and each service's outcome is kept in data_request_step.
--
-- not_before is the cool-down: a player's erasure waits there before anything is removed, and
-- the player can cancel it until then. origin says who asked; requested_by is the staff
-- account for a staff request and the player id for a player's own.
--
-- bundle is the finished export (one JSON document with one section per service), kept until
-- bundle_expires_at and then cleared by the retention sweep. It is NULL for an erasure.
CREATE TABLE data_request (
    id                uuid PRIMARY KEY,
    player_id         uuid NOT NULL,
    kind              text NOT NULL CHECK (kind IN ('export', 'erase')),
    origin            text NOT NULL CHECK (origin IN ('player', 'staff')),
    requested_by      text NOT NULL CHECK (requested_by <> ''),
    requested_by_name text NOT NULL DEFAULT '',
    reason            text NOT NULL DEFAULT '',
    state             text NOT NULL CHECK (state IN ('queued', 'running', 'done', 'failed', 'cancelled')),
    not_before        timestamptz NOT NULL,
    attempts          integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    lease_until       timestamptz,
    last_error        text NOT NULL DEFAULT '',
    bundle            jsonb,
    bundle_expires_at timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    finished_at       timestamptz
);

-- At most one open request of each kind per player: a second tap is answered with the first.
CREATE UNIQUE INDEX data_request_open_uq ON data_request (player_id, kind)
    WHERE state IN ('queued', 'running');
-- The worker's scan and the staff queue.
CREATE INDEX data_request_due_idx ON data_request (not_before) WHERE state IN ('queued', 'running');
CREATE INDEX data_request_created_idx ON data_request (created_at DESC, id);
CREATE INDEX data_request_player_idx ON data_request (player_id, created_at DESC);

-- What one service did for one request: the audit record. A step is done once and never
-- run again, so a resumed request repeats only the steps that had not finished; every
-- service's own operation is idempotent besides, so a step that finished on the far side but
-- not here is harmless to repeat.
CREATE TABLE data_request_step (
    request_id  uuid NOT NULL REFERENCES data_request (id) ON DELETE CASCADE,
    service     text NOT NULL CHECK (service ~ '^[a-z][a-z0-9_]{0,31}$'),
    position    smallint NOT NULL,
    state       text NOT NULL CHECK (state IN ('pending', 'done', 'skipped', 'failed')),
    attempts    integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    outcome     jsonb,
    last_error  text NOT NULL DEFAULT '',
    finished_at timestamptz,
    PRIMARY KEY (request_id, service)
);

-- +goose Down
DROP TABLE data_request_step;
DROP TABLE data_request;
DROP TABLE player_age;
