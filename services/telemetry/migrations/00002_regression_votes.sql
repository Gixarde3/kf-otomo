-- otomo:compat backward
-- +goose Up
-- A resolved crash group is reopened by a report from a version at or past its fix, but only once that has been
-- reported by several distinct players: one account, or a few, can claim any version it likes, and a regression
-- rule that one hostile client can trip or silence is not a rule. This table is the tally, per group, of the
-- distinct players (HMACs) whose reports qualified since the group was last resolved or reopened.
CREATE TABLE crash_regression_vote (
    group_id     uuid NOT NULL REFERENCES crash_group (id) ON DELETE CASCADE,
    player_hmac  text NOT NULL,
    PRIMARY KEY (group_id, player_hmac)
);

-- +goose Down
DROP TABLE IF EXISTS crash_regression_vote;
