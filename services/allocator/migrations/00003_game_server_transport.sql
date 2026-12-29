-- otomo:compat backward
-- A game server's transport, and the target a transport names for itself (design/22).
--
-- transport names the module that serves a placement on this server. The default is
-- otomo-udp, so every row that existed before this column did keeps the transport it was
-- already served by, and a server that never sets the field keeps working unchanged.
--
-- The room_* columns are the photon module's target: the room server a client dials
-- directly, as a host and the master/game/name port triple, plus the room to admit the
-- client to when the deployment names one. They are NULL for otomo-udp, whose endpoint is
-- the Gameplay Proxy's configured public address and belongs to the deployment rather than
-- to any one server.
--
-- There is deliberately no CHECK on transport and none tying the room_* columns to it. The
-- set of transports is code (services/allocator/internal/transport), not schema: a third
-- transport has to be an addition to that package, not a migration, and a database
-- constraint would make every future module a schema change. Registration validates a
-- record before it is written, and the Allocator refuses a record whose transport it does
-- not serve, so an inconsistent row cannot come from the API.

-- +goose Up
ALTER TABLE game_server
    ADD COLUMN transport        text    NOT NULL DEFAULT 'otomo-udp',
    ADD COLUMN room_host        text,
    ADD COLUMN room_master_port integer,
    ADD COLUMN room_game_port   integer,
    ADD COLUMN room_name_port   integer,
    ADD COLUMN room             text;

-- +goose Down
ALTER TABLE game_server
    DROP COLUMN room,
    DROP COLUMN room_name_port,
    DROP COLUMN room_game_port,
    DROP COLUMN room_master_port,
    DROP COLUMN room_host,
    DROP COLUMN transport;
