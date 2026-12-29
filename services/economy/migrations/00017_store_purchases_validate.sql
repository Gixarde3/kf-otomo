-- otomo:compat backward
-- otomo:compat-note validates a constraint 00016 already enforces on every new row; no schema change the previous code can see
-- The second half of 00016's change to the idempotency op CHECK, for the reason 00013 gives: the
-- validation scan runs in its own transaction, under SHARE UPDATE EXCLUSIVE, not inside the
-- ACCESS EXCLUSIVE lock of 00016's ALTER. Every row already in the table carries an op the
-- narrower constraint admitted, so it cannot fail on old data.

-- +goose Up
ALTER TABLE idempotency VALIDATE CONSTRAINT idempotency_op_check;

-- +goose Down
-- A validated constraint cannot be made unvalidated, and there is nothing to undo: 00016's Down
-- replaces the constraint.
SELECT 1;
