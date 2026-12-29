-- otomo:compat backward
-- otomo:compat-note one nullable column; the previous release neither reads nor writes it, so its rows carry NULL and this release adopts them once a sweep sees their file
-- +goose Up
-- Which log volume holds an event's log file: the random id in the volume-id file at the root of
-- TELEMETRY_LOG_ROOT. Copies of the service that share a volume share the id. A copy evicts only the
-- logs of its own volume and marks a log removed only after it has seen the file gone, so a copy with a
-- volume of its own never erases another's logs (design/38-replica-audit.md, risk 4). NULL means the row
-- was written before this column existed (or has no log); the sweep of the volume that holds the file
-- fills it in.
ALTER TABLE crash_event ADD COLUMN log_volume text;

-- +goose Down
ALTER TABLE crash_event DROP COLUMN IF EXISTS log_volume;
