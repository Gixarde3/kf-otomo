// The ranking board: one page of every listed player's battle points in one battle rule
// type, ordered, and — on the player plane — where the caller stands on it.
//
// Two listeners answer the same read. The internal one (RankBoardPattern) is for a service
// holding session_matchmaker.key, the same caller that awards the points; no player id is in
// its answer's request, and it can list unnamed players. The player one is the game's
// ranking screen: the rows a player may see, plus `you` — their own line and position, which
// the screen highlights and which may well not be on the page they asked for.
//
// Ordering is points descending, ties broken by player_id ascending, and it is the store's
// (internal/store/rank.go): the tie-break is what makes LIMIT/OFFSET paging stable, because
// without it two requests could walk the same tied rows in different orders and the client
// would both miss a player and see another twice.
//
// A player with no row holds the rule type's start_points, so the board lists them at those
// points and orders them with the rows that sit there; rows below the start sort after them.
//
// The tier is derived from the ladder in force, row by row, rather than read from
// player_rank.tier: a published session.rank re-tiers the whole board on the next request.

package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/rank"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

const (
	// defaultBoardLimit is one screen of a ranking list.
	defaultBoardLimit = 50
	// maxBoardLimit caps what a caller may ask for. A ranking screen shows tens of rows and
	// pages for the rest; a limit far above this is a client bug that would turn one
	// request into a walk of the whole rule type.
	maxBoardLimit = 200
)

// rankBoardEntry is one line of the board as a client reads it. `tier` sits beside `points`
// because a screen colours and labels the row with it.
type rankBoardEntry struct {
	PlayerID      string `json:"player_id"`
	Points        int    `json:"points"`
	Tier          string `json:"tier"`
	DisplayName   string `json:"display_name"`
	Discriminator int    `json:"discriminator"`
	// Position is the row's 1-based place on the full ladder, not its index in the page.
	Position int `json:"position"`
}

// rankBoardYou is the caller's own line, on the player route only. Position is 1-based, and 0
// means the caller is not on the board at all — they have no profile, or they have not named
// themselves while only named players are listed — which is a state the screen has to render
// (no highlight) rather than an error: the board itself is still a valid answer.
type rankBoardYou struct {
	Position int    `json:"position"`
	Points   int    `json:"points"`
	Tier     string `json:"tier"`
}

// rankBoardBody is the answer to both routes. `you` is absent on the internal one: a service
// key names no player, so there is no caller to place.
type rankBoardBody struct {
	RuleType  string           `json:"rule_type"`
	Limit     int              `json:"limit"`
	Offset    int              `json:"offset"`
	NamedOnly bool             `json:"named_only"`
	Scope     string           `json:"scope"`
	Rows      []rankBoardEntry `json:"rows"`
	You       *rankBoardYou    `json:"you,omitempty"`
}

// parseRankBoardQuery reads the query string both routes share, writing the 400 itself and
// reporting false when it refuses.
//
// namedOnlyDefault is the one difference between the planes: a player sees named players
// (players who have chosen a name are listed by default, so placeholder names do not fill a public list), and a service sees everyone unless it asks
// otherwise. limit is clamped to maxBoardLimit rather than refused, because every caller
// that asks for too much wants the largest page there is; a limit of zero or less is a
// caller mistake and is refused, since it would answer an empty page that looks like an
// empty board.
//
// scope is "all" (default) or "following". Following is only meaningful on the player plane;
// allowFollowing is false on the internal route, which has no player to follow from.
func (h *Handlers) parseRankBoardQuery(w http.ResponseWriter, r *http.Request, namedOnlyDefault, allowFollowing bool) (store.RankBoardQuery, bool) {
	q := r.URL.Query()
	table := h.rankTable()

	ruleType := strings.TrimSpace(q.Get("rule_type"))
	if ruleType == "" {
		WriteError(w, r, http.StatusBadRequest, "validation_failed",
			"rule_type is required: the board is one battle rule type's players")
		return store.RankBoardQuery{}, false
	}
	// The same refusal the award path gives, so a caller that misspells a rule type is told
	// the same thing whether it is writing points or reading them.
	if !table.KnowsRuleType(ruleType) {
		WriteError(w, r, http.StatusBadRequest, "unknown_rule_type",
			"no rank is kept for that battle rule type")
		return store.RankBoardQuery{}, false
	}

	limit := defaultBoardLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			WriteError(w, r, http.StatusBadRequest, "validation_failed",
				"limit must be an integer of 1 or more")
			return store.RankBoardQuery{}, false
		}
		limit = min(n, maxBoardLimit)
	}

	offset := 0
	if raw := q.Get("offset"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			WriteError(w, r, http.StatusBadRequest, "validation_failed",
				"offset must be an integer of 0 or more")
			return store.RankBoardQuery{}, false
		}
		offset = n
	}

	namedOnly := namedOnlyDefault
	if raw := q.Get("named_only"); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "validation_failed",
				"named_only must be true or false")
			return store.RankBoardQuery{}, false
		}
		namedOnly = v
	}

	following := false
	switch q.Get("scope") {
	case "", "all":
	case "following":
		if !allowFollowing {
			WriteError(w, r, http.StatusBadRequest, "validation_failed",
				"scope=following is not available here: a service key names no player to follow from")
			return store.RankBoardQuery{}, false
		}
		following = true
	default:
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "scope must be all or following")
		return store.RankBoardQuery{}, false
	}

	return store.RankBoardQuery{RuleType: ruleType, Limit: limit, Offset: offset, NamedOnly: namedOnly, Following: following,
		StartPoints: table.Policy(ruleType).StartPoints}, true
}

