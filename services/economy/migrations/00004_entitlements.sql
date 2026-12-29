-- otomo:compat backward
-- One row per reward owed to a player: claimable once, not before available_at, paid through a
-- reward class when claimed.
--
-- The shape is deliberately instance-neutral. A box that opens on a timer, a compensation
-- grant, an event mail, a pre-registration reward and a daily box differ only in the values of
-- `kind`, `rule` and `available_at`; `kind` is declared by the instance in its own rules and a
-- kind that is not declared there cannot be created at all, so none of them needs a table of
-- its own and a typo cannot mint a reward.
--
-- What this schema promises, and how each promise is kept:
--
--   * No value is stored here. `rule` names a reward class; the amount, the currency and the
--     ceiling come from the rules document and the ledger, which is the only writer of value in
--     this service. There is no amount column, and a claim pays through the ledger's grant path
--     rather than moving a balance.
--   * Claiming once is a database fact per row: `claimed_at` is set by the claim and the claim
--     refuses a row that already has it. The *payment* is idempotent on the ledger's own key
--     (derived from this row's id), so two concurrent claims pay once even in the window where
--     neither has stamped the flag yet.
--   * `meta` is uninterpreted. It is jsonb so a caller can put a nested document in it, and it
--     is bounded only by size — no key, no shape and no value in it is inspected by the service,
--     which is what lets one game carry a box's flavour text and another a ticket number
--     without a migration. It never carries value: anything readable as a grant must be in
--     `rule`, or the ledger's guarantees do not apply to it.
--   * `idempotency` is the caller's create key, unique per player when present. It is nullable
--     because a key is optional: an entitlement created by an internal job that already knows
--     it runs once does not need one.

-- +goose Up
CREATE TABLE entitlement (
    id           uuid PRIMARY KEY,
    player_id    uuid NOT NULL,
    kind         text NOT NULL CHECK (kind <> ''),
    rule         text NOT NULL CHECK (rule <> ''),
    source       text NOT NULL DEFAULT '',
    available_at timestamptz NOT NULL,
    claimed_at   timestamptz,
    meta         jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at   timestamptz NOT NULL DEFAULT now(),
    idempotency  text CHECK (idempotency IS NULL OR idempotency <> ''),
    -- A size cap, not a shape: meta may hold any JSON document up to this many bytes, and the
    -- service refuses a larger one before it reaches the column. Without it meta is a document
    -- store that every list read pays for.
    CONSTRAINT entitlement_meta_bounded CHECK (octet_length(meta::text) <= 8192)
);

-- The two reads that matter per player are "my unclaimed rewards, newest first" — the player's
-- own list and the internal default read — and both are the same predicate, so they share one
-- partial index. Excluding claimed rows keeps the index the size of the open set rather than the
-- size of history, which is what makes it stay cheap as a player's claimed rows accumulate.
CREATE INDEX entitlement_open_idx ON entitlement (player_id, created_at DESC) WHERE claimed_at IS NULL;

-- The cap: how many unclaimed entitlements of one kind this player holds. Counting through
-- `entitlement_open_idx` would scan every open kind of the player and filter; this partial index
-- answers the count from the (player, kind) prefix alone, and it is only the open rows because
-- the cap counts nothing else.
CREATE INDEX entitlement_open_kind_idx ON entitlement (player_id, kind) WHERE claimed_at IS NULL;

-- A create retried with the same key must answer the row it already made rather than make a
-- second one, and the uniqueness is what makes that a fact instead of a check-then-insert race.
-- Partial because the key is optional: NULLs are not "the same key", and an unkeyed row must not
-- collide with another unkeyed row.
CREATE UNIQUE INDEX entitlement_idempotency_idx ON entitlement (player_id, idempotency) WHERE idempotency IS NOT NULL;

-- +goose Down
DROP TABLE entitlement;
