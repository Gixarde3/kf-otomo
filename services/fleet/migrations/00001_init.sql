-- otomo:compat backward
-- +goose Up
-- The fleet service's schema (design/40-regions-and-topology.md §7): this control plane's regions, the
-- one-time enrolment tokens minted for them, the certificates issued to their nodes, and each node's last
-- heartbeat. Nothing here can hold player data: a heartbeat is versions, health and capacity counts.

-- A region of this control plane. Ids are never reused: a removed region keeps its row, so a certificate
-- that names it can still be looked up and refused.
CREATE TABLE region (
    id          text PRIMARY KEY CHECK (id ~ '^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$'),
    label       text NOT NULL DEFAULT '' CHECK (length(label) <= 80),
    created_at  timestamptz NOT NULL,
    created_by  text NOT NULL DEFAULT '',
    removed_at  timestamptz,
    removed_by  text NOT NULL DEFAULT ''
);

-- A one-time enrolment token. Only a SHA-256 of its secret is kept.
CREATE TABLE enrolment_token (
    id             text PRIMARY KEY CHECK (id ~ '^[0-9a-f]{16}$'),
    region_id      text NOT NULL REFERENCES region (id),
    secret_sha256  bytea NOT NULL CHECK (length(secret_sha256) = 32),
    created_at     timestamptz NOT NULL,
    created_by     text NOT NULL DEFAULT '',
    expires_at     timestamptz NOT NULL,
    used_at        timestamptz,
    used_by_node   text NOT NULL DEFAULT ''
);
CREATE INDEX enrolment_token_region ON enrolment_token (region_id);

-- Every certificate issued, enrolment or renewal. The link listener looks each presented certificate up
-- here by serial, which is how a revocation takes effect before the certificate expires.
CREATE TABLE region_cert (
    serial      text PRIMARY KEY CHECK (serial ~ '^[0-9a-f]{1,40}$'),
    region_id   text NOT NULL REFERENCES region (id),
    node_id     text NOT NULL,
    reason      text NOT NULL CHECK (reason IN ('enrol', 'renew')),
    issued_at   timestamptz NOT NULL,
    not_before  timestamptz NOT NULL,
    not_after   timestamptz NOT NULL,
    revoked_at  timestamptz
);
CREATE INDEX region_cert_node ON region_cert (region_id, node_id);

-- A node's last heartbeat, replaced by each new one.
CREATE TABLE region_node (
    region_id       text NOT NULL REFERENCES region (id),
    node_id         text NOT NULL,
    version         text NOT NULL DEFAULT '',
    health          text NOT NULL CHECK (health IN ('ok', 'degraded', 'down')),
    services        jsonb NOT NULL DEFAULT '[]'::jsonb,
    capacity        jsonb NOT NULL DEFAULT '{}'::jsonb,
    received_at     timestamptz NOT NULL,
    clock_skew_ms   bigint NOT NULL DEFAULT 0,
    cert_not_after  timestamptz,
    revoked_at      timestamptz,
    PRIMARY KEY (region_id, node_id)
);

-- +goose Down
DROP TABLE region_node;
DROP TABLE region_cert;
DROP TABLE enrolment_token;
DROP TABLE region;
