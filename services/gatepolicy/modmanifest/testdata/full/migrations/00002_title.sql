-- otomo:compat backward
-- +goose Up
ALTER TABLE tournament ADD COLUMN title text;
-- +goose Down
ALTER TABLE tournament DROP COLUMN title;
