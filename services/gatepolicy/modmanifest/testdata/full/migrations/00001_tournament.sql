-- otomo:compat backward
-- +goose Up
CREATE TABLE tournament (id uuid PRIMARY KEY, starts_at timestamptz NOT NULL);
-- +goose Down
DROP TABLE tournament;
