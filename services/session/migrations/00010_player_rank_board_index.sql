-- otomo:compat backward
-- +goose Up
-- The index the ranking board reads with: one battle rule type's rows, highest first,
-- tied players in a stable order.
--
-- The board is read as "this rule type's players, points descending, one page at a time"
-- -- WHERE rule_type = $1 AND points > 0 ORDER BY points DESC, player_id LIMIT/OFFSET --
-- so the first two columns put that read on a range scan of this rule type's slice of the
-- table, already in points order: no sort, and a page deep in the ladder walks past the
-- rows in front of it rather than reading and sorting the whole rule type. The primary key
-- (player_id, rule_type) cannot serve it: it is ordered by player, not by points.
--
-- player_id is the third column, and in the index, for the tie-break. `points` is not
-- unique -- three players on 1,200 points is the ordinary case, not a rare one -- and a
-- page whose ties were ordered by whatever the planner happened to walk would put the same
-- three players in a different order on the next request. With LIMIT/OFFSET that is not
-- cosmetically wrong but wrong: one player can appear on two pages while another is skipped
-- between them, and the client has no way to tell. Making the sort key total inside the
-- index means the order the database walks is the order the handler answers, and it is the
-- same order every time.
--
-- A player with no points yet has no player_rank row at all (a row is created by the first
-- award), so the zero-point tail of the board is read from player_profile instead. The
-- second index is that read: the players who have chosen a name, in player_id order, which
-- is the order the board's zero-point band is in. Without it the tail is a scan of every
-- profile followed by a sort to find the page.
CREATE INDEX player_rank_board_idx ON player_rank (rule_type, points DESC, player_id);

-- +goose StatementBegin
CREATE INDEX player_profile_named_idx ON player_profile (player_id) WHERE name_changed_at IS NOT NULL;
-- +goose StatementEnd

-- +goose Down
DROP INDEX player_profile_named_idx;
DROP INDEX player_rank_board_idx;
