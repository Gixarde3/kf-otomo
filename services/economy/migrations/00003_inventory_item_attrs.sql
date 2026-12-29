-- otomo:compat backward
-- EC-B3 follow-up: the state a game hangs on an item it owns, kept with the possession instead of
-- in the game adapter's save document.
--
-- What was missing: inventory_item records possession — a player holds N of an item — and nothing
-- else. A level, an attempt counter and a next-available time are state
-- about the *thing*, and they lived in the game's save blob, where the ledger could not read them,
-- a save that failed to land lost them, and no row explained how they got their value.
--
-- Why a jsonb column and not a side table:
--
--   * The state is read with the row it describes. The player route answers quantity and attrs in
--     one query over one table. A side table would add a join and a second way for a possession to
--     be "missing" — a row with no attrs row is a normal item, and a NULL/empty value says so
--     without a row anyone has to invent and keep.
--   * Attrs are sparse and per item type: one item type has a level and a counter, another has an
--     available_at, a third has none of the three. A typed side table would be mostly NULL, and
--     a (key, value) side table would be an EAV table whose every read is a self-join.
--   * A side table needs its own row lock in transactions that already lock the possession row
--     (consume, grant, upgrade). One row is one lock, and the write is a single statement under
--     the FOR UPDATE those paths already take.
--
-- What the choice gives up: Postgres cannot type-check the contents. So the shape is validated in
-- Go before it is written (internal/attrs: three keys, each typed and bounded, unknown keys
-- refused), and the column carries the one check the database can make cheaply — that the value is
-- an object and not an array, a number or a string. A document-typed constraint would move the
-- same validation into a second schema language for no extra guarantee.
--
-- Existing rows work unchanged: the column is NOT NULL DEFAULT '{}'::jsonb, so every possession
-- that predates this migration reads as "nothing set" and no backfill is needed. Adding a column
-- with a constant default is a catalogue change in Postgres 11+, so this does not rewrite the
-- table.
--
-- And because a state column with no history is the one thing the rest of this schema does not
-- have, every write of attrs appends to inventory_attr_event, which is append-only for the same
-- reason ledger_entry and inventory_event are: a row that has been written is never edited, so
-- there is no UPDATE path to keep correct. "How did this item become level 7" is answerable from
-- rows, not from a game's log.

-- +goose Up
ALTER TABLE inventory_item ADD COLUMN attrs jsonb NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE inventory_item ADD CONSTRAINT inventory_item_attrs_is_object
    CHECK (jsonb_typeof(attrs) = 'object');

CREATE TABLE inventory_attr_event (
    id          uuid PRIMARY KEY,
    player_id   uuid NOT NULL,
    item_id     text NOT NULL CHECK (item_id <> ''),
    -- The whole state after the write, not a diff: a reader reconstructs a level's history by
    -- reading the column down the rows, and nothing has to know how a diff composes.
    attrs       jsonb NOT NULL CHECK (jsonb_typeof(attrs) = 'object'),
    reason      text NOT NULL CHECK (reason <> ''),
    ref         text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX inventory_attr_event_player_idx ON inventory_attr_event (player_id, created_at);

-- +goose StatementBegin
CREATE FUNCTION inventory_attr_event_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'inventory_attr_event is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER inventory_attr_event_no_update
    BEFORE UPDATE ON inventory_attr_event
    FOR EACH ROW EXECUTE FUNCTION inventory_attr_event_append_only();

CREATE TRIGGER inventory_attr_event_no_delete
    BEFORE DELETE ON inventory_attr_event
    FOR EACH ROW EXECUTE FUNCTION inventory_attr_event_append_only();

-- The op set grows again: setting attrs and advancing one are keyed calls of their own, and a
-- consume that carries attrs keeps its existing op. Dropped and re-added by name because 00002
-- declared the constraint inline on the column and Postgres named it idempotency_op_check.
ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','consume','attrs','advance'));

-- +goose Down
ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
-- NOT VALID for the same reason 00002's rollback is: a database that has already served an attrs
-- call holds rows this older constraint would refuse, and a rollback that fails on existing rows
-- is a rollback an operator cannot use. New rows are checked; 00001's table carries the old ones.
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','consume')) NOT VALID;
DROP TRIGGER inventory_attr_event_no_delete ON inventory_attr_event;
DROP TRIGGER inventory_attr_event_no_update ON inventory_attr_event;
DROP FUNCTION inventory_attr_event_append_only();
DROP TABLE inventory_attr_event;
ALTER TABLE inventory_item DROP CONSTRAINT inventory_item_attrs_is_object;
ALTER TABLE inventory_item DROP COLUMN attrs;
