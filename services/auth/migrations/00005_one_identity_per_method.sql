-- otomo:compat backward
-- design/21 §15: generic OAuth 2.0 / OIDC providers (Discord and others) get the same
-- database-level guarantee as Steam and Google: one identity per method per account.
--
-- 00004's partial unique index covers only 'steam' and 'google'. This one covers every method
-- except 'device', which legitimately has several bindings per account (one per install that
-- was linked). It is additive, and the old index is dropped only after the new one exists, so
-- there is no moment without a guard.
--
-- Backward compatible: the previous release never inserts a second binding of one non-device
-- method for an account (its link transaction refuses it under the account lock), and the
-- only other non-device writer is the dev-only fixture provider, one binding per account. It
-- cannot fail on data a release of this service wrote. Every statement is IF [NOT] EXISTS, so
-- a manual re-run changes nothing. The previous code reads the old index's name only to map a
-- unique violation to an answer, and the link transaction's lock check comes first.

-- +goose Up
CREATE UNIQUE INDEX IF NOT EXISTS identity_binding_one_identity_per_method
    ON identity_binding (account_id, method)
    WHERE method <> 'device';
DROP INDEX IF EXISTS identity_binding_one_provider_per_account;

-- +goose Down
CREATE UNIQUE INDEX IF NOT EXISTS identity_binding_one_provider_per_account
    ON identity_binding (account_id, method)
    WHERE method IN ('steam', 'google');
DROP INDEX IF EXISTS identity_binding_one_identity_per_method;
