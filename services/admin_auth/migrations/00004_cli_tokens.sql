-- otomo:compat backward
-- +goose Up
-- Agent hand-off tokens (design/11 §CLI): a short-lived, role-scoped access token a
-- signed-in staff member mints in the admin UI and hands to a coding agent or the otomo
-- CLI. The token itself is a signed JWT and is never stored; this row is what makes it
-- listable and revocable, keyed by the token's jti. role is the role the token was minted
-- with, so a later demotion of the owner can be detected without trusting the token.
CREATE TABLE cli_token (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     uuid NOT NULL REFERENCES staff_user (id) ON DELETE CASCADE,
    agent       text NOT NULL CHECK (char_length(agent) BETWEEN 1 AND 64),
    role        text NOT NULL CHECK (role IN ('viewer', 'live_ops', 'admin')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz NOT NULL,
    revoked_at  timestamptz,
    revoked_by  uuid,
    created_ip  text,
    CHECK (expires_at > created_at)
);

-- A user's tokens, newest first: the list endpoint and the active-token cap.
CREATE INDEX cli_token_user_created_idx ON cli_token (user_id, created_at DESC);

-- +goose Down
DROP TABLE cli_token;
