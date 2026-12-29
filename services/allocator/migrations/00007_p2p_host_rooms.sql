-- otomo:compat backward
-- otomo:compat-note nullable column, widened CHECK, new tables, and a trigger that only touches p2p_host rows the previous release never writes
-- Peer-hosted rooms (design 31 §2, AL-2/AL-3/AL-4; docs/p2p-wire-contract.md).
--
-- A room is an allocation on a game_server row whose transport is p2p_host. The row exists
-- because allocation.server_id has a foreign key to game_server; it is inserted 'reserved'
-- in the reservation transaction and must NEVER become 'free', or a party launch (whose
-- server pick ignores transport) or a dedicated match could be handed a room. Every end
-- path in Go frees a server with "SET state = 'free'"; the trigger below turns that into
-- 'dead' for a room row, so those paths stay unchanged and a room is single-use by
-- construction rather than by every future query remembering to exclude it.
--
-- allocation.host_player_id is the player the Allocator picked to host. It is what the
-- tickets routes check before minting a host claim, what the proxy checks a host claim's
-- sub against, and, over 30 days, the host's reliability record (host_stats).
--
-- end_reason gains 'host_lost': the host left and did not come back inside the resume
-- window. It is passed through the outbox to Session and the Matchmaker unchanged.
--
-- relay_status is each relay's last heartbeat: how many rooms it can carry. The p2p_host
-- module refuses (503 no_capacity) when no relay has reported within the heartbeat timeout
-- or the live rooms already fill its max_rooms.
--
-- room_event is the append-only record of what the proxy saw in a room (host_ready,
-- joined, left with byte counts, host_lost, host_resumed): the groundwork design 32 §4.4
-- needs for presence. Nothing reads it for a decision yet.

-- +goose Up
ALTER TABLE allocation ADD COLUMN host_player_id uuid;

ALTER TABLE allocation DROP CONSTRAINT allocation_end_reason_check;
ALTER TABLE allocation ADD CONSTRAINT allocation_end_reason_check
    CHECK (end_reason IN ('ended', 'expired', 'server_dead', 'server_restarted', 'released', 'host_lost'));

-- host_stats reads a candidate's rooms of the last 30 days.
CREATE INDEX allocation_host_player_idx ON allocation (host_player_id, created_at)
    WHERE host_player_id IS NOT NULL;

-- +goose StatementBegin
CREATE FUNCTION game_server_room_never_free() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.transport = 'p2p_host' AND NEW.state = 'free' THEN
        NEW.state := 'dead';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER game_server_room_never_free
    BEFORE INSERT OR UPDATE OF state ON game_server
    FOR EACH ROW EXECUTE FUNCTION game_server_room_never_free();

CREATE TABLE relay_status (
    relay_id    text PRIMARY KEY CHECK (relay_id ~ '^[a-z0-9][a-z0-9_.-]{0,62}$'),
    max_rooms   integer NOT NULL CHECK (max_rooms >= 0),
    rooms_free  integer NOT NULL CHECK (rooms_free >= 0),
    reported_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE room_event (
    id            bigserial PRIMARY KEY,
    room_id       text NOT NULL,
    allocation_id uuid,
    type          text NOT NULL CHECK (type IN ('host_ready', 'joined', 'left', 'host_lost', 'host_resumed')),
    player_id     uuid,
    at            timestamptz NOT NULL,
    first_at      timestamptz,
    bytes_up      bigint CHECK (bytes_up >= 0),
    bytes_down    bigint CHECK (bytes_down >= 0),
    received_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX room_event_allocation_idx ON room_event (allocation_id, at);

-- +goose Down
DROP TABLE room_event;
DROP TABLE relay_status;
DROP TRIGGER game_server_room_never_free ON game_server;
DROP FUNCTION game_server_room_never_free();
DROP INDEX allocation_host_player_idx;
-- A rolled-back release cannot describe a room; end the live ones and leave their rows dead.
UPDATE allocation SET status = 'ended', end_reason = 'server_dead', ended_at = now(), callback_pending = true
    WHERE status IN ('reserved', 'active')
      AND server_id IN (SELECT server_id FROM game_server WHERE transport = 'p2p_host');
UPDATE game_server SET state = 'dead', allocation_id = NULL, players_connected = 0 WHERE transport = 'p2p_host';
UPDATE allocation SET end_reason = 'server_dead' WHERE end_reason = 'host_lost';
ALTER TABLE allocation DROP CONSTRAINT allocation_end_reason_check;
ALTER TABLE allocation ADD CONSTRAINT allocation_end_reason_check
    CHECK (end_reason IN ('ended', 'expired', 'server_dead', 'server_restarted', 'released'));
ALTER TABLE allocation DROP COLUMN host_player_id;
