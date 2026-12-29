-- otomo:compat backward
-- +goose Up
-- The chat domain: a channel with a lifetime, and the messages in it.
--
-- Chat owns the message store and nothing else. Membership is not a column: a party or
-- match channel's readers are whoever Session says is in that party or match, asked per
-- request and cached for a few seconds, so a party that changes its members cannot leave
-- a stale allow-list behind. An attachment is an item id, and whether a player owns it is
-- Economy's answer, never a flag stored here.
--
-- The three kinds differ only in their lifetime and in who may read them:
--
--   global  exactly one per instance (the partial unique index below), never expires
--   party   one per party id, expires with (a little after) the party
--   match   one per match id, expires with (a little after) the match
--
-- id is opaque and derived from the kind: 'global', 'party:<party id>', 'match:<match id>'.
-- It is the client's channel identity and the key fan-out publishes under, so it is text
-- rather than a uuid: nothing here needs to mint an id.

CREATE TABLE chat_channel (
    id         text PRIMARY KEY,
    kind       text NOT NULL CHECK (kind IN ('global', 'party', 'match')),
    -- The party or match id this channel is scoped to; null for global.
    scope_ref  text,
    title      text,
    created_at timestamptz NOT NULL DEFAULT now(),
    -- Party and match channels carry one. NULL is the global channel and only it, which
    -- is what stops a scoped channel from being created without a lifetime.
    expires_at timestamptz,
    -- The per-channel sequence's next value. A counter on the channel row rather than
    -- max(seq)+1 in the message table: taking the next sequence is one UPDATE, which
    -- serialises writers per channel instead of per table, so a busy global channel
    -- cannot slow a quiet party channel down.
    next_seq   bigint NOT NULL DEFAULT 1,

    -- A scoped channel has a scope and a lifetime; the global one has neither.
    CHECK ((kind = 'global') = (scope_ref IS NULL)),
    CHECK ((kind = 'global') = (expires_at IS NULL)),
    -- A scope belongs to exactly one channel, whatever the id text says.
    UNIQUE (kind, scope_ref)
);

-- Exactly one global channel per instance. The unique constraint above already refuses a
-- second ('global', NULL) row: Postgres treats NULLs as distinct in a plain UNIQUE, so
-- that constraint does not hold for the global row and this one must.
CREATE UNIQUE INDEX chat_channel_one_global ON chat_channel (kind) WHERE kind = 'global';

-- The sweep's query.
CREATE INDEX chat_channel_expiry ON chat_channel (expires_at) WHERE expires_at IS NOT NULL;

CREATE TABLE chat_message (
    channel_id text NOT NULL REFERENCES chat_channel (id) ON DELETE CASCADE,
    -- Per channel, strictly increasing. The client's cursor is this number and its
    -- "drop anything at or before my last fetch" rule is why it may not be reused.
    seq        bigint NOT NULL,
    -- The player, as otomo knows them.
    sender_id  uuid NOT NULL,
    -- Empty for an attachment-only message; NULL when the send carried no body at all. At
    -- least one of body and attachment is always present, which the check below states.
    body       text,
    -- The item id when the message carries an attachment.
    attachment    text,
    sent_at    timestamptz NOT NULL DEFAULT now(),
    -- The sender's idempotency key: a retried send returns the message it already
    -- created rather than a second copy of it. It is the caller's key and never leaves
    -- this table.
    send_key   text NOT NULL,

    PRIMARY KEY (channel_id, seq),
    CHECK (body IS NOT NULL OR attachment IS NOT NULL),
    -- One message per caller key per channel. Scoped by sender as well, so two callers
    -- that happen to choose the same key do not collide.
    UNIQUE (channel_id, sender_id, send_key)
);

-- +goose Down
DROP TABLE chat_message;
DROP TABLE chat_channel;
