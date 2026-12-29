-- otomo:compat backward
-- otomo:compat-note copies rows into 00018's tables and changes no schema
-- The second half of 00018: copy the rows written before 00018's triggers existed.
--
-- A file of its own, and outside a transaction, for the reason 00013 is: in 00018's transaction the
-- copy would run while CREATE TRIGGER still held its lock on ledger_entry, and every grant and spend
-- would wait for the whole copy. Here each statement is its own transaction and takes only the
-- locks a read of the old table and an insert into the new one take, so grants carry on beside it.
--
-- It cannot miss a row or copy one twice. A row committed before this statement's snapshot is
-- copied here, one committed after it was copied by the trigger, and a row both saw is kept once by
-- ON CONFLICT DO NOTHING. Running the file again (after a failure part-way) copies only what is
-- still missing.
--
-- On a large ledger this is one long statement. It blocks no writer, but it holds back vacuum for
-- as long as it runs; an operator who would rather copy in batches can run the same INSERT with a
-- `WHERE e.created_at < ...` range per batch before applying the release, and this file then finds
-- nothing left to copy.

-- +goose NO TRANSACTION
-- +goose Up
INSERT INTO ledger_entry_by_player (player_id, id, txn_id, account_id, delta, reason, ref, created_at)
SELECT ledger_entry_player(e.account_id, e.txn_id, e.id), e.id, e.txn_id, e.account_id, e.delta, e.reason, e.ref, e.created_at
FROM ledger_entry e
ON CONFLICT (player_id, id) DO NOTHING;

INSERT INTO ledger_budget_by_player (player_id, id, currency, faucet, amount, granted_at)
SELECT b.player_id, b.id, b.currency, b.faucet, b.amount, b.granted_at
FROM ledger_budget b
ON CONFLICT (player_id, id) DO NOTHING;

-- +goose Down
-- Nothing to undo: 00018's Down drops the tables these rows went into.
SELECT 1;
