-- otomo:compat backward
-- otomo:compat-note a new table only; the previous code never reads it, so a rollback translates as it did before (every message, when the rules ask for translation)
-- +goose Up
-- A player's own choice about machine translation (design/45-ai-features.md §7). A message is sent to
-- a model provider only with its sender's consent: translate_messages true is an opt-in, false an
-- explicit opt-out that is honoured whatever chat.rules says, and no row means the player has not
-- chosen, which chat.rules' translation.require_opt_in decides.
CREATE TABLE chat_player_setting (
    player_id          uuid PRIMARY KEY,
    translate_messages boolean NOT NULL,
    updated_at         timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE chat_player_setting;
