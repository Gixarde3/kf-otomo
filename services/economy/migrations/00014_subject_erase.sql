-- otomo:compat backward
-- otomo:compat-note replaces four trigger function bodies; the previous code never sets economy.subject_erase, so for it every UPDATE and DELETE is refused exactly as before
-- Erasure of a player (design/41-player-data-rights.md): the append-only journals keep their
-- rows and amounts, and the erase anonymises who they were about. ledger_entry carries no player
-- id (its account does, and ledger_account is not append-only), but its ref, and the player_id
-- and ref of the three item journals, may name the player.
--
-- The rule stays "never changed": UPDATE and DELETE still raise, with one exception. Inside a
-- transaction that has set economy.subject_erase to 'on' (SET LOCAL, which the erase in
-- internal/store/subject.go does and nothing else does), an UPDATE that changes nothing but
-- player_id and ref is let through. DELETE is never let through. A row's amount, item, reason,
-- time and every other column are what they were.
-- +goose Up
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ledger_entry_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE'
       AND current_setting('economy.subject_erase', true) = 'on'
       AND (to_jsonb(NEW) - 'player_id' - 'ref') = (to_jsonb(OLD) - 'player_id' - 'ref') THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'ledger_entry is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION inventory_event_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE'
       AND current_setting('economy.subject_erase', true) = 'on'
       AND (to_jsonb(NEW) - 'player_id' - 'ref') = (to_jsonb(OLD) - 'player_id' - 'ref') THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'inventory_event is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION inventory_attr_event_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE'
       AND current_setting('economy.subject_erase', true) = 'on'
       AND (to_jsonb(NEW) - 'player_id' - 'ref') = (to_jsonb(OLD) - 'player_id' - 'ref') THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'inventory_attr_event is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION instance_roll_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE'
       AND current_setting('economy.subject_erase', true) = 'on'
       AND (to_jsonb(NEW) - 'player_id' - 'ref') = (to_jsonb(OLD) - 'player_id' - 'ref') THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'instance_roll is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ledger_entry_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'ledger_entry is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION inventory_event_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'inventory_event is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION inventory_attr_event_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'inventory_attr_event is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION instance_roll_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'instance_roll is append-only: % is refused', TG_OP;
END;
$$;
-- +goose StatementEnd
