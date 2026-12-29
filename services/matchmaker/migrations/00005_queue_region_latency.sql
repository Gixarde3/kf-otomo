-- otomo:compat backward
-- Region-aware matchmaking (design/43 §3). A queue entry records its party's worst-member latency to
-- each region, in milliseconds, as {"eu-west": 42, ...}, snapshotted when the party queues: formation
-- reads it to decide which regions the party may be matched in, widening as it waits.
--
-- Expand only: one nullable column. NULL is a party with no latency data, which plays in the
-- deployment's default region exactly as every party did before; the previous release never reads it.

-- +goose Up
ALTER TABLE queue_entry ADD COLUMN region_latency_ms jsonb;

-- +goose Down
ALTER TABLE queue_entry DROP COLUMN region_latency_ms;
