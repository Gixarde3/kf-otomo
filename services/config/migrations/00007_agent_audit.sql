-- otomo:compat backward
-- otomo:compat-note defaulted columns only; the previous code's audit and proposal INSERTs keep working and ignore them
-- +goose Up
-- Who acted, for whom, and through which tool call (service accounts, docs/guide/agents.md).
-- actor_kind is staff unless a service-account token acted; on_behalf_of is then the
-- accountable staff id. tool, mcp_request_id and dry_run are annotations the MCP server sends
-- in X-Otomo-* headers: they say how the caller described the call, not what was verified.
ALTER TABLE audit_log
    ADD COLUMN actor_kind     text NOT NULL DEFAULT 'staff' CHECK (actor_kind IN ('staff', 'service_account')),
    ADD COLUMN on_behalf_of   text,
    ADD COLUMN tool           text,
    ADD COLUMN mcp_request_id text,
    ADD COLUMN dry_run        boolean NOT NULL DEFAULT false;

-- The reviewer's screen marks a proposal written by an agent, and a service account may
-- withdraw only proposals an agent wrote.
ALTER TABLE config_proposal
    ADD COLUMN author_kind text NOT NULL DEFAULT 'staff' CHECK (author_kind IN ('staff', 'service_account')),
    ADD COLUMN author_sa   text;

-- +goose Down
ALTER TABLE config_proposal DROP COLUMN author_sa, DROP COLUMN author_kind;
ALTER TABLE audit_log
    DROP COLUMN dry_run,
    DROP COLUMN mcp_request_id,
    DROP COLUMN tool,
    DROP COLUMN on_behalf_of,
    DROP COLUMN actor_kind;
