-- otomo:compat backward
-- otomo:compat-note additive: a nullable column and two new tables; the previous code never reads them
-- Rewards for peer-hosted matches, the developer's way (economy.trust `p2p_host`).
--
-- A p2p_host match has no game server to report it, so its players report it themselves through
-- POST /api/player/economy/match-reports: each player its own facts (a pickup), the host the
-- outcome. Who is believed, and what a fact or an outcome pays, is the developer's policy in
-- economy.trust; otomo stores what was said, checks it against the roster the matchmaker records
-- when the match ends, and pays through the same match-report path, limits and budgets a dedicated
-- server's report goes through.
--
--   * match_claim.host_player - the host the matchmaker placed (null for a dedicated match). Only
--     the host's outcome can pay.
--   * p2p_report - every report line as received, one row per (match, reporter, key): a repeat of
--     the same key is a replay and changes nothing.
--   * p2p_settlement - a match whose reports were turned into payouts, once, after its roster
--     exists and the developer's settle_after has passed. A report that arrives later is kept and
--     answered "late".

-- +goose Up
ALTER TABLE match_claim ADD COLUMN host_player uuid;

CREATE TABLE p2p_report (
    match_id    uuid NOT NULL,
    reporter    uuid NOT NULL,
    key         text NOT NULL CHECK (key <> '' AND length(key) <= 200),
    role        text NOT NULL CHECK (role IN ('host', 'peer')),
    kind        text NOT NULL CHECK (kind IN ('fact', 'outcome', 'peer_outcome')),
    body        jsonb NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (match_id, reporter, key)
);
CREATE INDEX p2p_report_received_idx ON p2p_report (received_at);

CREATE TABLE p2p_settlement (
    match_id   uuid PRIMARY KEY,
    settled_at timestamptz NOT NULL DEFAULT now(),
    result     jsonb NOT NULL
);

-- +goose Down
DROP TABLE p2p_settlement;
DROP TABLE p2p_report;
ALTER TABLE match_claim DROP COLUMN host_player;
