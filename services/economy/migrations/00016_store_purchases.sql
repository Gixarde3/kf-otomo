-- otomo:compat backward
-- otomo:compat-note additive: five new tables, and the idempotency op CHECK widened by two values; the previous code never reads or writes the tables and never writes the new ops
-- Store purchases and web payments (design/47-purchases-and-payments.md).
--
--   * store_purchase - one row per store transaction (an App Store transaction, a Play order, a
--     processor's payment), unique per (store, transaction_id) whoever submits it, so one receipt
--     can be granted once and to one player. state moves granted -> refunded | revoked, held ->
--     granted, and back to granted on a staff regrant; granted and reversal hold what was paid and
--     what a refund took back, so a refund needs nothing but this row.
--   * store_purchase_event - the append-only history of a purchase: verified, granted, held,
--     refund, revoke, staff_refund, staff_regrant, partial_refund, debt_collected. A staff action's
--     actor and reason are here; it is the audit record.
--   * store_debt - what a refund under the `debt` policy could not take back, per player and
--     currency; the player's next purchases of that currency pay it off first.
--   * payment_checkout - a web checkout this service created with a payment driver, so the
--     processor's completion event finds the player and product it was for.
--   * payment_notification - every store or processor notification processed, by its own id, so a
--     redelivered notification is answered without being applied twice. Swept by retention.
--   * the idempotency op CHECK admits store_purchase and store_regrant, the keys a store
--     purchase's grant and a regrant are made under. Replaced NOT VALID, as 00012 did; 00017
--     validates it.

-- +goose Up
CREATE TABLE store_purchase (
    id               uuid PRIMARY KEY,
    player_id        uuid NOT NULL,
    store            text NOT NULL CHECK (store <> '' AND length(store) <= 32),
    transaction_id   text NOT NULL CHECK (transaction_id <> '' AND length(transaction_id) <= 512),
    original_id      text NOT NULL DEFAULT '' CHECK (length(original_id) <= 512),
    product_id       text NOT NULL,
    store_product_id text NOT NULL,
    quantity         bigint NOT NULL CHECK (quantity > 0),
    state            text NOT NULL CHECK (state IN ('granted', 'held', 'refunded', 'revoked')),
    held_reason      text NOT NULL DEFAULT '',
    environment      text NOT NULL DEFAULT 'production',
    price_micros     bigint NOT NULL DEFAULT 0,
    price_currency   text NOT NULL DEFAULT '',
    value            bigint NOT NULL DEFAULT 0 CHECK (value >= 0),
    refund_policy    text NOT NULL CHECK (refund_policy IN ('clawback', 'flag', 'debt')),
    review           boolean NOT NULL DEFAULT false,
    granted          jsonb NOT NULL DEFAULT '{}'::jsonb,
    reversal         jsonb,
    release          text NOT NULL DEFAULT '',
    purchased_at     timestamptz NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (store, transaction_id)
);
CREATE INDEX store_purchase_player_idx ON store_purchase (player_id, created_at DESC);
CREATE INDEX store_purchase_original_idx ON store_purchase (store, original_id);
CREATE INDEX store_purchase_review_idx ON store_purchase (created_at) WHERE review;

CREATE TABLE store_purchase_event (
    id          uuid PRIMARY KEY,
    purchase_id uuid NOT NULL REFERENCES store_purchase (id),
    kind        text NOT NULL,
    actor       text NOT NULL,
    reason      text NOT NULL DEFAULT '',
    detail      jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX store_purchase_event_purchase_idx ON store_purchase_event (purchase_id, created_at);

-- +goose StatementBegin
CREATE FUNCTION store_purchase_event_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'store_purchase_event is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER store_purchase_event_append_only BEFORE UPDATE OR DELETE ON store_purchase_event
    FOR EACH ROW EXECUTE FUNCTION store_purchase_event_append_only();

CREATE TABLE store_debt (
    player_id  uuid NOT NULL,
    currency   text NOT NULL,
    amount     bigint NOT NULL CHECK (amount >= 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (player_id, currency)
);

CREATE TABLE payment_checkout (
    id           uuid PRIMARY KEY,
    player_id    uuid NOT NULL,
    driver       text NOT NULL,
    product_id   text NOT NULL,
    external_id  text NOT NULL DEFAULT '',
    url          text NOT NULL DEFAULT '',
    state        text NOT NULL CHECK (state IN ('open', 'completed', 'expired')),
    purchase_id  uuid,
    created_at   timestamptz NOT NULL DEFAULT now(),
    completed_at timestamptz
);
CREATE INDEX payment_checkout_player_idx ON payment_checkout (player_id, created_at DESC);
CREATE INDEX payment_checkout_external_idx ON payment_checkout (driver, external_id);

CREATE TABLE payment_notification (
    source      text NOT NULL,
    event_id    text NOT NULL CHECK (event_id <> '' AND length(event_id) <= 256),
    kind        text NOT NULL DEFAULT '',
    outcome     text NOT NULL DEFAULT '',
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (source, event_id)
);
CREATE INDEX payment_notification_received_idx ON payment_notification (received_at);

ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','gauge','consume','attrs','advance','fact','entitlement_claim','match_report','instance_upgrade','instance_dismantle','store_purchase','store_regrant')) NOT VALID;

-- +goose Down
ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
-- NOT VALID for the reason the earlier rollbacks give: rows written under the newer set stay.
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','gauge','consume','attrs','advance','fact','entitlement_claim','match_report','instance_upgrade','instance_dismantle')) NOT VALID;
DROP TABLE payment_notification;
DROP TABLE payment_checkout;
DROP TABLE store_debt;
DROP TRIGGER store_purchase_event_append_only ON store_purchase_event;
DROP FUNCTION store_purchase_event_append_only();
DROP TABLE store_purchase_event;
DROP TABLE store_purchase;
