-- otomo:compat backward
-- +goose Up
-- An index for the bare-name lookup behind `names.unique` (session.rules).
--
-- The existing player_name_uq is unique on (lower(display_name), discriminator): it makes a
-- full "Name#1234" tag unambiguous, and it says nothing about two players sharing the bare
-- name. Whether that is allowed is policy, so the bare name cannot be a unique index; this is
-- a plain index, and the rename transaction serialises on the name instead
-- (internal/store/profiles.go).
--
-- The key is lower(normalize(display_name, NFC)): Unicode composed form, then lower case. The
-- rename check and this expression must be the same text for the planner to use the index, so
-- both are written in SQL and nothing about the key is computed in Go. normalize() is
-- IMMUTABLE and needs a UTF8 database, which Session already requires.
CREATE INDEX player_name_key_idx ON player_profile (lower(normalize(display_name, NFC)));

-- +goose Down
DROP INDEX player_name_key_idx;
