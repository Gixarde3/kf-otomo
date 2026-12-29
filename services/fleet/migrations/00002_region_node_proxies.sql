-- otomo:compat backward
-- +goose Up
-- Each node's heartbeat also lists the Gameplay Proxies registered with its region's Allocator
-- (design/43 §5): id, public address and port, load and health. The control plane serves them as the
-- region's latency-probe targets and shows them in the fleet view. Addresses and counts only: no player
-- data. Expand only: one column with a default, which the previous release never reads.
ALTER TABLE region_node ADD COLUMN proxies jsonb NOT NULL DEFAULT '[]'::jsonb;

-- +goose Down
ALTER TABLE region_node DROP COLUMN proxies;
