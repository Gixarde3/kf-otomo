-- otomo:compat breaking
-- otomo:compat-note old code activates a match without a descriptor, violating match_active_descriptor
-- Where a placed match is played, as the Allocator described it (design/22 §2.2).
--
-- `match` already carries transport and region, and endpoint_address/endpoint_port. Those columns
-- can describe one shape — an otomo-udp endpoint, a host and a UDP port — and the descriptor a
-- room server produces is not that shape: it is a host and a port triple (master, game, name) plus
-- `proxied`, and a transport added later may carry fields neither shape has. Five columns that
-- mirror one wire object would have to grow with every transport, and would still not be the
-- object a client is handed.
--
-- So the descriptor is stored as jsonb, verbatim: exactly the object the Allocator answered with
-- and exactly what a player-facing API passes on. The transport and region columns
-- stay authoritative for queries; they are copied from the descriptor, not derived from it.
--
-- An active match must have one, for the same reason it must have an allocation_id: "active" means
-- there is a server, and a descriptor is how a client reaches it. A reserving match has neither.

-- +goose Up
ALTER TABLE match ADD COLUMN descriptor jsonb;
ALTER TABLE match ADD CONSTRAINT match_active_descriptor
    CHECK (status <> 'active' OR descriptor IS NOT NULL);

-- +goose Down
ALTER TABLE match DROP CONSTRAINT match_active_descriptor;
ALTER TABLE match DROP COLUMN descriptor;
