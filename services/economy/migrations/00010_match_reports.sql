-- otomo:compat backward
-- otomo:compat-note additive: origin defaults to 'dedicated' for old writers, new tables, the idempotency op CHECK only widens; the previous code ignores match_report rows
-- Reward trust, phase R0 (design/32-reward-trust-model.md §5.1, §5.2): close what a dedicated game
-- server's key can pay today.
--
-- Three additions, all additive, so a deployment rolled back to the previous release keeps working:
--
--   * match_claim.origin - who hosted the match. R0 only pays 'dedicated'; 'p2p_host' exists so the
--     matchmaker can already record the tier, and the match-report route refuses it until design 31
--     and R3 have landed. DEFAULT 'dedicated' is what every existing row and every caller that does
--     not send the field means.
--
--   * match_report - the economy's record of one player's report for one match, one row per
--     (match, player). The idempotency row makes the report apply once; this row keeps what was asked
--     for, what was paid and which limits the report met, so an operator can answer "what did the
--     server say happened in that match" after the fact. request_hash is how a replay with a
--     different body is told from a retry.
--
--   * reward_budget - what a tier has paid one player of one unit inside a rolling window, the item
--     and count sibling of ledger_budget (which stays money-only). unit is 'item:<id>',
--     'currency:<id>' or 'matches'. Rows are inserted in the transaction that pays, under a
--     per-player advisory lock, and are never updated or deleted by the service.
--
-- The idempotency op set gains match_report, so a key reused across /loot and a match report is a
-- reuse refusal and a match cannot be paid by both for one player.

-- +goose Up
ALTER TABLE match_claim
    ADD COLUMN origin text NOT NULL DEFAULT 'dedicated' CHECK (origin IN ('dedicated', 'p2p_host'));

CREATE TABLE match_report (
    match_id     uuid NOT NULL,
    player_id    uuid NOT NULL,
    tier         text NOT NULL CHECK (tier <> ''),
    mode         text NOT NULL CHECK (mode IN ('observe', 'enforce')),
    request_hash text NOT NULL CHECK (request_hash <> ''),
    requested    jsonb NOT NULL,
    paid         jsonb NOT NULL,
    violations   text[] NOT NULL DEFAULT '{}',
    received_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (match_id, player_id)
);

CREATE TABLE reward_budget (
    id        uuid PRIMARY KEY,
    player_id uuid NOT NULL,
    tier      text NOT NULL CHECK (tier <> ''),
    unit      text NOT NULL CHECK (unit <> ''),
    amount    bigint NOT NULL CHECK (amount > 0),
    source    text NOT NULL CHECK (source <> ''),
    at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX reward_budget_window_idx ON reward_budget (player_id, unit, tier, at);

ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','gauge','consume','attrs','advance','fact','entitlement_claim','match_report'));

-- +goose Down
DROP TABLE reward_budget;
DROP TABLE match_report;
ALTER TABLE match_claim DROP COLUMN origin;
ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
-- NOT VALID for the reason the earlier rollbacks give: rows written under the newer set stay.
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','gauge','consume','attrs','advance','fact','entitlement_claim')) NOT VALID;
