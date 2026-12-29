-- otomo:compat backward
-- otomo:compat-note additive: two nullable entitlement columns, two new tables and two indexes; the previous code never reads the columns or the tables, and its INSERT names its columns
-- Gifts (the player's gift box) and gift campaigns (a mass grant staff send from the admin website).
--
-- A gift is an entitlement of a kind that declares `player_claim`: the player opens it themselves.
-- A campaign is staff's "send this to these players": one row here, whatever the audience, and no
-- per-player work when it is created. Each player's gift is minted the first time that player
-- reads their gift box while the campaign is open, under the entitlement key `gift:<campaign id>`,
-- so it is minted once per player however many reads race, and a campaign to every player costs
-- one insert now and one row per player who actually comes back.
--
--   * entitlement.expires_at - after it the row can no longer be claimed, and the gift box stops
--     listing it. NULL, which every row written before this migration has, means never.
--   * entitlement.campaign_id - the campaign a gift came from, NULL for every other row. It is what
--     a campaign's counts (delivered, opened) and its cancellation read, through the partial index.
--   * gift_campaign - one mass grant: what it pays (an entitlement kind and a reward class, never an
--     amount), what the player reads (title, message), who receives it, the window it is open in,
--     and who sent it and why. Cancelling stamps cancelled_*; the row is never deleted, because it
--     is the record of a decision about value.
--     eligible_before keeps an 'all' campaign to players who existed when it started.
--   * gift_campaign_recipient - the named players of an audience='players' campaign. A player id
--     lives here, so the subject export and erase cover it (internal/store/subject.go).

-- +goose Up
ALTER TABLE entitlement ADD COLUMN expires_at timestamptz;
ALTER TABLE entitlement ADD COLUMN campaign_id uuid;

CREATE TABLE gift_campaign (
    id            uuid PRIMARY KEY,
    kind          text NOT NULL CHECK (kind <> ''),
    rule          text NOT NULL CHECK (rule <> ''),
    title         text NOT NULL CHECK (char_length(title) BETWEEN 1 AND 80),
    message       text NOT NULL DEFAULT '' CHECK (char_length(message) <= 1000),
    audience      text NOT NULL CHECK (audience IN ('all', 'players')),
    -- For audience 'all': only players whose profile was made before this time receive it (the
    -- campaign's start, when staff ask for existing players only), so a compensation cannot be
    -- farmed with new accounts. NULL is every player.
    eligible_before timestamptz,
    recipients    integer NOT NULL DEFAULT 0 CHECK (recipients >= 0),
    starts_at     timestamptz NOT NULL,
    ends_at       timestamptz NOT NULL,
    reason        text NOT NULL CHECK (reason <> ''),
    created_by    text NOT NULL CHECK (created_by <> ''),
    created_at    timestamptz NOT NULL DEFAULT now(),
    idempotency   text NOT NULL UNIQUE CHECK (idempotency <> ''),
    cancelled_at  timestamptz,
    cancelled_by  text,
    cancel_reason text,
    CONSTRAINT gift_campaign_window CHECK (ends_at > starts_at),
    CONSTRAINT gift_campaign_cancel_whole CHECK ((cancelled_at IS NULL) = (cancelled_by IS NULL))
);

-- Delivery asks "which campaigns are open now", for every gift box read. The open set is small
-- (campaigns not cancelled), so a partial index on the window keeps that read off the history.
CREATE INDEX gift_campaign_open_idx ON gift_campaign (ends_at, starts_at) WHERE cancelled_at IS NULL;

CREATE TABLE gift_campaign_recipient (
    campaign_id uuid NOT NULL REFERENCES gift_campaign (id),
    player_id   uuid NOT NULL,
    PRIMARY KEY (campaign_id, player_id)
);

-- "Am I named by an open campaign": the delivery read, by player.
CREATE INDEX gift_campaign_recipient_player_idx ON gift_campaign_recipient (player_id);

-- A campaign's counts and its cancellation, without reading every entitlement.
CREATE INDEX entitlement_campaign_idx ON entitlement (campaign_id) WHERE campaign_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS entitlement_campaign_idx;
DROP TABLE gift_campaign_recipient;
DROP TABLE gift_campaign;
ALTER TABLE entitlement DROP COLUMN campaign_id;
ALTER TABLE entitlement DROP COLUMN expires_at;
