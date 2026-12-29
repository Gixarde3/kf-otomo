-- otomo:compat backward
-- EC-B3 (inventory) and EC-B5/B6/B7 (shop, gacha, tasks): the tables the item journal, the
-- per-player limits, the roll record, the pity counter and the progress counters live in.
--
-- What this migration promises, and how each promise is kept:
--
--   * Items move through a journal too. inventory_event is append-only (trigger, not a
--     privilege, for the same reason ledger_entry is), and inventory_item is the state it
--     explains. An operator can answer "what did this match grant, and what did this purchase
--     consume" without reconstructing it from the live rows.
--   * A possession is one row with qty 1; a count is one row whose qty moves. The unique key
--     (player_id, item_id, unique_ref) is what makes a second grant of a possession an
--     observable duplicate rather than a second row.
--   * A per-player purchase limit is a count over the purchase rows inside a window, not a
--     counter that a boundary can reset — the same reasoning as T3's ceilings.
--   * A roll records the config release it was made under, so "what were the odds when this
--     happened" is answerable after the pool has been republished.
--   * Pity is one row per (player, pool): a number that only ever moves by one, updated in the
--     same transaction as the roll that moved it.

-- +goose Up
CREATE TABLE inventory_item (
    id          uuid PRIMARY KEY,
    player_id   uuid NOT NULL,
    item_id     text NOT NULL CHECK (item_id <> ''),
    qty         bigint NOT NULL CHECK (qty > 0),
    -- '' for every possession and every stackable count; a non-empty ref would name one
    -- distinct instance (a serial number, a rolled-attrs copy), which is the shape a game with
    -- per-instance item data needs and this schema already allows.
    unique_ref  text NOT NULL DEFAULT '',
    source      text NOT NULL CHECK (source <> ''),
    ref         text NOT NULL DEFAULT '',
    acquired_at timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (player_id, item_id, unique_ref)
);
CREATE INDEX inventory_item_player_idx ON inventory_item (player_id, item_id);

-- The item journal. Append-only for the same reason the money journal is: a row that has been
-- written is never the same again, so there is no UPDATE path to keep correct.
CREATE TABLE inventory_event (
    id          uuid PRIMARY KEY,
    player_id   uuid NOT NULL,
    item_id     text NOT NULL CHECK (item_id <> ''),
    delta       bigint NOT NULL CHECK (delta <> 0),
    reason      text NOT NULL CHECK (reason <> ''),
    ref         text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX inventory_event_player_idx ON inventory_event (player_id, created_at);

-- +goose StatementBegin
CREATE FUNCTION inventory_event_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'inventory_event is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER inventory_event_no_update
    BEFORE UPDATE ON inventory_event
    FOR EACH ROW EXECUTE FUNCTION inventory_event_append_only();

CREATE TRIGGER inventory_event_no_delete
    BEFORE DELETE ON inventory_event
    FOR EACH ROW EXECUTE FUNCTION inventory_event_append_only();

-- One row per purchase: the limit is a sum over an index inside a window.
CREATE TABLE offer_purchase (
    id           uuid PRIMARY KEY,
    player_id    uuid NOT NULL,
    offer_id     text NOT NULL CHECK (offer_id <> ''),
    qty          bigint NOT NULL CHECK (qty > 0),
    key          text NOT NULL CHECK (key <> ''),
    release      text NOT NULL DEFAULT '',
    purchased_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX offer_purchase_limit_idx ON offer_purchase (player_id, offer_id, purchased_at);

-- One row per roll, with the release it was made under and what came out.
CREATE TABLE gacha_roll (
    id          uuid PRIMARY KEY,
    player_id   uuid NOT NULL,
    pool_id     text NOT NULL CHECK (pool_id <> ''),
    count       bigint NOT NULL CHECK (count > 0),
    release     text NOT NULL DEFAULT '',
    results     jsonb NOT NULL DEFAULT '[]'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX gacha_roll_player_idx ON gacha_roll (player_id, created_at);

-- Pity: consecutive draws that dropped nothing of the pool's pity rarity.
CREATE TABLE gacha_pity (
    player_id   uuid NOT NULL,
    pool_id     text NOT NULL CHECK (pool_id <> ''),
    misses      bigint NOT NULL DEFAULT 0 CHECK (misses >= 0),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (player_id, pool_id)
);

-- Progress: one row per (player, counter, period). The period is computed from the track's term
-- and the clock, so a daily reset needs no job and no table of periods.
CREATE TABLE progress_counter (
    player_id   uuid NOT NULL,
    counter     text NOT NULL CHECK (counter <> ''),
    period      text NOT NULL CHECK (period <> ''),
    value       bigint NOT NULL DEFAULT 0 CHECK (value >= 0),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (player_id, counter, period)
);

-- One row per claimed step: the claim is the fact, and the primary key is what makes a second
-- claim of the same step a refusal rather than a second payout. A repeating track claims the
-- same step again in its next repetition, which is why repetition is part of the key rather
-- than a column beside it.
CREATE TABLE progress_claim (
    player_id   uuid NOT NULL,
    track_id    text NOT NULL CHECK (track_id <> ''),
    period      text NOT NULL CHECK (period <> ''),
    repetition  int NOT NULL DEFAULT 0 CHECK (repetition >= 0),
    step_index  int NOT NULL CHECK (step_index >= 0),
    step_target bigint NOT NULL CHECK (step_target > 0),
    class       text NOT NULL CHECK (class <> ''),
    claimed_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (player_id, track_id, period, repetition, step_index)
);

-- The op set grows: a purchase, a roll, a task claim and a progress report are all keyed calls
-- whose replay must be free. The constraint is dropped and re-added by name because migration
-- 00001 declared it inline on the column, and Postgres named it idempotency_op_check.
ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','consume'));

-- +goose Down
ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
-- NOT VALID: a database that has already served a purchase, roll, claim or consume holds rows whose
-- op this old constraint does not allow, and without NOT VALID the rollback would fail on them —
-- which is the moment an operator needs the rollback. New rows are checked; the old ones are the
-- rollback's job to remove, and 00001's tables carry them away.
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend')) NOT VALID;
DROP TABLE progress_claim;
DROP TABLE progress_counter;
DROP TABLE gacha_pity;
DROP TABLE gacha_roll;
DROP TABLE offer_purchase;
DROP TRIGGER inventory_event_no_delete ON inventory_event;
DROP TRIGGER inventory_event_no_update ON inventory_event;
DROP FUNCTION inventory_event_append_only();
DROP TABLE inventory_event;
DROP TABLE inventory_item;
