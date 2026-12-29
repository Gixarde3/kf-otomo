-- otomo:compat backward
-- otomo:compat-note expand only: two new tables, and triggers on ledger_entry, ledger_budget and ledger_account that copy into them; the previous release reads and writes the old tables exactly as before, and its writes and erasures reach the new tables through the triggers
-- The ledger's journal and its budget rows, partitioned by player (design/46 §3).
--
-- ledger_entry and ledger_budget grow with every grant and spend and are never deleted from. Every
-- read of them a request makes is for one player, and every transaction that writes them writes for
-- one player, so the player is the key that lets them be split: by hash into partitions now, and
-- later, partition by partition, onto separate databases, with no transaction ever spanning two.
--
-- This is the expand step of expand, then contract (docs/reference/compatibility.md):
--
--   1. This release (00018, 00019): the partitioned tables exist next to the old ones. A trigger on
--      each old table copies every row written to it into the new one, inside the writer's own
--      transaction, so a copy of the previous release still running during a rolling update keeps
--      the two equal without knowing the new tables exist. 00019 copies the rows written before
--      00018. The per-player reads (history, budget windows) and the reconciliation read the new
--      tables.
--   2. A later release writes the new tables directly and stops writing the old ones.
--   3. The contract release after that drops the triggers and the old tables.
--
-- ledger_entry has no player column: an entry belongs to an account, and the counter side of a
-- pair (the faucet's or the sink's entry) belongs to a system account. The mirror gives every entry
-- the player of its transaction, so both sides of a pair land in the same partition: a player
-- account's own owner, or, for a system account's entry, the owner of the player entry with the same
-- txn_id. Every call writes its player entry first (ledger.go: payout and spend), so that entry is
-- already visible to the trigger. An entry whose transaction has no player entry (none is written
-- today) is filed under its own account's owner rather than refused: the mirror must never be the
-- reason a grant fails.
--
-- Erasure (design/41, migration 00014). An erase rewrites a player's ledger_entry refs, gives the
-- player's ledger_account rows an anonymous owner and deletes their ledger_budget rows. The copies
-- here follow, by trigger again, so an erase by this release or the previous one leaves no trace
-- of the player in them either: a ref update is copied, an owner change moves every entry filed
-- under the player (both sides of each call) to the anonymous owner, and a deleted budget row is
-- deleted here too. Moving a row to its new owner changes the partition key, which Postgres does
-- as a DELETE from one partition and an INSERT into another, so the append-only guard of this
-- table lets a DELETE through only inside an erase (economy.subject_erase) and only from one of
-- these triggers, never from a statement of its own.
--
-- 16 partitions: enough that each later shard is a whole number of them (1, 2, 4, 8 or 16 shards),
-- few enough that a query which cannot prune (reconciliation) costs 16 index probes, not hundreds.
-- The partition count of a hash-partitioned table cannot be changed in place, so it is chosen for the
-- largest shard count this design expects.

-- +goose Up
CREATE TABLE ledger_entry_by_player (
    player_id   uuid NOT NULL,
    id          uuid NOT NULL,
    txn_id      uuid NOT NULL,
    account_id  uuid NOT NULL,
    delta       bigint NOT NULL CHECK (delta <> 0),
    reason      text NOT NULL CHECK (reason <> ''),
    ref         text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (player_id, id)
) PARTITION BY HASH (player_id);

-- A player's history, newest first: the staff ledger route.
CREATE INDEX ledger_entry_by_player_history_idx ON ledger_entry_by_player (player_id, created_at DESC, id DESC);
-- Reconciliation sums per account.
CREATE INDEX ledger_entry_by_player_account_idx ON ledger_entry_by_player (account_id);
-- Reading one call back as a unit; its player is known, so this prunes to one partition.
CREATE INDEX ledger_entry_by_player_txn_idx ON ledger_entry_by_player (player_id, txn_id);

CREATE TABLE ledger_budget_by_player (
    player_id   uuid NOT NULL,
    id          uuid NOT NULL,
    currency    text NOT NULL,
    faucet      text NOT NULL CHECK (faucet <> ''),
    amount      bigint NOT NULL CHECK (amount > 0),
    granted_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (player_id, id)
) PARTITION BY HASH (player_id);

CREATE INDEX ledger_budget_by_player_window_idx ON ledger_budget_by_player (player_id, faucet, currency, granted_at);

