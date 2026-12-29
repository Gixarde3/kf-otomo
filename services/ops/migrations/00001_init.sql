-- otomo:compat backward
-- OG-1, OG-4: the ops service's schema, as design/25-ops-gates.md
-- with one amendment (decision G5).
--
-- G5: §16 seeds the maintenance row with a literal revision 1 from a sequence that also
-- starts at 1, so the first nextval would hand out 1 again and two different policies
-- would share a revision (R6). The seed takes its revision from the sequence instead,
-- which is why the sequence is created first. ops_update_cache also carries a revision,
-- set from the same sequence on every write, so the snapshot's top-level revision can be
-- greatest(maintenance.revision, max(ops_update_cache.revision)).
--
-- One maintenance row per deployment (R56), enforced by the primary key. Only the
-- reconciler writes ops_update_cache (R57), and only a maintenance write
-- writes ops_audit (R25). Neither existed when this migration was written.

-- +goose Up
CREATE SEQUENCE ops_snapshot_revision AS bigint START 1;

CREATE TABLE ops_maintenance (
    id smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    mode text NOT NULL CHECK (mode IN ('off','warning','hard')),
    block_login boolean NOT NULL DEFAULT false,
    starts_at timestamptz, ends_at timestamptz,
    warn_lead_seconds integer NOT NULL DEFAULT 0 CHECK (warn_lead_seconds BETWEEN 0 AND 3600),
    exempt_classes text[] NOT NULL DEFAULT '{}',
    notice_id text, title jsonb NOT NULL DEFAULT '{}', message jsonb NOT NULL DEFAULT '{}',
    revision bigint NOT NULL, updated_by text NOT NULL, updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK ((starts_at IS NULL) = (ends_at IS NULL)), CHECK (ends_at IS NULL OR ends_at > starts_at));

CREATE TABLE ops_update_cache (
    channel text PRIMARY KEY CHECK (channel IN ('dev','staging','live')),
    release_id bigint NOT NULL, manifest_etag text NOT NULL, min_client_version text NOT NULL,
    client_update jsonb, synced_at timestamptz NOT NULL,
    source text NOT NULL CHECK (source IN ('notify','poll','manual')),
    revision bigint NOT NULL);

CREATE TABLE ops_audit (
    id bigserial PRIMARY KEY, at timestamptz NOT NULL DEFAULT now(),
    actor_id text NOT NULL, actor_name text NOT NULL, action text NOT NULL,
    reason text NOT NULL, before jsonb NOT NULL DEFAULT '{}', after jsonb NOT NULL DEFAULT '{}');
CREATE INDEX ops_audit_at_idx ON ops_audit (at DESC);

INSERT INTO ops_maintenance (id, mode, revision, updated_by)
VALUES (1, 'off', nextval('ops_snapshot_revision'), 'system');

-- +goose Down
DROP TABLE ops_audit;
DROP TABLE ops_update_cache;
DROP TABLE ops_maintenance;
DROP SEQUENCE ops_snapshot_revision;
