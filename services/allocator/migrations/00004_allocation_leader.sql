-- otomo:compat backward
-- The allocation remembers who leads the party it was made for.
--
-- Session sends the party leader's id when it asks for a server. The game server reads it
-- back in its heartbeat and makes that player the lobby host, so the player who picks the
-- mission is also the player who can start it. A party cannot change leader once it is
-- launching, so the leader at launch is the leader for the whole match.
--
-- Nullable: allocations made before this column, and callers that do not send a leader,
-- have none, and a game server then falls back to its own first-joiner rule. When set it
-- is always one of player_ids (checked on the way in).

-- +goose Up
ALTER TABLE allocation ADD COLUMN leader_id uuid;

-- +goose Down
ALTER TABLE allocation DROP COLUMN leader_id;
