-- otomo:compat backward
-- EC-B2 (design/24-economy-and-session-behaviours.md §2.2) and the three tables the
-- decided semantics of T1–T4 need: match_claim, ledger_budget and nothing else.
--
-- What this schema promises, and how each promise is kept:
--
--   * A balance is never written directly. ledger_entry is append-only, enforced by a
--     trigger rather than by a privilege: economy_rw owns this schema, so a REVOKE is a
--     promise it could grant itself back. `UPDATE` or `DELETE` on an entry raises.
--   * ledger_balance is a cache of the entries, updated in the same transaction as the
--     append. Its row is the lock a grant or a spend takes, which is what serialises two
--     calls on one account, and its CHECK-side trigger is what makes "a player account is
--     never negative" a database fact rather than a code convention. A system account
--     (faucet, sink, escrow) *is* allowed to go negative: it is the other side of every
--     double-entry pair, so a faucet's balance is minus everything it has paid out.
--   * Money is integer minor units. Every amount column is bigint and there is no
--     numeric, real or float column anywhere in this schema.
--   * An idempotency key is unique per player, across every operation (design §2.2's
--     primary key), so a key reused for a different op is refused rather than mistaken
--     for a replay.
--   * A match reward is paid only against a platform-observed match (T1): match_claim is
--     the table the claim oracle reads, and economy is its only owner. Nothing in this
--     service writes it from a request; whatever creates matches inserts the row.
--   * A faucet's payout to one player inside a window is capped (T3). ledger_budget keeps
--     one row per granted class so the rolling-window sum is an index scan, and the
--     check runs inside the grant's transaction, after the balance row lock.

-- +goose Up
-- Ledger accounts. One row per (owner, currency): a player's wallet in a currency is an
-- account, and each system kind has one account per currency too. owner_kind is the
-- closed set design §2.2 names.
CREATE TABLE ledger_account (
    id          uuid PRIMARY KEY,
    owner_kind  text NOT NULL CHECK (owner_kind IN ('player','system:faucet','system:sink','system:escrow')),
    owner_id    uuid NOT NULL,
    currency    text NOT NULL CHECK (currency <> ''),
    created_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (owner_kind, owner_id, currency)
);

-- The append-only journal. txn_id groups the entries of one ledger call (a grant is two:
-- the payer's and the payee's), so a transaction can be read back as a unit.
CREATE TABLE ledger_entry (
    id          uuid PRIMARY KEY,
    txn_id      uuid NOT NULL,
    account_id  uuid NOT NULL REFERENCES ledger_account (id),
    delta       bigint NOT NULL CHECK (delta <> 0),
    reason      text NOT NULL CHECK (reason <> ''),
    ref         text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);
-- Reconciliation is a sum per account; this index is what keeps it from reading the
-- whole table.
CREATE INDEX ledger_entry_account_idx ON ledger_entry (account_id, created_at);
CREATE INDEX ledger_entry_txn_idx ON ledger_entry (txn_id);

-- Append-only, enforced where it cannot be bypassed by the application. A row that has
-- been written is never the same again, so there is no UPDATE path to keep correct.
--
-- StatementBegin/StatementEnd because the body carries semicolons: goose splits on them, and
-- without these markers it would hand Postgres half a function.
-- +goose StatementBegin
CREATE FUNCTION ledger_entry_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'ledger_entry is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_entry_no_update
    BEFORE UPDATE ON ledger_entry
    FOR EACH ROW EXECUTE FUNCTION ledger_entry_append_only();

CREATE TRIGGER ledger_entry_no_delete
    BEFORE DELETE ON ledger_entry
    FOR EACH ROW EXECUTE FUNCTION ledger_entry_append_only();

-- The same-transaction cache of the entries above. A player account may not go negative;
-- a system account may, because it is the counter-account of every pair.
CREATE TABLE ledger_balance (
    account_id  uuid PRIMARY KEY REFERENCES ledger_account (id),
    balance     bigint NOT NULL
);

-- +goose StatementBegin
CREATE FUNCTION ledger_balance_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    kind text;
BEGIN
    SELECT owner_kind INTO kind FROM ledger_account WHERE id = NEW.account_id;
    IF NEW.balance < 0 AND kind = 'player' THEN
        RAISE EXCEPTION 'ledger_balance: player account % would go negative (%)', NEW.account_id, NEW.balance;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_balance_non_negative
    BEFORE INSERT OR UPDATE ON ledger_balance
    FOR EACH ROW EXECUTE FUNCTION ledger_balance_guard();

-- One row per mutating call that carried a key. `result` is the body the original call
-- answered, so a replay returns that body rather than a recomputation (it is the balance
-- *then*, not the balance now). The primary key is the whole of the replay rule.
CREATE TABLE idempotency (
    player_id   uuid NOT NULL,
    key         text NOT NULL CHECK (key <> ''),
    op          text NOT NULL CHECK (op IN ('grant','loot','spend')),
    result      jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (player_id, key)
);

-- T1: the platform's own record of a match. The game server's word is not enough, and
-- neither is the allocator's at match end — this table is the thing that knows, and it is
-- written by whatever creates matches, never by a request to economy.
CREATE TABLE match_claim (
    match_id    uuid NOT NULL,
    player_id   uuid NOT NULL,
    ended_at    timestamptz NOT NULL,
    source      text NOT NULL CHECK (source <> ''),
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (match_id, player_id)
);

-- T3: what a faucet has paid one player, one row per grant, so the rolling window is
-- `granted_at > now() - window` over an index rather than a counter that a boundary can
-- reset. `faucet` is the configured reward class that paid (T2), which is the unit the
-- ceiling is expressed in.
CREATE TABLE ledger_budget (
    id          uuid PRIMARY KEY,
    player_id   uuid NOT NULL,
    currency    text NOT NULL,
    faucet      text NOT NULL CHECK (faucet <> ''),
    amount      bigint NOT NULL CHECK (amount > 0),
    granted_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ledger_budget_window_idx ON ledger_budget (player_id, faucet, currency, granted_at);

-- +goose Down
DROP TABLE ledger_budget;
DROP TABLE match_claim;
DROP TABLE idempotency;
DROP TRIGGER ledger_balance_non_negative ON ledger_balance;
DROP FUNCTION ledger_balance_guard();
DROP TABLE ledger_balance;
DROP TRIGGER ledger_entry_no_delete ON ledger_entry;
DROP TRIGGER ledger_entry_no_update ON ledger_entry;
DROP FUNCTION ledger_entry_append_only();
DROP TABLE ledger_entry;
DROP TABLE ledger_account;
