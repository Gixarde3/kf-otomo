-- otomo:compat backward
-- otomo:compat-note additive: three new tables the previous code never reads or writes
-- Hooks and replay (design/44 §3, §5, §6): the audit of every hook run, the kill switch, and the
-- recorded fact reports a draft rules release is replayed against.
--
-- hook_run is one row per run: which hook, at which point, for which player and idempotency key,
-- a SHA-256 of the request (the body itself is not kept: it names amounts and a player, and the
-- audit only needs to tell two requests apart), the studio's decision, what the economy applied,
-- the latency and any error. A row whose status is 'ok' is also the recorded decision a retry of
-- the same key reuses, and what a replay applies instead of calling the studio.
--
-- hook_switch is the kill switch: a hook named here with disabled = true is not called, without a
-- release. A row is kept when the hook is switched back on, so the last change says who and why.

-- fact_report keeps each accepted fact report's typed fields for a bounded time (the service prunes
-- rows older than its replay window), because progress rows keep only the totals and a replay of a
-- changed condition needs the report itself.

-- +goose Up
CREATE TABLE hook_run (
    id           uuid PRIMARY KEY,
    hook         text NOT NULL,
    point        text NOT NULL,
    player_id    uuid NOT NULL,
    idem_key     text NOT NULL,
    input_sha256 text NOT NULL,
    status       text NOT NULL,
    decision     text NOT NULL DEFAULT '',
    applied      text NOT NULL,
    reason       text NOT NULL DEFAULT '',
    modified     jsonb,
    error        text NOT NULL DEFAULT '',
    latency_ms   bigint NOT NULL,
    release      text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT hook_run_status_check CHECK (status IN ('ok', 'reused', 'error', 'timeout', 'disabled', 'no_secret')),
    CONSTRAINT hook_run_applied_check CHECK (applied IN ('allow', 'deny', 'modify'))
);
CREATE INDEX hook_run_decision ON hook_run (hook, point, player_id, idem_key, created_at DESC);
CREATE INDEX hook_run_recent ON hook_run (hook, created_at DESC);

CREATE TABLE hook_switch (
    hook       text PRIMARY KEY,
    disabled   boolean NOT NULL,
    reason     text NOT NULL,
    actor      text NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE fact_report (
    player_id   uuid NOT NULL,
    key         text NOT NULL CHECK (key <> ''),
    fact        text NOT NULL CHECK (fact <> ''),
    fields      jsonb NOT NULL,
    release     text NOT NULL DEFAULT '',
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (player_id, key)
);
CREATE INDEX fact_report_received ON fact_report (received_at);

-- +goose Down
DROP TABLE fact_report;
DROP TABLE hook_switch;
DROP TABLE hook_run;
