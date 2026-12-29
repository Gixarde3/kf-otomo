-- otomo:compat backward
-- The matchmaker service (design/19 MM-1, MM-2): the matchmaker's
-- schema, as §6.1 gives it.
--
-- Postgres is the truth for the queue and Valkey is only its ordering index (§6.3), so
-- everything the index is rebuilt from lives here: the lane (pool_id, settings_key) and
-- enqueued_at of every queued entry.
--
-- One live entry per party (R2) is the partial unique index queue_entry_live_party, not a
-- check a handler remembers. A queue entry holds no player identity (§3): "a player is in
-- at most one queue row" follows from that index together with Session's party_member,
-- whose primary key is player_id, so a player belongs to one party at a time.
--
-- match, match_group and match_player are written by formation and placement; this
-- migration creates them anyway so the schema is one unit.

-- +goose Up
CREATE TABLE queue_entry (
    entry_id uuid PRIMARY KEY,
    ticket_id text NOT NULL UNIQUE,
    party_id uuid NOT NULL, pool_id text NOT NULL,
    settings_key text NOT NULL,
    party_size smallint NOT NULL CHECK (party_size BETWEEN 1 AND 64),
    status text NOT NULL
        CHECK (status IN ('queued','claimed','matched','cancelled','failed','ended')),
    enqueued_at timestamptz NOT NULL DEFAULT now(),
    claim_match_id uuid, claim_expires_at timestamptz, match_id uuid,
    retry_after timestamptz NOT NULL DEFAULT now(),
    ended_at timestamptz, end_reason text,
    CHECK ((status = 'claimed') = (claim_expires_at IS NOT NULL))
);
CREATE UNIQUE INDEX queue_entry_live_party ON queue_entry (party_id)
    WHERE status IN ('queued','claimed','matched');
CREATE INDEX queue_entry_fifo ON queue_entry (pool_id, settings_key, enqueued_at, entry_id)
    WHERE status = 'queued';
CREATE INDEX queue_entry_claim_expiry ON queue_entry (claim_expires_at) WHERE status = 'claimed';
CREATE INDEX queue_entry_match_idx ON queue_entry (match_id) WHERE match_id IS NOT NULL;

CREATE TABLE match (
    match_id uuid PRIMARY KEY,
    pool_id text NOT NULL, settings_key text NOT NULL,
    status text NOT NULL CHECK (status IN ('reserving','active','ended','abandoned')),
    player_count smallint NOT NULL CHECK (player_count BETWEEN 1 AND 64), allocation_id uuid,
    transport text NOT NULL, region text NOT NULL,
    endpoint_address text, endpoint_port integer CHECK (endpoint_port BETWEEN 1 AND 65535),
    failure_reason text,
    created_at timestamptz NOT NULL DEFAULT now(),
    reserved_at timestamptz, ended_at timestamptz,
    CHECK (status <> 'active'    OR allocation_id  IS NOT NULL),
    CHECK (status <> 'abandoned' OR failure_reason IS NOT NULL)
);
CREATE INDEX match_reserving_idx ON match (created_at) WHERE status = 'reserving';
CREATE INDEX match_active_idx    ON match (created_at) WHERE status = 'active';

CREATE TABLE match_group (
    match_id uuid NOT NULL REFERENCES match ON DELETE CASCADE, party_id uuid NOT NULL,
    queue_entry_id uuid NOT NULL REFERENCES queue_entry (entry_id), party_size smallint NOT NULL,
    PRIMARY KEY (match_id, party_id)
);

-- A snapshot for repair; Session owns membership.
CREATE TABLE match_player (
    match_id uuid NOT NULL REFERENCES match ON DELETE CASCADE,
    party_id uuid NOT NULL, player_id uuid NOT NULL, PRIMARY KEY (match_id, player_id)
);

-- +goose Down
DROP TABLE match_player;
DROP TABLE match_group;
DROP TABLE match;
DROP TABLE queue_entry;
