-- otomo:compat backward
-- +goose Up
-- The telemetry service's whole schema (design/36). Nothing here names a player: client_session and
-- crash_event carry player_hmac, an HMAC-SHA256 of the player id under a key only the operator holds.
-- No column stores an IP address, and none can: nothing in the service reads one.

-- One row per distinct hardware profile, deduplicated by a hash of its fields.
CREATE TABLE device_profile (
    hash        text PRIMARY KEY CHECK (hash ~ '^[0-9a-f]{64}$'),
    os          text NOT NULL,
    cpu         text NOT NULL,
    gpu         text NOT NULL,
    gpu_vendor  text NOT NULL,
    vram_mb     integer NOT NULL,
    ram_mb      integer NOT NULL,
    resolution  text NOT NULL,
    first_seen  timestamptz NOT NULL,
    last_seen   timestamptz NOT NULL
);
CREATE INDEX device_profile_last_seen ON device_profile (last_seen);

-- One row per run of a client. Monthly range partitions on started_at, so retention is DROP TABLE of
-- a whole month rather than a DELETE that leaves bloat. The partitions are created by the sweep job
-- (and on demand by ingest); the three below are the ones a fresh database needs to take its first
-- request.
CREATE TABLE client_session (
    session_id      uuid NOT NULL,
    player_hmac     text NOT NULL,
    started_at      timestamptz NOT NULL,
    ended_at        timestamptz,
    client_version  text NOT NULL,
    release_id      text NOT NULL DEFAULT '',
    os              text NOT NULL,
    gpu_vendor      text NOT NULL,
    device_hash     text NOT NULL,
    locale          text NOT NULL DEFAULT '',
    length_s        integer,
    hitch_count     integer,
    frame_p50_ms    real,
    frame_p95_ms    real,
    frame_p99_ms    real,
    boot_ms         integer,
    patch_ms        integer,
    match_ms        integer,
    rtt_p50_ms      real,
    rtt_p95_ms      real,
    loss_pct        real
) PARTITION BY RANGE (started_at);
CREATE INDEX client_session_sid ON client_session (session_id, started_at);
CREATE INDEX client_session_player ON client_session (player_hmac, started_at);

-- +goose StatementBegin
DO $$
DECLARE
    m date := date_trunc('month', now() AT TIME ZONE 'UTC')::date;
    i integer;
BEGIN
    FOR i IN 0..2 LOOP
        EXECUTE format(
            'CREATE TABLE IF NOT EXISTS %I PARTITION OF client_session FOR VALUES FROM (%L) TO (%L)',
            'client_session_y' || to_char(m, 'YYYY') || 'm' || to_char(m, 'MM'),
            m::timestamp AT TIME ZONE 'UTC',
            (m + interval '1 month')::timestamp AT TIME ZONE 'UTC');
        m := (m + interval '1 month')::date;
    END LOOP;
END
$$;
-- +goose StatementEnd

-- The daily rollup, by client version x OS bucket x GPU vendor. Sums and counts, never averages: an
-- average is sum / n, and a percentile cannot be summed, so the rollup keeps the mean of each
-- session's percentile (frame_p95_sum / frame_n) and the guide says so.
CREATE TABLE session_daily (
    day              date NOT NULL,
    client_version   text NOT NULL,
    os               text NOT NULL,
    gpu_vendor       text NOT NULL,
    sessions         bigint NOT NULL DEFAULT 0,
    sessions_ended   bigint NOT NULL DEFAULT 0,
    length_s_sum     bigint NOT NULL DEFAULT 0,
    hitch_sum        bigint NOT NULL DEFAULT 0,
    frame_n          bigint NOT NULL DEFAULT 0,
    frame_p50_sum    double precision NOT NULL DEFAULT 0,
    frame_p95_sum    double precision NOT NULL DEFAULT 0,
    frame_p99_sum    double precision NOT NULL DEFAULT 0,
    boot_n           bigint NOT NULL DEFAULT 0,
    boot_ms_sum      bigint NOT NULL DEFAULT 0,
    patch_n          bigint NOT NULL DEFAULT 0,
    patch_ms_sum     bigint NOT NULL DEFAULT 0,
    match_n          bigint NOT NULL DEFAULT 0,
    match_ms_sum     bigint NOT NULL DEFAULT 0,
    rtt_n            bigint NOT NULL DEFAULT 0,
    rtt_p50_sum      double precision NOT NULL DEFAULT 0,
    rtt_p95_sum      double precision NOT NULL DEFAULT 0,
    loss_n           bigint NOT NULL DEFAULT 0,
    loss_pct_sum     double precision NOT NULL DEFAULT 0,
    crashes          bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (day, client_version, os, gpu_vendor)
);

