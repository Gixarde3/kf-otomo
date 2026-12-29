package store

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// TrustRecorder is the metric surface of the economy.trust checks (design 32 R0). It is separate
// from Recorder so a Recorder written before R0 still compiles; the ledger asks its recorder for
// this interface and discards the counts when it does not have it.
//
// route is grants, loot or match_report. check is a closed set: grant_route, budget_item,
// budget_currency, budget_matches, class_unlisted, class_count, max_classes, unit_cap,
// match_not_observed. mode is observe when the violation was counted and the call went on, and
// enforce when it was applied (refused, clamped or dropped).
type TrustRecorder interface {
	TrustViolation(route, check, mode string)
	// MatchReport counts one player's report by result: applied, replayed or refused.
	MatchReport(result string)
}

type nopTrust struct{}

func (nopTrust) TrustViolation(string, string, string) {}
func (nopTrust) MatchReport(string)                    {}

func (l *Ledger) trust() TrustRecorder {
	if t, ok := l.rec.(TrustRecorder); ok {
		return t
	}
	return nopTrust{}
}

// classUnits is what paying a class count times moves, per budget unit: "item:<id>" and
// "currency:<id>".
func classUnits(c rules.RewardClass, count int64) map[string]int64 {
	out := map[string]int64{}
	for _, g := range c.Grants {
		if g.IsCurrency() {
			out["currency:"+g.Currency] += g.Amount * count
		} else {
			out["item:"+g.Item] += g.Amount * count
		}
	}
	return out
}

// unitCheck names the metric check of a budget unit.
func unitCheck(unit string) string {
	switch {
	case unit == "matches":
		return "budget_matches"
	case strings.HasPrefix(unit, "currency:"):
		return "budget_currency"
	default:
		return "budget_item"
	}
}

// lockRewards serialises every payout that spends a player's reward budget. The money balance rows
// that payout locks later do not cover an item-only class, so two mints could otherwise both read
// the same remaining budget and both pass. The lock is per player and held to the end of the
// transaction; it is always taken before any balance row, by every path that takes it.
func lockRewards(ctx context.Context, tx pgx.Tx, playerID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0::bigint))`,
		"reward_budget:"+playerID.String()); err != nil {
		return fmt.Errorf("lock reward budget: %w", err)
	}
	return nil
}

// rewardUsed sums what was paid to the player of the budget's unit inside its window. A "*" budget
// sums every tier; a tier's own budget only that tier.
func rewardUsed(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, b rules.RewardBudget) (int64, error) {
	var used int64
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount), 0)::bigint
		FROM reward_budget
		WHERE player_id = $1::uuid AND unit = $2 AND ($3 = '*' OR tier = $3)
		  AND at > now() - ($4::bigint * interval '1 second')`,
		playerID.String(), b.Unit, b.Tier, int64(b.Window.Seconds())).Scan(&used)
	if err != nil {
		return 0, fmt.Errorf("read reward budget: %w", err)
	}
	return used, nil
}

// recordRewards notes what a payout moved against the units some budget names, in the transaction
// that paid it. Units no budget names are not stored: the table is the budget's index, not a
// second journal.
func recordRewards(ctx context.Context, tx pgx.Tx, t *rules.Trust, playerID uuid.UUID, tier, source string, units map[string]int64) error {
	named := t.BudgetUnits()
	keys := make([]string, 0, len(units))
	for u := range units {
		if named[u] && units[u] > 0 {
			keys = append(keys, u)
		}
	}
	sort.Strings(keys)
	for _, u := range keys {
		if _, err := tx.Exec(ctx, `
			INSERT INTO reward_budget (id, player_id, tier, unit, amount, source)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6)`,
			uuid.New().String(), playerID.String(), tier, u, units[u], source); err != nil {
			return fmt.Errorf("record reward budget: %w", err)
		}
	}
	return nil
}

// gateGrant applies economy.trust to a payout a game server chose (/grants, /loot): the class must
// be grant_route for /grants, and the payout must fit every reward budget of the dedicated tier.
// In observe mode a violation is counted and the call goes on; in enforce it is refused.
//
// It returns the units to record once the payout has succeeded. An unconfigured trust document
// checks nothing and records nothing.
func (l *Ledger) gateGrant(ctx context.Context, tx pgx.Tx, set *rules.Set, req ledger.GrantRequest, class rules.RewardClass) (map[string]int64, error) {
	t := set.Trust()
	if !t.Configured() {
		return nil, nil
	}
	route := "grants"
	if req.Op == ledger.OpLoot {
		route = "loot"
	}
	mode := t.Mode()
	rec := l.trust()

	var closedRoute bool
	if req.Op == ledger.OpGrant {
		if tc, ok := t.Class(req.Class); !ok || !tc.GrantRoute {
			closedRoute = true
		}
	}

	if err := lockRewards(ctx, tx, req.PlayerID); err != nil {
		return nil, err
	}
	units := classUnits(class, 1)
	if req.Op == ledger.OpLoot {
		units["matches"] = 1
	}
	var overBudget []string
	for _, b := range t.Budgets(ledger.TierDedicated) {
		amount := units[b.Unit]
		if amount == 0 {
			continue
		}
		used, err := rewardUsed(ctx, tx, req.PlayerID, b)
		if err != nil {
			return nil, err
		}
		if used+amount > b.Amount {
			overBudget = append(overBudget, fmt.Sprintf("%s %d + %d > %d in %s", b.Unit, used, amount, b.Amount, b.Window))
			rec.TrustViolation(route, unitCheck(b.Unit), mode)
		}
	}
	if closedRoute {
		rec.TrustViolation(route, "grant_route", mode)
	}
	if t.Enforce() {
		switch {
		case closedRoute:
			return nil, fmt.Errorf("%w: %q is a match reward; report it through POST /internal/economy/match-reports", ledger.ErrGrantRouteClosed, req.Class)
		case len(overBudget) > 0:
			return nil, fmt.Errorf("%w: %s %s", ledger.ErrRewardBudgetExceeded, req.Class, strings.Join(overBudget, "; "))
		}
	}
	return units, nil
}
