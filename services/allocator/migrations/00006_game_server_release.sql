-- otomo:compat backward
-- otomo:compat-note nullable columns only; the previous Allocator answers 400 to the new heartbeat fields and game servers fall back to the old body
-- What a running game server says it has installed, so staff can tell whether it has
-- pulled the newest config and docs release.
--
-- A game server polls Patch for docs and Config for its bundle on its own clock, so the
-- Allocator cannot know what a process is running unless the process says so. The
-- heartbeat gains four optional strings and the Allocator records them verbatim:
--
--   build                    the image tag the process was started from
--   config_release           the X-Otomo-Release of the Config bundle it holds
--   docs_release_id          the Patch docs release it has installed
--   docs_staged_release_id   a docs release downloaded but not installed yet
--
-- Every column is nullable. NULL means "never reported" (an older server that sends only
-- players_connected, or one that has restarted and not yet reported); an empty report is
-- stored as NULL too, so staged = NULL reads as "nothing staged". reported_at is when the
-- last heartbeat that carried any of the four arrived, taken from the database clock like
-- last_heartbeat. The length checks mirror the Go validation; the charset is enforced in
-- Go only.

-- +goose Up
ALTER TABLE game_server
    ADD COLUMN build                  text CHECK (char_length(build) <= 128),
    ADD COLUMN config_release         text CHECK (char_length(config_release) <= 128),
    ADD COLUMN docs_release_id        text CHECK (char_length(docs_release_id) <= 128),
    ADD COLUMN docs_staged_release_id text CHECK (char_length(docs_staged_release_id) <= 128),
    ADD COLUMN reported_at            timestamptz;

-- +goose Down
ALTER TABLE game_server
    DROP COLUMN reported_at,
    DROP COLUMN docs_staged_release_id,
    DROP COLUMN docs_release_id,
    DROP COLUMN config_release,
    DROP COLUMN build;
