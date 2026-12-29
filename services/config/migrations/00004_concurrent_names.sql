-- otomo:compat backward
-- +goose Up
-- Who-changed-what for concurrent editing (design/18-concurrent-editing.md §2.3, §2.4).
--
-- Two parts:
--
--   1. Human names at write time. A draft save, a schema replace and a version row are the
--      three writes that record who did it, and all three already carry the actor's display
--      name in `store.Entry`. Storing it next to the ID means a reader never has to join a
--      people table to say "Ana saved this", and a renamed or removed account does not
--      rewrite history. The columns are nullable: rows written before this migration have
--      no name, and a reader falls back to the ID, which is the honest answer.
--
--   2. An index for the save log. `last_changed_by` and the `saves` list read a
--      namespace's `draft.save` / `schema.replace` audit entries in reverse chronological
--      order, and the save endpoint runs that query on every save, hot. The change log
--      itself needs no new table: the audit entry already written in the save's own
--      transaction gains the paths it changed (E2).
ALTER TABLE config_draft
    ADD COLUMN updated_by_name text;

ALTER TABLE config_schema
    ADD COLUMN created_by_name text;

ALTER TABLE config_version
    ADD COLUMN created_by_name text;

CREATE INDEX audit_log_target_action_at_idx ON audit_log (target, action, at DESC);

-- +goose Down
DROP INDEX audit_log_target_action_at_idx;

ALTER TABLE config_version DROP COLUMN created_by_name;
ALTER TABLE config_schema DROP COLUMN created_by_name;
ALTER TABLE config_draft DROP COLUMN updated_by_name;
