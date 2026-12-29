// Rank routes on the player plane: GET /rank and GET /rank/{rule_type}.
//
// The player is always the verified token's subject, as with the loadout: nothing in the
// path, query or body names a player, so there is no route by which one player reads
// another's points.
//
// A player with no row reads as the rule type's start_points (0 unless the game's
// session.rank states otherwise), in the tier those points fall in, rather than as a 404.
// Every player has a rank in every battle rule type the game publishes; only the movement
// from the start has to be earned, and "not played yet" and "played and is back where they
// began" are the same thing to a player looking at their rank.
//
// The tier in the answer is derived from the ladder in force now, not the one stored in the
// row: publishing a new session.rank re-tiers every player on their next read, and the
// stored column — which a query can order by without Session's policy — catches up on their
// next award.

package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/rank"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// RankStore is the part of the store the rank handlers use: *store.DB implements it, and a
// handler test supplies a fake.
//
// RankBoard and RankStanding are the cross-player read: the first is one page of the board,
// the second is where one player stands on it. Both take the rule type's start_points (the
// board in its query), because a player with no row holds it and sorts there. They are separate because the page is asked
// for on every request and a player's position only when their row is not on the page they
// asked for.
type RankStore interface {
	ListRanks(ctx context.Context, playerID uuid.UUID) ([]store.Rank, error)
	GetRank(ctx context.Context, playerID uuid.UUID, ruleType string) (store.Rank, error)
	// PlayerRanks is ListRanks for a player named by a service: store.ErrRankPlayerNotFound
	// when there is no profile for the id, where ListRanks answers an empty list.
	PlayerRanks(ctx context.Context, playerID uuid.UUID) ([]store.Rank, error)
	AwardRankPoints(ctx context.Context, in store.RankAward, table rank.Table) (store.RankAwardResult, error)
	RankBoard(ctx context.Context, q store.RankBoardQuery) ([]store.RankBoardEntry, error)
	RankStanding(ctx context.Context, playerID uuid.UUID, ruleType string, namedOnly bool, start int) (store.RankStanding, error)
}

// rankView is one rule type as a player reads it. UpdatedAt is null for a rule type the
// player has never been awarded in, which is how a client tells "no points yet" from
// "awarded zero points once".
type rankView struct {
	RuleType  string     `json:"rule_type"`
	Points    int        `json:"points"`
	Tier      string     `json:"tier"`
	UpdatedAt *time.Time `json:"updated_at"`
}

// rankList is the body of GET /rank, one entry per battle rule type.
type rankList struct {
	Ranks []rankView `json:"ranks"`
}

// rankTable is the ladder in force for this request.
func (h *Handlers) rankTable() *rank.Table {
	if h.RankRules == nil {
		return rank.Defaults()
	}
	return h.RankRules.Current()
}

// rankViewFor builds the view of one rule type. row is nil when the player has no row,
// which reads as the rule type's start_points in the tier they fall in.
func rankViewFor(ruleType string, row *store.Rank, table *rank.Table) rankView {
	if row == nil {
		start := table.Policy(ruleType).StartPoints
		return rankView{RuleType: ruleType, Points: start, Tier: table.TierFor(start)}
	}
	v := rankView{RuleType: ruleType, Points: row.Points, Tier: table.TierFor(row.Points)}
	at := row.UpdatedAt
	v.UpdatedAt = &at
	return v
}

// rankViews shapes a player's rows into one view per battle rule type the ladder names, in
// its order, with a zero view for a rule type the player has no row for, and then any rule
// type the player still has a row for that the ladder has since dropped. Both GET /rank and
// the internal per-player read use it, so the tier logic lives in rankViewFor alone.
func rankViews(rows []store.Rank, table *rank.Table) []rankView {
	byType := make(map[string]store.Rank, len(rows))
	for _, row := range rows {
		byType[row.RuleType] = row
	}
	ruleTypes := table.RuleTypes()
	out := make([]rankView, 0, len(ruleTypes)+len(rows))
	for _, ruleType := range ruleTypes {
		row, ok := byType[ruleType]
		if !ok {
			out = append(out, rankViewFor(ruleType, nil, table))
			continue
		}
		out = append(out, rankViewFor(ruleType, &row, table))
	}
	for _, row := range rows {
		if !table.KnowsRuleType(row.RuleType) {
			out = append(out, rankViewFor(row.RuleType, &row, table))
		}
	}
	return out
}

// getRank serves GET /rank: the caller's points and tier in every battle rule type the
// policy names, plus any rule type they still have a row for that the policy has since
// dropped. A dropped rule type is listed last rather than hidden: the points are the
// player's, and a ladder change is not a reason to make them disappear.
func (h *Handlers) getRank(w http.ResponseWriter, r *http.Request) {
	if h.Ranks == nil {
		h.internalError(w, r, errors.New("no rank store configured"))
		return
	}
	player := auth.IdentityFrom(r.Context()).PlayerUUID()
	table := h.rankTable()

	rows, err := h.Ranks.ListRanks(r.Context(), player)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rankList{Ranks: rankViews(rows, table)})
}

// getOneRank serves GET /rank/{rule_type}: the caller's points and tier in one battle rule
// type, start_points in its tier when they have no row. A rule type the policy does not name
// is 404: it is not a battle this game ranks.
func (h *Handlers) getOneRank(w http.ResponseWriter, r *http.Request) {
	if h.Ranks == nil {
		h.internalError(w, r, errors.New("no rank store configured"))
		return
	}
	table := h.rankTable()
	ruleType := r.PathValue("rule_type")
	if !table.KnowsRuleType(ruleType) {
		WriteError(w, r, http.StatusNotFound, "unknown_rule_type",
			"no rank is kept for that battle rule type")
		return
	}
	player := auth.IdentityFrom(r.Context()).PlayerUUID()

	row, err := h.Ranks.GetRank(r.Context(), player, ruleType)
	if errors.Is(err, store.ErrRankNotFound) {
		writeJSON(w, http.StatusOK, rankViewFor(ruleType, nil, table))
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rankViewFor(ruleType, &row, table))
}
