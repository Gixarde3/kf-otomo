-- otomo:compat backward
-- +goose Up
-- The asymmetric social relation: one player follows another without their consent.
-- This is deliberately *not* friendship. A friendship is one row per pair, stored lower id
-- first, and only exists once both sides agreed (00001, internal/store/friends.go); a
-- follow is a single direction — a row from follower to followee — so "X follows Y" and
-- "Y follows X" are two independent rows, and either may exist without the other.
--
-- The primary key is the idempotency rule, as player_rank_award's is for a replayed
-- award: following twice inserts nothing rather than needing a read-then-write, and
-- unfollowing twice deletes nothing. Following a player you already follow is a no-op,
-- not an error, which is what a client that retries a tap needs.
--
-- follower_id <> followee_id is stated here rather than checked only in the handler: "no
-- player follows themselves" is a fact the database can hold for every writer, including
-- one added later, and a self-follow that got in would put a player in their own follower
-- list. It is the same reason block has the same CHECK.
--
-- Two ordering indexes beyond the primary key, recorded here rather than added silently:
-- a composite key serves only a prefix of itself, and the two directions are two
-- different prefixes. Both listings are ordered by created_at, so both indexes carry it:
--
--   * player_follow_followee_idx serves "a player's followers", the followers count, and
--     the reverse lookup a block needs.
--   * player_follow_follower_idx serves "whom a player follows", the following count,
--     and "does A follow B" (the primary key already answers that, but this one orders).
--
-- There is no foreign key to player_profile, as with block, player_rank and
-- player_loadout: player_id is Auth's `sub`, which this service never mints. The store
-- checks that both profiles exist before it writes, which lets it answer `player_not_found`
-- and `profile_not_found` with the caller's mistake rather than a constraint violation.
CREATE TABLE player_follow (
    follower_id uuid NOT NULL,
    followee_id uuid NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (follower_id, followee_id),
    CHECK (follower_id <> followee_id)
);

-- A player's followers, most recently followed first.
CREATE INDEX player_follow_followee_idx ON player_follow (followee_id, created_at, follower_id);

-- Whom a player follows, same order. The primary key's prefix is follower_id, but it
-- orders by followee_id inside that prefix, which is not the order a list is read in.
CREATE INDEX player_follow_follower_idx ON player_follow (follower_id, created_at, followee_id);

-- +goose Down
DROP TABLE player_follow;
