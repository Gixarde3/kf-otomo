-- otomo:compat backward
-- +goose Up
-- The first extension column (design/28-extensions.md): instance-declared fields on a
-- platform entity, so a game's own state has somewhere to live that is not the game's own
-- database.
--
-- The shape of the column is not here. It is the Config namespace `ext.session.player`,
-- published on a channel and released like `session.rules`, and Session validates every
-- write against it (internal/ext). That is the whole arrangement: the column is the
-- platform's, the fields are the instance's, and a release that adds a field does not need
-- a migration. Silence in Config is not licence — with no document published, nothing is
-- declared and a non-empty write is refused, so this column can only ever hold values the
-- instance asked for.
--
-- Three constraints, and each is a fact Postgres can hold for any writer, including one
-- added later that skips internal/ext:
--
--   * jsonb_typeof(ext) = 'object'. An `ext` is a bag of named fields, not a scalar or an
--     array. This is the same constraint economy's inventory_item.attrs carries, and for
--     the same reason: a value of the wrong shape would make every reader's decode fail at
--     the point of use rather than at the point of write.
--
--   * octet_length(ext::text) <= 4096, which is internal/ext's MaxBytes. This is a bound on
--     the JSON text in its stored (canonical) form: keys sorted, duplicates gone, no
--     whitespace. pg_column_size would have been the shorter way to write it and is the
--     wrong one — it reports the *stored* size, so a compressible value of a hundred
--     kilobytes can sit under any bound a kilobyte value would fail, and the bound would
--     then depend on TOAST's compression choices rather than on what the caller sent. The
--     cast to text is what makes the cap mean the same thing for every writer and for any
--     later change to storage. Four kilobytes is a few dozen fields — declarative state,
--     not a document; anything larger is a Config document or the loadout, both of which
--     already exist.
--
--   * NOT NULL DEFAULT '{}'. Every player has an `ext`, empty when nothing has been
--     written, so a reader never has to tell "no extensions" from "unknown". It is also
--     what the document is checked against: internal/ext refuses to load a schema that
--     rejects the empty object, because this default is a value the platform itself
--     stores.
--
-- Adding the column does not rewrite the table (Postgres 11 and later record the default
-- in the catalogue), but adding the CHECK does read every row; that is a one-off pass over
-- player_profile and it is why the two are separate statements rather than one.
ALTER TABLE player_profile ADD COLUMN ext jsonb NOT NULL DEFAULT '{}';

ALTER TABLE player_profile
    ADD CONSTRAINT player_profile_ext_object CHECK (jsonb_typeof(ext) = 'object'),
    ADD CONSTRAINT player_profile_ext_size CHECK (octet_length(ext::text) <= 4096);

-- The writes already applied, keyed by what the caller said the write was — a match id, or
-- whatever names the fact on the game's side. This is player_rank_award's rule for the
-- same reason: an `ext` write is a whole value, not a delta, so replaying it is not
-- naturally harmless; the claim makes it harmless, and the claim and the write are one
-- transaction, so a failure leaves neither.
--
-- One row per (key, player) rather than one per key: a match result names every player in
-- the match, and one key therefore carries one write per player.
--
-- No foreign key to player_profile: the same reason player_rank states. player_id is
-- Auth's `sub`, which this service never mints, and the store checks that a profile exists
-- inside the write's own transaction so the caller is told what it got wrong.
CREATE TABLE player_ext_write (
    write_key  text NOT NULL CHECK (write_key <> '' AND length(write_key) <= 200),
    player_id  uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (write_key, player_id)
);

-- +goose Down
-- The expression indexes reconciliation may have created are not dropped here: they are
-- runtime artefacts of a published document (internal/ext/index.go), they carry names this
-- migration cannot know, and dropping the column below makes them unusable anyway. An
-- operator who wants them gone before rolling back can drop the player_profile_ext_*
-- indexes by name — reconcile does exactly that when the document stops declaring them.
DROP TABLE player_ext_write;

ALTER TABLE player_profile DROP COLUMN ext;
