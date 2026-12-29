-- otomo:compat backward
-- +goose Up
-- A player's friend invitation: one code they can share, which makes whoever redeems it and
-- them friends at once (both consented: one by sharing, one by redeeming).
--
-- One row per player and no row for "revoked": rotating a code, or replacing an expired one,
-- deletes the row and inserts a new one, so the table stays one row per player however often
-- codes are rotated, and a revoked code is simply a code nobody can look up. The unique index
-- on owner_id is the "ONE active invite" rule, held by the database for every writer.
--
-- The code is stored as the text the player sees rather than hashed. The owner reads it back
-- on every GET, so it has to be recoverable; a hash could only be checked, never shown. What
-- the code grants is the ability to become the owner's friend, which the owner can already
-- grant to anyone by hand and can revoke by rotating, so it is not a credential. The shape
-- CHECK is the alphabet and length internal/store/friend_invites.go generates: no 0/O/1/I/L, so a
-- code typed from a screenshot cannot be misread.
--
-- Expiry is not a column. created_at plus the policy's ttl (session.rules invites.ttl_seconds)
-- is evaluated at redeem time against the database clock, so a policy change applies to codes
-- already issued, and the table holds nothing the document can contradict. redemptions is the
-- number of friendships this code made; the cap (invites.max_redemptions) is checked against
-- it while the row is locked, which is what makes "two redeems of a one-use code: exactly one
-- wins" true.
--
-- Lookups: friend_invite_code_uq serves redeem (by code), friend_invite_owner_uq serves GET
-- and rotate (by owner). Both are unique indexes, so they are also the invariants.
--
-- owner_id references player_profile and cascades, so erasing a profile takes its invite.
CREATE TABLE friend_invite (
    invite_id   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id    uuid NOT NULL REFERENCES player_profile (player_id) ON DELETE CASCADE,
    code        text NOT NULL CHECK (code ~ '^[2-9A-HJKMNP-Z]{12}$'),
    redemptions integer NOT NULL DEFAULT 0 CHECK (redemptions >= 0),
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX friend_invite_code_uq ON friend_invite (code);
CREATE UNIQUE INDEX friend_invite_owner_uq ON friend_invite (owner_id);

-- +goose Down
DROP TABLE friend_invite;
