-- otomo:compat backward
-- +goose Up
-- The AI egress service's whole schema (design/45-ai-features.md). No column holds a prompt, an answer
-- or a player id: the usage record says which feature called which model for whom (a staff account,
-- or the calling service) and what it cost, and nothing about what was said.

-- The kill switch. One row; killed = true refuses every provider call on every copy until an admin
-- resumes. Kept in the database rather than in one process so a kill reaches every copy at once.
CREATE TABLE ai_switch (
    id         smallint PRIMARY KEY CHECK (id = 1),
    killed     boolean NOT NULL DEFAULT false,
    reason     text NOT NULL DEFAULT '' CHECK (length(reason) <= 500),
    changed_by text NOT NULL DEFAULT '' CHECK (length(changed_by) <= 200),
    changed_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO ai_switch (id) VALUES (1);

-- What has been spent today, per budget. scope is 'feature' (key = the feature name) or 'staff'
-- (key = the staff account id). A request is counted before the call, so two copies cannot both
-- spend the last request; tokens are added after, when the provider has said what the call cost.
CREATE TABLE ai_budget_daily (
    day      date NOT NULL,
    scope    text NOT NULL CHECK (scope IN ('feature', 'staff')),
    key      text NOT NULL CHECK (length(key) BETWEEN 1 AND 200),
    requests bigint NOT NULL DEFAULT 0 CHECK (requests >= 0),
    tokens   bigint NOT NULL DEFAULT 0 CHECK (tokens >= 0),
    PRIMARY KEY (day, scope, key)
);

-- One row per provider call attempted (and per call refused before it was made, with its outcome).
CREATE TABLE ai_usage (
    id            bigserial PRIMARY KEY,
    at            timestamptz NOT NULL DEFAULT now(),
    feature       text NOT NULL CHECK (length(feature) BETWEEN 1 AND 64),
    owner         text NOT NULL CHECK (owner IN ('deployment', 'team')),
    -- The staff account for a team-key call; the calling service's role for a deployment-key call.
    caller        text NOT NULL CHECK (length(caller) BETWEEN 1 AND 200),
    caller_role   text NOT NULL DEFAULT '' CHECK (length(caller_role) <= 32),
    provider      text NOT NULL DEFAULT '' CHECK (length(provider) <= 32),
    model         text NOT NULL DEFAULT '' CHECK (length(model) <= 128),
    outcome       text NOT NULL CHECK (outcome IN ('ok', 'provider_error', 'refused_killed', 'refused_off',
                                                   'refused_budget', 'refused_model')),
    input_tokens  bigint NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens bigint NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    estimated     boolean NOT NULL DEFAULT false,
    -- How many personal-data matches the scrubber replaced before the call left.
    scrubbed      integer NOT NULL DEFAULT 0 CHECK (scrubbed >= 0),
    duration_ms   integer NOT NULL DEFAULT 0 CHECK (duration_ms >= 0)
);
CREATE INDEX ai_usage_at ON ai_usage (at);
CREATE INDEX ai_usage_feature_at ON ai_usage (feature, at);

-- +goose Down
DROP TABLE ai_usage;
DROP TABLE ai_budget_daily;
DROP TABLE ai_switch;
