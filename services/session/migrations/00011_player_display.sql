-- otomo:compat backward
-- +goose Up
-- A player's display slots: the item they show in each place their card has one.
--
-- The platform does not know what a slot means. A slot is a name the instance publishes in
-- session.rules (display.slots) — a title beside a name, a frame around it, an avatar — and an
-- item says which slot it can fill in economy's catalogue (economy.rules: display_slot). This
-- table is the third piece: the player's choice, which is profile state and therefore this
-- service's.
--
-- One row per (player, slot) and no row for "cleared": a slot with nothing in it is the absence
-- of a row, which is what makes clearing it a delete rather than a state to interpret, and what
-- lets the primary key be the whole idempotency rule — setting the same item twice is one row,
-- and a second set is an UPDATE of the same row rather than a second pointer.
--
-- item_id is text, not a foreign key, because the catalogue is another service's document. That
-- is the same tradeoff player_loadout makes with a whole document: economy owns the item, this
-- table owns the pointer, and the check that the item exists, is displayable in this slot and is
-- owned by this player happens at set time against economy's own answer (internal/economy).
--
-- It is *not* re-checked on read. A read is the hot path — the profile, the party list, every
-- player a client draws — and a call to economy per read would turn one page into a fan-out.
-- Ownership is also an economy fact that can change without this service hearing about it: an
-- item consumed in a match leaves the inventory, and the slot that pointed at it is history, not
-- a broken row. The card shows an id it was given; the next set asks economy again.
--
-- The CHECK on slot is the shape only (a name of 1-32 characters, the same pattern session.rules
-- validates against). Which names are permitted is data, and a closed list held here would be a
-- migration every time an instance wanted another one.
CREATE TABLE player_display (
    player_id  uuid NOT NULL,
    slot       text NOT NULL CHECK (slot <> '' AND length(slot) <= 32),
    item_id    text NOT NULL CHECK (item_id <> ''),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (player_id, slot)
);

-- +goose Down
DROP TABLE player_display;