-- Gameplay events, counted per day. The names and props are the operator's allow-list, so the number
-- of distinct rows is bounded by the schema file, not by what a client sends.
CREATE TABLE analytics_event_daily (
    day    date NOT NULL,
    name   text NOT NULL,
    count  bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (day, name)
);
CREATE TABLE analytics_event_prop_daily (
    day    date NOT NULL,
    name   text NOT NULL,
    prop   text NOT NULL,
    value  text NOT NULL,
    count  bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (day, name, prop, value)
);
CREATE TABLE analytics_event_metric_daily (
    day    date NOT NULL,
    name   text NOT NULL,
    prop   text NOT NULL,
    n      bigint NOT NULL DEFAULT 0,
    sum    double precision NOT NULL DEFAULT 0,
    min    double precision NOT NULL,
    max    double precision NOT NULL,
    PRIMARY KEY (day, name, prop)
);

-- Crash groups. The fingerprint is SHA-256 hex; see internal/fingerprint.
CREATE TABLE crash_group (
    id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    fingerprint           text NOT NULL UNIQUE CHECK (fingerprint ~ '^[0-9a-f]{64}$'),
    kind                  text NOT NULL CHECK (kind IN ('exception', 'crash', 'error')),
    type                  text NOT NULL,
    title                 text NOT NULL,
    frames                text[] NOT NULL DEFAULT '{}',
    first_seen            timestamptz NOT NULL,
    last_seen             timestamptz NOT NULL,
    count                 bigint NOT NULL DEFAULT 1,
    first_version         text NOT NULL,
    last_version          text NOT NULL,
    status                text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'resolved', 'ignored')),
    regressed             boolean NOT NULL DEFAULT false,
    regression_count      integer NOT NULL DEFAULT 0,
    resolved_in_version   text,
    resolved_inclusive    boolean NOT NULL DEFAULT false,
    resolved_at           timestamptz,
    resolved_by           text,
    updated_at            timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX crash_group_status_last_seen ON crash_group (status, last_seen DESC);
CREATE INDEX crash_group_count ON crash_group (count DESC);
CREATE INDEX crash_group_last_seen ON crash_group (last_seen);

-- At most 50 per group (the newest), trimmed by ingest in the same transaction. The scrubbed report
-- is jsonb for the staff API; report_bytes carries the 20 KiB cap as a constraint.
CREATE TABLE crash_event (
    id              uuid PRIMARY KEY,
    group_id        uuid NOT NULL REFERENCES crash_group (id) ON DELETE CASCADE,
    received_at     timestamptz NOT NULL DEFAULT now(),
    kind            text NOT NULL,
    client_version  text NOT NULL,
    release_id      text NOT NULL DEFAULT '',
    os              text NOT NULL DEFAULT '',
    gpu             text NOT NULL DEFAULT '',
    player_hmac     text NOT NULL,
    report          jsonb NOT NULL,
    report_bytes    integer NOT NULL CHECK (report_bytes <= 20480),
    log_stored      boolean NOT NULL DEFAULT false,
    log_bytes       integer NOT NULL DEFAULT 0,
    log_sha256      text NOT NULL DEFAULT ''
);
CREATE INDEX crash_event_group ON crash_event (group_id, received_at DESC);
CREATE INDEX crash_event_received ON crash_event (received_at);

-- Breakdowns, kept as counters so they stay true after old events are trimmed. At most 50 distinct
-- values per group and dimension; the rest are counted as 'other'.
CREATE TABLE crash_group_dim (
    group_id  uuid NOT NULL REFERENCES crash_group (id) ON DELETE CASCADE,
    dim       text NOT NULL CHECK (dim IN ('os', 'gpu', 'version')),
    value     text NOT NULL,
    count     bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (group_id, dim, value)
);
CREATE TABLE crash_group_daily (
    group_id  uuid NOT NULL REFERENCES crash_group (id) ON DELETE CASCADE,
    day       date NOT NULL,
    count     bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (group_id, day)
);
CREATE INDEX crash_group_daily_day ON crash_group_daily (day);

-- Who triaged what. A row that says "someone did this" is not an audit trail.
CREATE TABLE crash_audit (
    id        bigserial PRIMARY KEY,
    group_id  uuid NOT NULL REFERENCES crash_group (id) ON DELETE CASCADE,
    at        timestamptz NOT NULL DEFAULT now(),
    actor     text NOT NULL,
    action    text NOT NULL,
    detail    text NOT NULL DEFAULT ''
);
CREATE INDEX crash_audit_group ON crash_audit (group_id, at DESC);

-- +goose Down
DROP TABLE IF EXISTS crash_audit;
DROP TABLE IF EXISTS crash_group_daily;
DROP TABLE IF EXISTS crash_group_dim;
DROP TABLE IF EXISTS crash_event;
DROP TABLE IF EXISTS crash_group;
DROP TABLE IF EXISTS analytics_event_metric_daily;
DROP TABLE IF EXISTS analytics_event_prop_daily;
DROP TABLE IF EXISTS analytics_event_daily;
DROP TABLE IF EXISTS session_daily;
DROP TABLE IF EXISTS client_session;
DROP TABLE IF EXISTS device_profile;
