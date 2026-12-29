-- otomo:compat backward
-- otomo:compat-note additive: two columns with a default, one new table, the idempotency op CHECK only widens; the previous code writes '' into both columns and never reads instance_roll
-- Instanced items (design/33-instanced-items.md): a player may hold several copies of one item,
-- each its own inventory_item row told apart by unique_ref, each with attributes the economy
-- rolled when it was granted and raises when the player upgrades it.
--
-- inventory_item needs nothing: 00002 gave it unique_ref and the key (player_id, item_id,
-- unique_ref), and 00003 gave it attrs. What was missing is the same fact in the two journals,
-- and a record of the roll itself:
--
--   * inventory_event.unique_ref and inventory_attr_event.unique_ref - which copy a movement or
--     an attribute write belongs to. '' for every row written before this migration and for every
--     plain item after it, which is what the rows mean: one row per item, no copy to name. With
--     it "how did this copy become level 7" is a query over one ref, not a guess among copies.
--
--   * instance_roll - one append-only row per roll the economy made for a copy: 'grant' when it
--     was created (the attributes it started with) and 'upgrade' for every upgrade (the pot, the
--     weights each level used and what each landed on). It carries the config release, as
--     gacha_roll does for pools, so "what were the odds when this happened" is answerable after
--     the rules have been republished.
--
-- The idempotency op set gains instance_upgrade and instance_dismantle: both are keyed calls
-- that store their own result shape, so a key reused across them is a reuse refusal.
--
-- The widened CHECK is added NOT VALID here and validated by 00013, in a transaction of its own.
-- idempotency is one of the largest tables this service has, and ADD CONSTRAINT ... CHECK scans
-- every row while it holds ACCESS EXCLUSIVE: every keyed call would wait for the scan. NOT VALID
-- swaps the constraint with no scan (new rows are checked from this moment), and VALIDATE
-- CONSTRAINT then scans under SHARE UPDATE EXCLUSIVE, which blocks neither readers nor writers.
-- The earlier migrations that widened this constraint (00002, 00003, 00005, 00006, 00008, 00010)
-- did it in one statement and held the lock for the scan; this one does not repeat that.

-- +goose Up
ALTER TABLE inventory_event ADD COLUMN unique_ref text NOT NULL DEFAULT '';
ALTER TABLE inventory_attr_event ADD COLUMN unique_ref text NOT NULL DEFAULT '';

CREATE TABLE instance_roll (
    id          uuid PRIMARY KEY,
    player_id   uuid NOT NULL,
    item_id     text NOT NULL CHECK (item_id <> ''),
    unique_ref  text NOT NULL CHECK (unique_ref <> ''),
    op          text NOT NULL CHECK (op IN ('grant', 'upgrade')),
    release     text NOT NULL DEFAULT '',
    result      jsonb NOT NULL CHECK (jsonb_typeof(result) = 'object'),
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX instance_roll_copy_idx ON instance_roll (player_id, item_id, unique_ref, created_at);

-- +goose StatementBegin
CREATE FUNCTION instance_roll_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'instance_roll is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER instance_roll_no_update
    BEFORE UPDATE ON instance_roll
    FOR EACH ROW EXECUTE FUNCTION instance_roll_append_only();

CREATE TRIGGER instance_roll_no_delete
    BEFORE DELETE ON instance_roll
    FOR EACH ROW EXECUTE FUNCTION instance_roll_append_only();

ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','gauge','consume','attrs','advance','fact','entitlement_claim','match_report','instance_upgrade','instance_dismantle')) NOT VALID;

-- +goose Down
ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
-- NOT VALID for the reason the earlier rollbacks give: rows written under the newer set stay.
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','gauge','consume','attrs','advance','fact','entitlement_claim','match_report')) NOT VALID;
DROP TRIGGER instance_roll_no_delete ON instance_roll;
DROP TRIGGER instance_roll_no_update ON instance_roll;
DROP FUNCTION instance_roll_append_only();
DROP TABLE instance_roll;
ALTER TABLE inventory_attr_event DROP COLUMN unique_ref;
ALTER TABLE inventory_event DROP COLUMN unique_ref;
