-- otomo:compat backward
-- A kind's mint_limit counts every row created for one player and one kind inside a rolling window,
-- claimed ones included. The existing indexes are both partial on unclaimed rows (they serve the
-- open-rows cap), so without this one the count would read every row the player has ever had.
--
-- A plain CREATE INDEX: the table is small relative to the ledger, and it is written only by a
-- mint, so the brief write lock is not a stall a deployment would notice.

-- +goose Up
CREATE INDEX entitlement_kind_created_idx ON entitlement (player_id, kind, created_at DESC);

-- +goose Down
DROP INDEX entitlement_kind_created_idx;
