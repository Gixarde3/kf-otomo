-- otomo:compat backward
-- otomo:compat-note nullable columns only, no new state value: the previous code never reads or writes them and still finds the queue as translation = 'pending'. During a rolling deploy an old copy may translate a row a new copy has claimed (or the reverse), which costs a duplicate engine call but never a second result, because both releases finish a row only WHERE translation = 'pending'. A rollback leaves stale claims behind, which old code ignores.
-- +goose Up
-- The translation queue in Postgres (design/38-replica-audit.md, risk 1).
--
-- A pending message is a job, and any chat copy may take it. A copy claims a batch of pending
-- rows by stamping translation_claimed_at and a fresh translation_claim token on each, with
-- FOR UPDATE SKIP LOCKED so two copies never claim the same row. The claim is a lease: a row
-- whose claim is older than the lease is claimable again, which is how a killed copy's jobs are
-- finished by another. The result is written only WHERE translation = 'pending' AND
-- translation_claim = <the token this copy holds>, so exactly one result is ever written and a
-- copy whose lease ran out cannot overwrite the copy that re-claimed the row.
--
-- The state stays 'pending' while a row is claimed: readers and adapters key on it, and the
-- previous release recognises nothing else.
ALTER TABLE chat_message
    ADD COLUMN translation_claimed_at timestamptz,
    ADD COLUMN translation_claim uuid;

-- No new index: the claim and the stale sweep scan pending rows only, through
-- chat_message_translation_pending (00002), and finish a row by its primary key.

-- +goose Down
ALTER TABLE chat_message DROP COLUMN translation_claim, DROP COLUMN translation_claimed_at;
