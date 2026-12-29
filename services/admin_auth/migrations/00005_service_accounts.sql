-- otomo:compat backward
-- otomo:compat-note new table, nullable/defaulted columns only; the previous code ignores them and its audit INSERTs and cli_token reads keep working. ROLLBACK HAZARD: old code's CheckCLIToken does not know service_account_id, so a service-account token issued before the rollback is honoured by the old code for its life (at most 15 minutes) without the account checks, and old ListCLITokens shows those rows. Roll back with ADMIN_AUTH_SERVICE_ACCOUNTS_ENABLED unset (no new exchanges) and wait 15 minutes, or revoke the accounts first. Deploy order: gateway_dev (scope gate) first, then admin-auth with the flag off, then enable the flag.
-- +goose Up
-- Service accounts: persistent, scoped credentials for agents (design/29, docs/guide/agents.md).
--
-- A service account belongs to a staff member (owner_staff_id) and carries a secret that is
-- shown once and stored only as a keyed hash (secret_hash). The agent exchanges the secret
-- for short-lived access tokens; each token is a cli_token row (service_account_id points
-- back here) so the existing re-check (CheckCLIToken, GET /admin-auth/me) covers it.
--
-- max_role caps the role; the token's role is min(owner's current role, max_role) at every
-- exchange and re-check. scopes narrows further (tools, namespaces, channels, propose_only).
-- secret_issued_at moves on rotation, and the lifetime bound (90 days) is measured from it.
CREATE TABLE service_account (
    id               uuid PRIMARY KEY,
    label            text NOT NULL CHECK (char_length(label) BETWEEN 1 AND 64),
    owner_staff_id   uuid NOT NULL REFERENCES staff_user (id) ON DELETE CASCADE,
    max_role         text NOT NULL CHECK (max_role IN ('viewer', 'live_ops', 'admin')),
    scopes           jsonb NOT NULL DEFAULT '{}',
    secret_hash      text NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    created_by       uuid NOT NULL,
    secret_issued_at timestamptz NOT NULL DEFAULT now(),
    expires_at       timestamptz NOT NULL,
    last_used_at     timestamptz,
    revoked_at       timestamptz,
    revoked_by       uuid,
    -- Moves when the scopes, max role or secret change; a token issued before it is refused.
    changed_at       timestamptz NOT NULL DEFAULT now(),
    CHECK (expires_at > secret_issued_at AND expires_at <= secret_issued_at + interval '90 days')
);

CREATE UNIQUE INDEX service_account_label_idx ON service_account (lower(label)) WHERE revoked_at IS NULL;
CREATE INDEX service_account_owner_idx ON service_account (owner_staff_id, created_at DESC);

-- Access tokens issued by an exchange are cli_token rows owned by the account's owner.
ALTER TABLE cli_token ADD COLUMN service_account_id uuid REFERENCES service_account (id) ON DELETE CASCADE;
CREATE INDEX cli_token_service_account_idx ON cli_token (service_account_id) WHERE service_account_id IS NOT NULL;

-- Audit rows say who acted, for whom, and through which tool call.
ALTER TABLE audit_log
    ADD COLUMN actor_kind     text NOT NULL DEFAULT 'staff' CHECK (actor_kind IN ('staff', 'service_account')),
    ADD COLUMN on_behalf_of   text,
    ADD COLUMN tool           text,
    ADD COLUMN mcp_request_id text,
    ADD COLUMN dry_run        boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE audit_log
    DROP COLUMN dry_run,
    DROP COLUMN mcp_request_id,
    DROP COLUMN tool,
    DROP COLUMN on_behalf_of,
    DROP COLUMN actor_kind;
DROP INDEX cli_token_service_account_idx;
ALTER TABLE cli_token DROP COLUMN service_account_id;
DROP TABLE service_account;
