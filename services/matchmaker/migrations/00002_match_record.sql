-- otomo:compat backward
-- The match record and the claim it owes Economy (decision T1: a reward is paid only against a
-- match the platform observed).
--
-- Why not `match` from 00001? That table is a match the matchmaker *formed* from the queue:
-- its lane, its allocation, its transport and its region are NOT NULL because
-- formation knows them. This table is the match the Allocator *registered*: an id and a roster,
-- nothing else. Filling the formation columns with invented values would make the queue's match
-- indistinguishable from one the platform never placed, so the two facts get two tables.
--
-- ended_at is the fact a claim is due on, and claimed_at is what says the claim reached Economy.
-- The pair is the durable pending state the claim sweep works from: ended_at set and claimed_at
-- NULL means "owed and not yet recorded", which is a state a crash cannot lose, because it is a
-- row rather than a request in flight.

-- +goose Up
CREATE TABLE match_record (
    match_id uuid PRIMARY KEY,
    -- Where the registration came from ("allocator", or a replay job's name). Economy requires
    -- one on every claim for the same reason: an audit has to tell a live match from a rebuilt
    -- one.
    source text NOT NULL CHECK (source <> ''),
    registered_at timestamptz NOT NULL DEFAULT now(),
    ended_at timestamptz,
    claimed_at timestamptz,
    -- The sweep's own bookkeeping: how many times it has tried, when it may try again (NULL means
    -- now), and the last failure, kept for an operator rather than for control flow.
    claim_attempts integer NOT NULL DEFAULT 0 CHECK (claim_attempts >= 0),
    claim_retry_at timestamptz,
    claim_last_error text,
    -- A claim cannot be recorded for a match that has not ended.
    CHECK (claimed_at IS NULL OR ended_at IS NOT NULL)
);

-- The sweep reads this partial index every tick: ended, not claimed. It holds at most the matches
-- currently owed a claim, so it stays small however many matches the platform runs.
CREATE INDEX match_record_claim_due ON match_record (ended_at)
    WHERE ended_at IS NOT NULL AND claimed_at IS NULL;

-- The roster the claim is built from. One row per player per match, so a repeated registration
-- with the same players writes nothing and a repeated claim names the same players. No FK to any
-- player table: the matchmaker has no identity database (03 §3), and a player id is an opaque id
-- it was told.
CREATE TABLE match_record_player (
    match_id uuid NOT NULL REFERENCES match_record ON DELETE CASCADE,
    player_id uuid NOT NULL,
    PRIMARY KEY (match_id, player_id)
);

-- +goose Down
DROP TABLE match_record_player;
DROP TABLE match_record;
