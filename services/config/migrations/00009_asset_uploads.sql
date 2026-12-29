-- otomo:compat backward
-- otomo:compat-note a new table only; the previous code never reads or writes it, and single-request uploads are unchanged
-- +goose Up
-- Chunked, resumable asset uploads (design/02-config.md §4c). A session is created with the
-- asset's declared size, SHA-256 and metadata; its bytes arrive as chunks at increasing
-- offsets into a file under the blob volume's uploads/ directory; completing it checks the
-- SHA-256 and records the asset exactly as a single-request upload would. received_bytes and
-- sha256_state (Go's marshalled SHA-256 state over those bytes) move together in one UPDATE,
-- so the partial file may be longer than received_bytes after a crash, never shorter: the next
-- chunk truncates it back first.
CREATE TABLE asset_upload (
    upload_id      text        PRIMARY KEY CHECK (upload_id ~ '^[0-9a-f]{32}$'),
    name           text        NOT NULL,
    kind           text        NOT NULL CHECK (kind ~ '^[a-z0-9][a-z0-9._-]{0,31}$'),
    platform       text        NOT NULL CHECK (platform ~ '^[a-z][a-z0-9]{0,15}$'),
    tags           text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(tags) <= 16),
    size_bytes     bigint      NOT NULL CHECK (size_bytes > 0),
    sha256         char(64)    NOT NULL,
    received_bytes bigint      NOT NULL DEFAULT 0 CHECK (received_bytes >= 0 AND received_bytes <= size_bytes),
    sha256_state   bytea,
    -- open: taking chunks; complete: the asset exists (asset_id); failed: the bytes did not
    -- hash to sha256, the partial file is gone and the session takes nothing more.
    status         text        NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'complete', 'failed')),
    asset_id       uuid,
    created_by     text        NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    -- An open session not touched by then is swept with its partial file. Every chunk
    -- moves it forward, so only an abandoned upload expires.
    expires_at     timestamptz NOT NULL
);

CREATE INDEX asset_upload_expiry ON asset_upload (expires_at) WHERE status = 'open';

-- +goose Down
DROP TABLE asset_upload;
