-- otomo:compat backward
-- design/21 §8: Steam and Google sign-in and account linking.
--
-- Additive only, and every statement is guarded with IF [NOT] EXISTS, so a manual
-- re-run against a database that already has it changes nothing. Existing device rows
-- need no backfill: display_hint is null for them and nothing reads it for a device.
--
-- identity_binding.created_at already is the time a binding was linked, so no second
-- timestamp is added. display_hint is the safe label staff and the player see for a
-- provider binding (design/21 §5.3); never a secret, never an HMAC.
--
-- identity_binding_one_provider_per_account allows one Steam and one Google identity per
-- account. It is partial so that it can never fail on the rows already stored: before
-- this migration no row has either method, while device and fixture bindings stay
-- outside it.
--
-- provider_credential_seen makes a Steam ticket single use (design/21 §3.1): the
-- SHA-256 of each accepted ticket, kept until shortly after the ticket could have
-- expired, and swept by the reaper.

-- +goose Up
ALTER TABLE identity_binding ADD COLUMN IF NOT EXISTS display_hint text;

CREATE UNIQUE INDEX IF NOT EXISTS identity_binding_one_provider_per_account
    ON identity_binding (account_id, method)
    WHERE method IN ('steam', 'google');

CREATE TABLE IF NOT EXISTS provider_credential_seen (
    method          text        NOT NULL,
    credential_hash bytea       NOT NULL,
    expires_at      timestamptz NOT NULL,
    PRIMARY KEY (method, credential_hash)
);
CREATE INDEX IF NOT EXISTS provider_credential_seen_expires_at_idx
    ON provider_credential_seen (expires_at);

-- +goose Down
DROP INDEX IF EXISTS provider_credential_seen_expires_at_idx;
DROP TABLE IF EXISTS provider_credential_seen;
DROP INDEX IF EXISTS identity_binding_one_provider_per_account;
ALTER TABLE identity_binding DROP COLUMN IF EXISTS display_hint;
