-- otomo:compat backward
-- otomo:compat-note validates a constraint 00012 already enforces on every new row; no schema change the previous code can see
-- The second half of 00012's change to the idempotency op CHECK.
--
-- 00012 replaced the constraint NOT VALID, which takes ACCESS EXCLUSIVE for an instant and scans
-- nothing. This validates it: one pass over the table under SHARE UPDATE EXCLUSIVE, which lets
-- reads and writes through while it runs. It is a migration of its own because goose runs a file
-- in one transaction, and a VALIDATE in 00012's transaction would have run its scan while that
-- transaction still held the ACCESS EXCLUSIVE lock of the ALTER before it.
--
-- Every row already in the table carries an op the narrower constraint admitted, so the
-- validation cannot fail on old data.

-- +goose Up
ALTER TABLE idempotency VALIDATE CONSTRAINT idempotency_op_check;

-- +goose Down
-- A validated constraint cannot be made unvalidated, and there is nothing to undo: 00012's Down
-- replaces the constraint.
SELECT 1;
