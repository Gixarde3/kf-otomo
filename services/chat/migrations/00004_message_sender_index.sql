-- otomo:compat backward
-- +goose Up
-- Two indexes for player data rights (design/41-player-data-rights.md):
--
--   * chat_message_sender_idx serves the subject routes: export and erase read or delete one
--     sender's messages across every channel, which the primary key (channel_id, seq) cannot
--     find without reading the whole table.
--   * chat_message_sent_at_idx serves the retention sweep (CHAT_RETENTION_MESSAGES): the oldest
--     messages, whatever channel they are in, in bounded batches.
CREATE INDEX chat_message_sender_idx ON chat_message (sender_id, sent_at);
CREATE INDEX chat_message_sent_at_idx ON chat_message (sent_at);

-- +goose Down
DROP INDEX chat_message_sent_at_idx;
DROP INDEX chat_message_sender_idx;
