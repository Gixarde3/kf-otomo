-- otomo:compat backward
-- +goose Up
-- Experiments (design/37 §10, §11): when a player saw a variant, and the daily per-variant
-- aggregates of the fixed metrics that the results are computed from. New tables only.
--
-- An exposure is recorded by the game when the player actually sees what a variant changes,
-- not when Session computes the assignment: a player assigned to a shop test who never opens the
-- shop was not exposed to it. One row per player, experiment and UTC day, so a client that
-- reports the same screen a hundred times writes one row; the first row's time is the player's
-- enrollment, from which every metric is measured.
CREATE TABLE experiment_exposure (
    experiment    text NOT NULL CHECK (experiment <> ''),
    player_id     uuid NOT NULL,
    day           date NOT NULL,
    variant       text NOT NULL CHECK (variant <> ''),
    release_id    bigint NOT NULL DEFAULT 0,
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (experiment, player_id, day)
);

-- The metrics job reads an experiment's players by their first exposure; the primary key
-- already orders by (experiment, player_id), which is the grouping it needs. Serving reads one
-- player's enrollments (a conditional experiment keeps an enrolled player in their variant), and
-- export and erasure read and delete one player's rows: both by player.
CREATE INDEX experiment_exposure_player_idx ON experiment_exposure (player_id, experiment, first_seen_at);

-- One row per experiment, variant, metric and day: the state of that metric for that variant as
-- the job computed it that day, over every player whose measurement window had closed. n is the
-- players counted; sum and sum_sq are the sum of their values and of their squares (for a
-- proportion metric a value is 0 or 1, so sum is the successes). A day's row is replaced when the
-- job runs again that day, and earlier days are kept: they are the looks the sequential test
-- replays.
CREATE TABLE experiment_metric_daily (
    experiment  text NOT NULL CHECK (experiment <> ''),
    variant     text NOT NULL CHECK (variant <> ''),
    metric      text NOT NULL CHECK (metric <> ''),
    day         date NOT NULL,
    n           bigint NOT NULL CHECK (n >= 0),
    sum         double precision NOT NULL DEFAULT 0,
    sum_sq      double precision NOT NULL DEFAULT 0,
    computed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (experiment, metric, day, variant)
);

-- How many players each variant had enrolled by the end of each computed day, for the
-- sample-ratio check and the sample size reached.
CREATE TABLE experiment_enrollment_daily (
    experiment  text NOT NULL CHECK (experiment <> ''),
    variant     text NOT NULL CHECK (variant <> ''),
    day         date NOT NULL,
    enrolled    bigint NOT NULL CHECK (enrolled >= 0),
    computed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (experiment, day, variant)
);

-- +goose Down
DROP TABLE experiment_enrollment_daily;
DROP TABLE experiment_metric_daily;
DROP TABLE experiment_exposure;
