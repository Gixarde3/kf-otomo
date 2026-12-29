-- otomo:compat backward
-- What the repair pass works from (03-matchmaker §9, R20; design/19 MM-6). Both changes are
-- additive: no existing row or constraint moves.
--
-- reservation_check holds the match ids of formations that may have left a server reserved and
-- did not write their match: a claim that expired because its process died, and an attempt that
-- gave up after the Allocator answered nothing it could read or after a reservation it could
-- not hand back. A formation writes no match row before it reserves (FormMatch writes the match
-- and its entries in one transaction), so once the claim is released the match id would be gone
-- with it; this row keeps it until the repair pass has asked the Allocator what that match holds
-- and released anything still live. It is written in the same transaction that releases the
-- claim, so a crash cannot lose the id between the two.
--
-- match.repair_checked_at is when the repair pass last asked the Allocator about an active
-- match. The pass takes the least recently checked first, so a deployment with more live matches
-- than one pass checks still reaches every one of them in turn.

-- +goose Up
CREATE TABLE reservation_check (
    match_id    uuid PRIMARY KEY,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    attempts    integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX reservation_check_due ON reservation_check (next_at);

ALTER TABLE match ADD COLUMN repair_checked_at timestamptz;

-- +goose Down
ALTER TABLE match DROP COLUMN repair_checked_at;
DROP TABLE reservation_check;
