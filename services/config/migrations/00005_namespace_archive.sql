-- otomo:compat backward
-- otomo:compat-note nullable columns only; the previous code never reads them, so after a rollback archived namespaces are listed and writable again until re-archived
-- +goose Up
-- Archiving a namespace (there is no delete). An archived namespace keeps every row it
-- has, so the versions that past releases reference still resolve and a bundle for an
-- old release still builds; it is hidden from the default list, refuses draft, schema and
-- version writes, and is left out of newly composed releases. Unarchiving clears the
-- columns and the namespace is writable again.
--
-- archived_at is the whole state: NULL means active. The three companions say who and why
-- the way the other tables record an actor: the account id (as in created_by), the display
-- name denormalized at write time (as in 00004), and the optional reason the operator
-- gave. All are NULL while the namespace is active, which the CHECK enforces so a half-set
-- row cannot exist. The audit_log entry written with the change carries the same facts.
ALTER TABLE config_namespace
    ADD COLUMN archived_at      timestamptz,
    ADD COLUMN archived_by      text,
    ADD COLUMN archived_by_name text,
    ADD COLUMN archive_reason   text,
    ADD CONSTRAINT config_namespace_archive_check
        CHECK (archived_at IS NOT NULL
               OR (archived_by IS NULL AND archived_by_name IS NULL AND archive_reason IS NULL));

-- +goose Down
ALTER TABLE config_namespace
    DROP CONSTRAINT config_namespace_archive_check,
    DROP COLUMN archive_reason,
    DROP COLUMN archived_by_name,
    DROP COLUMN archived_by,
    DROP COLUMN archived_at;
