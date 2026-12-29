-- otomo:compat backward
-- +goose Up
-- LO-2: the player's loadout, with Postgres as the source of truth. Valkey
-- may sit in front of it later but only ever as a copy that can be rebuilt
-- from this table.
--
-- One row per player and schema version, so a version change never overwrites the
-- document written under the old one. document is the whole loadout (see
-- internal/loadout/schema/loadout.v1.schema.json); this table does not look inside it
-- beyond requiring a JSON object, because Session does not know any game's item names
-- or stat keys.
--
-- revision is the compare-and-set counter. A first save writes revision 1 and every
-- save after that adds one, so a row never has revision 0; "0" in the schema means "not
-- saved yet", which is the absence of a row. The column is the authority: the store
-- rewrites the "revision" member inside document to match it, so the two cannot differ.
--
-- No foreign key to player_profile, as with block: player_id is Auth's `sub`, which this
-- service never mints, and the loadout routes already require a signed-in player.
CREATE TABLE player_loadout (
    player_id      uuid NOT NULL,
    schema_version int NOT NULL CHECK (schema_version >= 1),
    document       jsonb NOT NULL CHECK (jsonb_typeof(document) = 'object'),
    revision       int NOT NULL DEFAULT 1 CHECK (revision >= 1),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (player_id, schema_version)
);

-- +goose Down
DROP TABLE player_loadout;