// boardEntries renders a page of store rows, deriving each row's tier from the ladder in
// force.
//
// Position is the store's for the following scope (a global place that is not the page
// index) and offset+i+1 for the full board.
func boardEntries(rows []store.RankBoardEntry, table *rank.Table, q store.RankBoardQuery) []rankBoardEntry {
	out := make([]rankBoardEntry, 0, len(rows))
	for i, row := range rows {
		position := q.Offset + i + 1
		if q.Following {
			position = row.Position
		}
		out = append(out, rankBoardEntry{
			PlayerID:      row.PlayerID.String(),
			Points:        row.Points,
			Tier:          table.TierFor(row.Points),
			DisplayName:   row.DisplayName,
			Discriminator: row.Discriminator,
			Position:      position,
		})
	}
	return out
}

func scopeName(q store.RankBoardQuery) string {
	if q.Following {
		return "following"
	}
	return "all"
}

// getRankBoard serves GET /rank/board on the player plane: one page of the ranking board, and
// the caller's own line and position whether or not it falls on that page.
//
// The caller's line is taken from the page when it is on it — the position is then the page's
// own offset, no second query — and asked of the store when it is not. A caller the store
// says is not on the board gets position 0 and their own points and tier: a player who has
// not named themselves is still told what their points are, which is the difference between
// "not ranked" and "ranked nowhere".
func (h *Handlers) getRankBoard(w http.ResponseWriter, r *http.Request) {
	if h.Ranks == nil {
		h.internalError(w, r, errors.New("no rank store configured"))
		return
	}
	q, ok := h.parseRankBoardQuery(w, r, true, true)
	if !ok {
		return
	}
	table := h.rankTable()
	caller := auth.IdentityFrom(r.Context()).PlayerUUID()
	q.Viewer = caller

	rows, err := h.Ranks.RankBoard(r.Context(), q)
	if err != nil {
		h.internalError(w, r, err)
		return
	}

	out := rankBoardBody{
		RuleType:  q.RuleType,
		Limit:     q.Limit,
		Offset:    q.Offset,
		NamedOnly: q.NamedOnly,
		Scope:     scopeName(q),
		Rows:      boardEntries(rows, table, q),
	}

	// `you` is the caller's own full-ladder place in both scopes. On the full board it is read
	// off the page when the caller is on it; on the following board a page is a filtered
	// subset, so the page cannot place the caller and the store is asked.
	start := q.StartPoints
	you := rankBoardYou{Points: start, Tier: table.TierFor(start)}
	if !q.Following {
		for i, row := range rows {
			if row.PlayerID == caller {
				you.Position = q.Offset + i + 1
				you.Points = row.Points
				break
			}
		}
	}
	if you.Position == 0 {
		standing, err := h.Ranks.RankStanding(r.Context(), caller, q.RuleType, q.NamedOnly, q.StartPoints)
		switch {
		case errors.Is(err, store.ErrRankBoardNotListed):
			// Not on the board: no position, and no points claimed beyond what the read
			// above says. Nothing to correct.
		case err != nil:
			h.internalError(w, r, err)
			return
		default:
			you.Position = standing.Position
			you.Points = standing.Points
		}
	}
	you.Tier = table.TierFor(you.Points)
	out.You = &you

	writeJSON(w, http.StatusOK, out)
}
