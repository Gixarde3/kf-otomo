-- otomo:compat backward
-- An early claim of an entitlement charges the wallet and pays the reward in one transaction,
-- idempotent by the claim key. The result it stores (what was charged, the balances after) is not
-- any other op's shape, so it needs its own op: reusing one key across two operations must be a
-- reuse refusal, not a replay of the wrong body.

-- +goose Up
ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','gauge','consume','attrs','advance','fact','entitlement_claim'));

-- +goose Down
ALTER TABLE idempotency DROP CONSTRAINT idempotency_op_check;
-- NOT VALID for the reason the earlier rollbacks are: rows already written under the newer op must
-- not make the rollback fail.
ALTER TABLE idempotency ADD CONSTRAINT idempotency_op_check
    CHECK (op IN ('grant','loot','spend','purchase','roll','claim','progress','gauge','consume','attrs','advance','fact')) NOT VALID;
