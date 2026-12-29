-- otomo:compat backward
-- 01-auth §8: the session lifecycle and abuse controls.
--
-- Additive only. identity_binding.last_login_at makes "when was this binding last
-- used" one indexed read. The refresh_token indexes serve the session list (by
-- account), the reaper (by expiry) and the grace window (by rotation time, spent rows
-- only). auth_login_event is the login audit (§5.6): one row per attempt, holding
-- HMACs of the address and User-Agent, never the values. create_budget is the
-- per-address account-creation quota in one-hour windows. erased_account is the
-- tombstone of an erased account, as an HMAC of its id, so a repeated erasure is
-- still a 204 and the table cannot be used to list who left.

-- +goose Up
ALTER TABLE identity_binding ADD COLUMN last_login_at timestamptz;
CREATE INDEX identity_binding_account_id_idx ON identity_binding (account_id);

CREATE INDEX refresh_token_account_id_idx ON refresh_token (account_id);
CREATE INDEX refresh_token_expires_at_idx ON refresh_token (expires_at);
CREATE INDEX refresh_token_rotated_at_idx ON refresh_token (rotated_at)
    WHERE rotated_at IS NOT NULL;

CREATE TABLE auth_login_event (
    event_id        bigserial PRIMARY KEY,
    account_id      uuid,
    method          text NOT NULL,
    outcome         text NOT NULL CHECK (outcome IN ('ok','invalid','quota','error')),
    created_account boolean NOT NULL DEFAULT false,
    ip_hash         bytea,
    ua_hash         bytea,
    request_id      text NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX auth_login_event_account_idx ON auth_login_event (account_id, created_at DESC);
CREATE INDEX auth_login_event_created_idx ON auth_login_event (created_at);

CREATE TABLE create_budget (
    window_start timestamptz NOT NULL,
    key_kind     text        NOT NULL,
    key_hash     bytea       NOT NULL,
    count        int         NOT NULL DEFAULT 0,
    PRIMARY KEY (window_start, key_kind, key_hash)
);

CREATE TABLE erased_account (
    account_hash bytea PRIMARY KEY,
    erased_at    timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE erased_account;
DROP TABLE create_budget;
DROP TABLE auth_login_event;
DROP INDEX refresh_token_rotated_at_idx;
DROP INDEX refresh_token_expires_at_idx;
DROP INDEX refresh_token_account_id_idx;
DROP INDEX identity_binding_account_id_idx;
ALTER TABLE identity_binding DROP COLUMN last_login_at;
