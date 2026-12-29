-- otomo:compat backward
-- otomo:compat-note a new table and nullable columns; the previous Allocator never reads them, and a proxy that registers against it gets 404 and keeps forwarding
-- The gameplay proxy fleet (design/39-proxy-fleet-and-event-fanout.md §3).
--
-- gameplay_proxy is the registry: each proxy that runs with PROXY_ID reports itself every
-- few seconds (its region, the public address and port players dial, how many sessions it
-- may carry and carries now, whether it relays peer-hosted rooms, whether it is draining).
-- A row whose reported_at is older than the heartbeat timeout is not offered to new
-- matches; nothing deletes it, so an operator can still see the last thing a dead proxy said.
--
-- allocation.proxy_id/proxy_address/proxy_port are the proxy the allocation was bound to
-- when it was reserved. The descriptor and every ticket minted for the allocation, the
-- first and every re-issue, name that proxy, and the proxy refuses a ticket naming another,
-- so a ticket is only ever valid at one proxy and that proxy's in-memory replay guard is
-- the whole replay guard. The address is copied rather than joined: the descriptor a
-- player was given must stay what it was even if the proxy re-registers elsewhere. NULL
-- is an allocation made without the registry (no proxy registered in its region), which
-- is described with ALLOCATOR_PUBLIC_ADDRESS exactly as before.

-- +goose Up
CREATE TABLE gameplay_proxy (
    proxy_id       text PRIMARY KEY CHECK (proxy_id ~ '^[a-z0-9][a-z0-9_.-]{0,62}$'),
    region         text NOT NULL CHECK (region ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
    public_address text NOT NULL CHECK (length(public_address) BETWEEN 1 AND 253),
    public_port    integer NOT NULL CHECK (public_port BETWEEN 1 AND 65535),
    max_sessions   integer NOT NULL CHECK (max_sessions >= 1),
    sessions       integer NOT NULL CHECK (sessions >= 0),
    relay          boolean NOT NULL DEFAULT false,
    draining       boolean NOT NULL DEFAULT false,
    started_at     timestamptz NOT NULL DEFAULT now(),
    reported_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX gameplay_proxy_region_idx ON gameplay_proxy (region, reported_at);

ALTER TABLE allocation ADD COLUMN proxy_id text;
ALTER TABLE allocation ADD COLUMN proxy_address text;
ALTER TABLE allocation ADD COLUMN proxy_port integer CHECK (proxy_port BETWEEN 1 AND 65535);

-- The pick counts each proxy's live allocations.
CREATE INDEX allocation_live_proxy_idx ON allocation (proxy_id)
    WHERE proxy_id IS NOT NULL AND status IN ('reserved', 'active');

-- +goose Down
DROP INDEX allocation_live_proxy_idx;
ALTER TABLE allocation DROP COLUMN proxy_port;
ALTER TABLE allocation DROP COLUMN proxy_address;
ALTER TABLE allocation DROP COLUMN proxy_id;
DROP TABLE gameplay_proxy;