-- +goose StatementBegin
DO $$
BEGIN
    FOR i IN 0..15 LOOP
        EXECUTE format('CREATE TABLE ledger_entry_by_player_p%s PARTITION OF ledger_entry_by_player
                        FOR VALUES WITH (MODULUS 16, REMAINDER %s)', lpad(i::text, 2, '0'), i);
        EXECUTE format('CREATE TABLE ledger_budget_by_player_p%s PARTITION OF ledger_budget_by_player
                        FOR VALUES WITH (MODULUS 16, REMAINDER %s)', lpad(i::text, 2, '0'), i);
    END LOOP;
END;
$$;
-- +goose StatementEnd

-- The new journal is append-only like the old one, with 00014's one exception (an erase may
-- change player_id and ref) and the DELETE half of the move an erase causes (above). A row trigger
-- on a partitioned table applies to every partition.
-- +goose StatementBegin
CREATE FUNCTION ledger_entry_by_player_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF current_setting('economy.subject_erase', true) = 'on' THEN
        IF TG_OP = 'UPDATE' AND (to_jsonb(NEW) - 'player_id' - 'ref') = (to_jsonb(OLD) - 'player_id' - 'ref') THEN
            RETURN NEW;
        END IF;
        -- Depth 2: this trigger, fired by a statement inside ledger_account_mirror_owner.
        IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1 THEN
            RETURN OLD;
        END IF;
    END IF;
    RAISE EXCEPTION 'ledger_entry_by_player is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_entry_by_player_no_update
    BEFORE UPDATE ON ledger_entry_by_player
    FOR EACH ROW EXECUTE FUNCTION ledger_entry_by_player_guard();

CREATE TRIGGER ledger_entry_by_player_no_delete
    BEFORE DELETE ON ledger_entry_by_player
    FOR EACH ROW EXECUTE FUNCTION ledger_entry_by_player_guard();

-- ledger_entry_player names the player an entry of the old table belongs to; the mirror trigger
-- and 00019's copy share it, so the two cannot disagree.
-- +goose StatementBegin
CREATE FUNCTION ledger_entry_player(p_account uuid, p_txn uuid, p_entry uuid) RETURNS uuid
LANGUAGE plpgsql STABLE AS $$
DECLARE
    kind  text;
    owner uuid;
    pid   uuid;
BEGIN
    SELECT owner_kind, owner_id INTO kind, owner FROM ledger_account WHERE id = p_account;
    IF kind = 'player' THEN
        RETURN owner;
    END IF;
    SELECT a.owner_id INTO pid
    FROM ledger_entry e
    JOIN ledger_account a ON a.id = e.account_id
    WHERE e.txn_id = p_txn AND e.id <> p_entry AND a.owner_kind = 'player'
    ORDER BY e.id
    LIMIT 1;
    RETURN COALESCE(pid, owner);
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION ledger_entry_mirror() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO ledger_entry_by_player (player_id, id, txn_id, account_id, delta, reason, ref, created_at)
    VALUES (ledger_entry_player(NEW.account_id, NEW.txn_id, NEW.id),
            NEW.id, NEW.txn_id, NEW.account_id, NEW.delta, NEW.reason, NEW.ref, NEW.created_at)
    ON CONFLICT (player_id, id) DO NOTHING;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION ledger_budget_mirror() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO ledger_budget_by_player (player_id, id, currency, faucet, amount, granted_at)
    VALUES (NEW.player_id, NEW.id, NEW.currency, NEW.faucet, NEW.amount, NEW.granted_at)
    ON CONFLICT (player_id, id) DO NOTHING;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_entry_mirror
    AFTER INSERT ON ledger_entry
    FOR EACH ROW EXECUTE FUNCTION ledger_entry_mirror();

CREATE TRIGGER ledger_budget_mirror
    AFTER INSERT ON ledger_budget
    FOR EACH ROW EXECUTE FUNCTION ledger_budget_mirror();

-- Erasure and retention, copied. A ref is only ever changed by an erase, which does it while the
-- entry's account still names the player, so ledger_entry_player finds the copy's partition.
-- +goose StatementBegin
CREATE FUNCTION ledger_entry_mirror_ref() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE ledger_entry_by_player SET ref = NEW.ref
    WHERE player_id = ledger_entry_player(NEW.account_id, NEW.txn_id, NEW.id) AND id = NEW.id
      AND ref IS DISTINCT FROM NEW.ref;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION ledger_account_mirror_owner() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- One player has an account per currency; the first account's change moves every entry filed
    -- under the player, and the others find nothing left to move. Budget copies keep the player's
    -- id: the erase deletes the budget rows next, and ledger_budget_mirror_delete deletes the
    -- copies by that id.
    IF OLD.owner_kind = 'player' AND NEW.owner_id IS DISTINCT FROM OLD.owner_id THEN
        UPDATE ledger_entry_by_player SET player_id = NEW.owner_id WHERE player_id = OLD.owner_id;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION ledger_budget_mirror_delete() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM ledger_budget_by_player WHERE player_id = OLD.player_id AND id = OLD.id;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_entry_mirror_ref
    AFTER UPDATE OF ref ON ledger_entry
    FOR EACH ROW EXECUTE FUNCTION ledger_entry_mirror_ref();

CREATE TRIGGER ledger_account_mirror_owner
    AFTER UPDATE OF owner_id ON ledger_account
    FOR EACH ROW EXECUTE FUNCTION ledger_account_mirror_owner();

CREATE TRIGGER ledger_budget_mirror_delete
    AFTER DELETE ON ledger_budget
    FOR EACH ROW EXECUTE FUNCTION ledger_budget_mirror_delete();

-- +goose Down
DROP TRIGGER ledger_budget_mirror_delete ON ledger_budget;
DROP TRIGGER ledger_account_mirror_owner ON ledger_account;
DROP TRIGGER ledger_entry_mirror_ref ON ledger_entry;
DROP FUNCTION ledger_budget_mirror_delete();
DROP FUNCTION ledger_account_mirror_owner();
DROP FUNCTION ledger_entry_mirror_ref();
DROP TRIGGER ledger_budget_mirror ON ledger_budget;
DROP TRIGGER ledger_entry_mirror ON ledger_entry;
DROP FUNCTION ledger_budget_mirror();
DROP FUNCTION ledger_entry_mirror();
DROP FUNCTION ledger_entry_player(uuid, uuid, uuid);
DROP TABLE ledger_budget_by_player;
DROP TABLE ledger_entry_by_player;
DROP FUNCTION ledger_entry_by_player_guard();
