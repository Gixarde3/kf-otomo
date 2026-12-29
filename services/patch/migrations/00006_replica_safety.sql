-- otomo:compat backward
-- otomo:compat-note two defaulted columns and three new tables; the previous code never reads them, its snapshot insert takes the defaults (the oldest generation) and it runs as before
-- What several copies of Patch need to share so that running more than one is safe
-- (design/38-replica-audit.md, the patch section and risk 3).
--
-- curation_snapshot.rules_engine and rules_at record which rules wrote a snapshot: the rule
-- engine's version (curation.EngineVersion) and when the channel head the rules came from last
-- moved (channel_head.updated_at in Config's database, which moves forward on a publish and on
-- a rollback alike). During a rollout two copies can hold different rules, and a copy with the
-- older ones must not delete or rewrite a snapshot the newer ones wrote: the retention sweep
-- spares what the snapshots name, and a recording it deletes is gone. A row written before this
-- migration, or by the previous code, takes the defaults, which order before every real value.
--
-- curation_worker is one row per running copy of the curation worker, written on every pass:
-- which rules it holds and when it last checked in. A copy defers to a newer one only while
-- that one is live (seen within curation.WorkerTTL), so a newer copy that has gone away cannot
-- freeze the lists for ever. Rows not seen for a day are deleted by the worker.
--
-- recording_volume is a single row: the size of the recording volume as the last orphan walk
-- measured it, and when that walk ran. One copy walks the volume per period, under an advisory
-- lock; the others read the figure from here for the upload disk cap instead of walking too.
--
-- recording_copy is one row per running copy that has the recording volume mounted. Each copy
-- also writes a marker file named by its id under <root>/copies/; a copy that cannot see the
-- marker of a live copy is not sharing the volume with it, which is a deployment Patch does not
-- support (recordings stored by one copy would be a 404 on the other), and it says so in its
-- log.

-- +goose Up
ALTER TABLE curation_snapshot
    ADD COLUMN rules_engine int NOT NULL DEFAULT 0,
    ADD COLUMN rules_at timestamptz NOT NULL DEFAULT '-infinity';

CREATE TABLE curation_worker (
    worker_id    text PRIMARY KEY,
    rules_engine int NOT NULL,
    rules_at     timestamptz NOT NULL,
    seen_at      timestamptz NOT NULL
);

CREATE TABLE recording_volume (
    id         boolean PRIMARY KEY DEFAULT true CHECK (id),
    disk_bytes bigint NOT NULL CHECK (disk_bytes >= 0),
    walked_at  timestamptz NOT NULL
);

CREATE TABLE recording_copy (
    copy_id text PRIMARY KEY,
    seen_at timestamptz NOT NULL
);

-- +goose Down
DROP TABLE recording_copy;
DROP TABLE recording_volume;
DROP TABLE curation_worker;
ALTER TABLE curation_snapshot
    DROP COLUMN rules_at,
    DROP COLUMN rules_engine;
