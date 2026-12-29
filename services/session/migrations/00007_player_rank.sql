-- otomo:compat backward
-- +goose Up
-- A player's battle points per battle rule type, and the tier those points earn.
--
-- This is not a rating. design/19-milestone-2-plan.md puts skill- or rating-based
-- matching out of scope, because "there is no rating anywhere in otomo, and inventing one
-- is a design of its own". What is stored here is what a match reports: a delta of points
-- per rule type, summed. Nothing decays, resets or compares players.
--
-- The tier boundaries are policy, not schema: the `session.rank` Config namespace holds
-- them (internal/rank), and `tier` is the key of the step those points fell in when the
-- row was last written. It is stored rather than derived on every query so that a
-- statement can ask "who is gold" without Session's ladder in hand; a read answers with
-- the tier the ladder in force gives, so publishing a new ladder re-tiers a player on
-- their next read and this column catches up on their next award. It is text with no
-- CHECK on its values for the reason the 3-16 character name rule is not a CHECK either:
-- the set of tiers belongs to Config, and adding one must not need a migration.
--
-- `points` floors at zero in the store, and the CHECK is what makes that true for any
-- writer, including one added later: a negative delta on a player at zero leaves them at
-- zero rather than in debt to the ladder.
--
-- player_id is Auth's `sub` and is not a foreign key to player_profile, as with block and
-- player_loadout: this service never mints a player id. The store checks that a profile
-- exists before it awards anything, which is the rule the foreign key would otherwise
-- state, and it can say so with an error that names the caller's mistake.
CREATE TABLE player_rank (
    player_id  uuid NOT NULL,
    rule_type  text NOT NULL CHECK (rule_type <> ''),
    points     integer NOT NULL DEFAULT 0 CHECK (points >= 0),
    tier       text NOT NULL CHECK (tier <> ''),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (player_id, rule_type)
);

-- The awards already applied, keyed by what the caller said the award was: a match id.
-- A retried match result presents the same key and inserts nothing, so one match cannot
-- award its points twice; the claim and the point change are one transaction, so a
-- failure leaves neither. One row per (key, player, rule type) rather than one per key:
-- a match awards every player in it, and one match may award more than one rule type.
--
-- No foreign key to player_rank: the award is what creates that row, and it is written
-- first. The primary key is the replay lookup, and it is the table's only query, so it
-- has no other index.
CREATE TABLE player_rank_award (
    award_key  text NOT NULL CHECK (award_key <> '' AND length(award_key) <= 200),
    player_id  uuid NOT NULL,
    rule_type  text NOT NULL,
    delta      integer NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (award_key, player_id, rule_type)
);

-- +goose Down
DROP TABLE player_rank_award;
DROP TABLE player_rank;
