-- otomo:compat breaking
-- otomo:compat-note match allocations have NULL party_id/player_ids, which pre-00005 code cannot scan
-- A match's hold on a server, next to a party's (design/19 §7 D-M4 and MA-2).
--
-- POST /internal/matches reserves one server for a whole match rather than for one
-- party: a match is several parties on one server, and reserving per party would let
-- two calls land on two servers and split one match between them. The row therefore
-- carries match_id instead of party_id, and exactly one of the two is set.
--
-- player_ids stays for a party allocation and is NULL for a match one. Session owns
-- membership (design/19 §3), and the matchmaker that forms a match knows its parties
-- and their sizes before it can name the players, so the reservation records the size
-- it took capacity for in player_count. Writing invented player ids to fill the array
-- would authorise a payout for players who were never in the match.
--
-- The cardinality ceiling rises from 8 to 64, the largest capacity a game server may
-- register (game_server.capacity CHECK), because a match can be several parties. The
-- party route's 8 is still enforced in Go by ValidateAllocationRequest.
--
-- end_reason gains 'released': a reservation can be handed back before anyone joins,
-- which is neither the game reporting its allocation over ('ended') nor the clock
-- running out ('expired').

-- +goose Up
ALTER TABLE allocation
    ALTER COLUMN party_id DROP NOT NULL,
    ALTER COLUMN player_ids DROP NOT NULL,
    ADD COLUMN match_id     uuid,
    ADD COLUMN player_count smallint;

ALTER TABLE allocation DROP CONSTRAINT allocation_player_ids_check;
ALTER TABLE allocation ADD CONSTRAINT allocation_player_ids_check
    CHECK (player_ids IS NULL OR cardinality(player_ids) BETWEEN 1 AND 64);

ALTER TABLE allocation DROP CONSTRAINT allocation_end_reason_check;
ALTER TABLE allocation ADD CONSTRAINT allocation_end_reason_check
    CHECK (end_reason IN ('ended', 'expired', 'server_dead', 'server_restarted', 'released'));

-- One origin per row, and the columns that origin requires. A party allocation keeps
-- its players; a match allocation keeps the size it reserved.
ALTER TABLE allocation ADD CONSTRAINT allocation_origin_check
    CHECK ((party_id IS NULL) <> (match_id IS NULL));
ALTER TABLE allocation ADD CONSTRAINT allocation_party_players_check
    CHECK (party_id IS NULL OR player_ids IS NOT NULL);
ALTER TABLE allocation ADD CONSTRAINT allocation_match_count_check
    CHECK (match_id IS NULL OR (player_count IS NOT NULL AND player_count BETWEEN 1 AND 64));

-- One live allocation per match: what makes POST /internal/matches idempotent, the
-- same way allocation_live_party does for POST /internal/allocations.
CREATE UNIQUE INDEX allocation_live_match ON allocation (match_id) WHERE status IN ('reserved', 'active');

-- +goose Down
DROP INDEX allocation_live_match;
-- A party allocation is the only shape the previous schema could hold, so nothing that
-- a rolled-back deployment could still serve is lost by dropping the match rows.
DELETE FROM allocation WHERE match_id IS NOT NULL;
ALTER TABLE allocation
    DROP CONSTRAINT allocation_match_count_check,
    DROP CONSTRAINT allocation_party_players_check,
    DROP CONSTRAINT allocation_origin_check,
    DROP COLUMN player_count,
    DROP COLUMN match_id;

ALTER TABLE allocation DROP CONSTRAINT allocation_end_reason_check;
ALTER TABLE allocation ADD CONSTRAINT allocation_end_reason_check
    CHECK (end_reason IN ('ended', 'expired', 'server_dead', 'server_restarted'));

ALTER TABLE allocation DROP CONSTRAINT allocation_player_ids_check;
ALTER TABLE allocation ADD CONSTRAINT allocation_player_ids_check
    CHECK (cardinality(player_ids) BETWEEN 1 AND 8);
ALTER TABLE allocation
    ALTER COLUMN player_ids SET NOT NULL,
    ALTER COLUMN party_id SET NOT NULL;
