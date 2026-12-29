-- otomo:compat backward
-- otomo:compat-note new tables only; the previous code never reads them, so a rollback leaves them unused and a later roll forward finds them as it left them.
-- +goose Up
-- Console federation (design/48-console-federation-and-multi-host.md): the other control planes, each in
-- its own jurisdiction, that this control plane's console may operate. A member enrols with a one-time token
-- exactly as a region does, and receives a server certificate for its federation listener from this
-- control plane's fleet CA. Nothing here can hold player data: a member is an id, a label and an address.

-- A member control plane. Its id is its jurisdiction id. Ids are never reused: a removed member keeps its
-- row, so a certificate that names it can still be looked up and refused.
CREATE TABLE federation_member (
    id          text PRIMARY KEY CHECK (id ~ '^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$'),
    label       text NOT NULL DEFAULT '' CHECK (length(label) <= 80),
    url         text NOT NULL CHECK (url ~ '^https://[^/?#@]+$'),
    created_at  timestamptz NOT NULL,
    created_by  text NOT NULL DEFAULT '',
    removed_at  timestamptz,
    removed_by  text NOT NULL DEFAULT ''
);

-- A one-time federation token. Only a SHA-256 of its secret is kept.
CREATE TABLE federation_token (
    id             text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{16}$'),
    member_id      text NOT NULL REFERENCES federation_member (id),
    secret_sha256  bytea NOT NULL CHECK (length(secret_sha256) = 32),
    created_at     timestamptz NOT NULL,
    created_by     text NOT NULL DEFAULT '',
    expires_at     timestamptz NOT NULL,
    used_at        timestamptz
);
CREATE INDEX federation_token_member ON federation_token (member_id);

-- Every server certificate issued to a member. The console's gateway_dev accepts a member's listener only
-- while its certificate's serial is here, unrevoked, and its member active.
CREATE TABLE federation_cert (
    serial      text PRIMARY KEY CHECK (serial ~ '^[0-9a-f]{1,40}$'),
    member_id   text NOT NULL REFERENCES federation_member (id),
    issued_at   timestamptz NOT NULL,
    not_before  timestamptz NOT NULL,
    not_after   timestamptz NOT NULL,
    revoked_at  timestamptz
);
CREATE INDEX federation_cert_member ON federation_cert (member_id);

-- +goose Down
DROP TABLE federation_cert;
DROP TABLE federation_token;
DROP TABLE federation_member;
