package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// ReportMatch pays a dedicated server's report of one match (design 32 R0).
//
// The report is the match-bound twin of /grants for reward classes: the server names, per player,
// the classes it says were earned and how many times, once per match. The economy decides what that
// is worth:
//
//   - the platform must have observed the player in the match (T1), and as a dedicated match;
//   - the report applies once per (player, match): the idempotency key is the match id, shared with
//     /loot, so a replay answers the stored result and a replay with a different body is refused;
//   - economy.trust bounds it: a class must be listed with a max_per_match, a player is paid for at
//     most match.max_classes classes and match.max_units of a unit, and every reward budget of the
//     dedicated tier is checked and recorded inside this transaction under the player's budget lock;
//   - in observe mode those limits are counted and not applied; in enforce they clamp or drop lines.
//     Either way the report is applied once and recorded, so a server cannot retry a clamped report
//     into more.
//
// Each player is its own transaction. A refused player (not observed yet, not a dedicated match)
// writes nothing, so the server may send the report again; the others are unaffected.
func (l *Ledger) ReportMatch(ctx context.Context, req ledger.MatchReportRequest) (ledger.MatchReportResult, error) {
	if err := req.Validate(); err != nil {
		return ledger.MatchReportResult{}, err
	}
	set := l.cur()
	for _, p := range req.Players {
		for _, line := range p.Rewards {
			class, ok := set.Class(line.Class)
			if !ok {
				l.rec.Grant("refused")
				return ledger.MatchReportResult{}, fmt.Errorf("%w: %q", ledger.ErrUnknownRewardClass, line.Class)
			}
			_, items := splitGrants(class.Grants)
			if err := checkItems(set, items); err != nil {
				return ledger.MatchReportResult{}, err
			}
		}
	}

	out := ledger.MatchReportResult{MatchID: req.MatchID, Mode: set.Trust().Mode()}
	for _, p := range req.Players {
		// after_match_result: the studio may refuse or lower one player's lines before they are
		// paid. A refusal is that player's outcome, like any other refused player.
		lines, err := l.matchHooks(ctx, set, req.MatchID, p)
		if code, retryable, isHook := hookRefusal(err); isHook {
			l.trust().MatchReport("refused")
			out.Players = append(out.Players, ledger.MatchReportPlayerResult{PlayerID: p.PlayerID,
				Status: ledger.ReportRefused, Code: code, Retryable: retryable})
			continue
		} else if err != nil {
			return ledger.MatchReportResult{}, err
		}
		if len(lines) == 0 {
			l.trust().MatchReport("refused")
			out.Players = append(out.Players, ledger.MatchReportPlayerResult{PlayerID: p.PlayerID,
				Status: ledger.ReportRefused, Code: "hook_denied"})
			continue
		}
		if l.hooks != nil && len(set.Hooks(hooks.AfterMatchResult)) > 0 {
			p.Reported, p.Rewards = p.Rewards, lines
		}
		res, err := l.reportPlayer(ctx, set, req.MatchID, p, ledger.TierDedicated)
		if err != nil {
			return ledger.MatchReportResult{}, err
		}
		switch {
		case res.Status == ledger.ReportRefused:
			l.trust().MatchReport("refused")
		case res.Replayed:
			l.trust().MatchReport("replayed")
		default:
			l.trust().MatchReport("applied")
		}
		out.Players = append(out.Players, res)
	}
	return out, nil
}

// reportHash is a stable digest of one player's lines, so a replay with a different body is told
// from a retry.
func reportHash(matchID uuid.UUID, lines []ledger.MatchReportLine) string {
	sorted := append([]ledger.MatchReportLine(nil), lines...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Class < sorted[j].Class })
	h := sha256.New()
	fmt.Fprintf(h, "%s", matchID)
	for _, l := range sorted {
		fmt.Fprintf(h, "|%s=%d", l.Class, l.Count)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// planLine is one reward line while the limits are applied to it.
type planLine struct {
	class     string
	rc        rules.RewardClass
	requested int64
	count     int64
	reason    string
}

// reportPlayer applies one player's report in its own transaction.
func (l *Ledger) reportPlayer(ctx context.Context, set *rules.Set, matchID uuid.UUID, p ledger.MatchReportPlayer, tier string) (ledger.MatchReportPlayerResult, error) {
	key := matchID.String()
	hash := reportHash(matchID, p.ReportedLines())
	refused := func(code string, retryable bool) ledger.MatchReportPlayerResult {
		return ledger.MatchReportPlayerResult{PlayerID: p.PlayerID, Status: ledger.ReportRefused, Code: code, Retryable: retryable}
	}

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.MatchReportPlayerResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, replay, err := claimKey(ctx, tx, p.PlayerID, key, ledger.OpMatchReport)
	if err != nil {
		if errors.Is(err, ledger.ErrIdempotencyReuse) {
			// The key is this match's id, already spent by /loot for this player.
			return refused("idempotency_key_reused", false), nil
		}
		return ledger.MatchReportPlayerResult{}, err
	}
	if replay {
		var res ledger.MatchReportPlayerResult
		if err := json.Unmarshal(stored, &res); err != nil {
			return ledger.MatchReportPlayerResult{}, fmt.Errorf("decode stored result: %w", err)
		}
		if res.Hash != hash {
			return refused("idempotency_key_reused", false), nil
		}
		res.Replayed = true
		return res, nil
	}

	t := set.Trust()
	mode := t.Mode()
	rec := l.trust()
	var violations []string
	note := func(check, detail string) {
		rec.TrustViolation("match_report", check, mode)
		violations = append(violations, check+":"+detail)
	}

	// T1: the platform must have observed this player in this match, and as a dedicated one.
	origin, found, err := l.originOf(ctx, tx, matchID, p.PlayerID)
	if err != nil {
		return ledger.MatchReportPlayerResult{}, err
	}
	switch {
	case !found && t.Enforce():
		rec.TrustViolation("match_report", "match_not_observed", mode)
		return refused("match_not_observed", true), nil
	case !found:
		note("match_not_observed", matchID.String())
	case origin != tier:
		return refused("origin_not_supported", false), nil
	}

	if err := lockRewards(ctx, tx, p.PlayerID); err != nil {
		return ledger.MatchReportPlayerResult{}, err
	}

	apply := t.Enforce()
	lines := make([]*planLine, 0, len(p.Rewards))
	for _, r := range p.Rewards {
		rc, _ := set.Class(r.Class)
		lines = append(lines, &planLine{class: r.Class, rc: rc, requested: r.Count, count: r.Count})
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].class < lines[j].class })
	cut := func(pl *planLine, to int64, reason string) {
		if apply && to < pl.count {
			pl.count = to
			if pl.reason == "" {
				pl.reason = reason
			}
		}
	}

	if t.Configured() {
		// 1. the class must be listed for reporting, and within its count.
		for _, pl := range lines {
			tc, ok := t.Class(pl.class)
			switch {
			case !ok || tc.MaxPerMatch == 0:
				note("class_unlisted", pl.class)
				cut(pl, 0, "class_unlisted")
			case pl.count > tc.MaxPerMatch:
				note("class_count", pl.class)
				cut(pl, tc.MaxPerMatch, "class_count")
			}
		}
		// 2. at most match.max_classes distinct classes.
		if max := t.MaxClasses(); max > 0 {
			kept := 0
			for _, pl := range lines {
				if pl.count == 0 && apply {
					continue
				}
				kept++
				if kept > max {
					note("max_classes", pl.class)
					cut(pl, 0, "max_classes")
				}
			}
		}
		// 3. at most match.max_units of each capped unit, trimmed from the last class backwards.
		capped := map[string]bool{}
		for _, pl := range lines {
			for u := range classUnits(pl.rc, 1) {
				if t.UnitCap(u) > 0 {
					capped[u] = true
				}
			}
		}
		for _, u := range sortedKeys(capped) {
			total := int64(0)
			for _, pl := range lines {
				total += classUnits(pl.rc, pl.count)[u]
			}
			if total <= t.UnitCap(u) {
				continue
			}
			note("unit_cap", u)
			// Trim the smallest payouts first (pickups before a mission bundle), the last class name
			// first among equals, so the cheap, plentiful lines absorb an overflow.
			excess := total - t.UnitCap(u)
			order := append([]*planLine(nil), lines...)
			sort.SliceStable(order, func(i, j int) bool {
				pi, pj := classUnits(order[i].rc, 1)[u], classUnits(order[j].rc, 1)[u]
				if pi != pj {
					return pi < pj
				}
				return order[i].class > order[j].class
			})
			for _, pl := range order {
				if excess <= 0 || !apply {
					break
				}
				per := classUnits(pl.rc, 1)[u]
				if per == 0 || pl.count == 0 {
					continue
				}
				drop := (excess + per - 1) / per
				if drop > pl.count {
					drop = pl.count
				}
				cut(pl, pl.count-drop, "unit_cap")
				excess -= drop * per
			}
		}
		// 4. every budget of the dedicated tier, in line order so two lines cannot both take the
		// last unit.
		budgets := t.Budgets(tier)
		used := make([]int64, len(budgets))
		taken := make([]int64, len(budgets))
		for i, b := range budgets {
			if used[i], err = rewardUsed(ctx, tx, p.PlayerID, b); err != nil {
				return ledger.MatchReportPlayerResult{}, err
			}
			if b.Unit == "matches" && used[i]+1 > b.Amount {
				note(unitCheck(b.Unit), b.Unit)
				for _, pl := range lines {
					cut(pl, 0, "budget")
				}
			}
		}
		for _, pl := range lines {
			unitsOne := classUnits(pl.rc, 1)
			for i, b := range budgets {
				per := unitsOne[b.Unit]
				if per == 0 {
					continue
				}
				room := b.Amount - used[i] - taken[i]
				if room < 0 {
					room = 0
				}
				if pl.count*per > room {
					note(unitCheck(b.Unit), b.Unit)
					cut(pl, room/per, "budget")
				}
			}
			for i, b := range budgets {
				taken[i] += pl.count * unitsOne[b.Unit]
			}
		}
	}

	// 5. what the inventory can hold: a stack never overflows, a possession is never granted
	// twice, and a player never holds more copies of an instanced item than the rules allow
	// (design/33). A shortfall is a clamp, not a refusal of the whole player: the line is cut to
	// what fits, here, before anything of it is written, and says why in the answer.
	//
	// A line that grants copies needs their count locks, and the lock order (db.go) puts those
	// after every balance this report will touch and before its first plain row. So when any
	// line grants an instanced item, the balances of all surviving lines are locked first.
	inst := set.Instances()
	copies := map[string]int64{}
	{
		var currencies, instanced []string
		for _, pl := range lines {
			if pl.count == 0 {
				continue
			}
			for _, g := range pl.rc.Grants {
				switch {
				case g.IsCurrency():
					currencies = append(currencies, g.Currency)
				case inst.Instanced(g.Item):
					instanced = append(instanced, g.Item)
				}
			}
		}
		if len(instanced) > 0 {
			if err := lockPayoutBalances(ctx, tx, p.PlayerID, currencies); err != nil {
				return ledger.MatchReportPlayerResult{}, err
			}
			sort.Strings(instanced)
			for _, item := range instanced {
				if _, done := copies[item]; done {
					continue
				}
				if copies[item], err = lockInstanceCount(ctx, tx, p.PlayerID, item); err != nil {
					return ledger.MatchReportPlayerResult{}, err
				}
			}
		}
	}
	planned := map[string]int64{}
	for _, pl := range lines {
		if pl.count == 0 {
			continue
		}
		for _, g := range pl.rc.Grants {
			if g.IsCurrency() {
				continue
			}
			item, _ := set.Item(g.Item)
			if inst.Instanced(g.Item) {
				// Every unit is a new copy. What does not fit is withheld and becomes nothing:
				// the rules declare no fallback for a copy that was never made.
				room := inst.MaxPerItem() - copies[g.Item] - planned[g.Item]
				if room < 0 {
					room = 0
				}
				if pl.count*g.Amount > room {
					pl.count, pl.reason = room/g.Amount, firstNonEmpty(pl.reason, "instance_limit")
					l.recordInstance(rollOpGrant, "refused")
				}
				planned[g.Item] += pl.count * g.Amount
				continue
			}
			if !item.Stackable {
				if pl.count > 1 {
					pl.count, pl.reason = 1, firstNonEmpty(pl.reason, "unique_item")
				}
				continue
			}
			if item.MaxStack == 0 {
				continue
			}
			held, err := heldQty(ctx, tx, p.PlayerID, g.Item)
			if err != nil {
				return ledger.MatchReportPlayerResult{}, err
			}
			room := item.MaxStack - held - planned[g.Item]
			if room < 0 {
				room = 0
			}
			if pl.count*g.Amount > room {
				pl.count, pl.reason = room/g.Amount, firstNonEmpty(pl.reason, "stack_full")
			}
			planned[g.Item] += pl.count * g.Amount
		}
	}

	// 6. pay each surviving line through the one payout every path shares.
	res := ledger.MatchReportPlayerResult{PlayerID: p.PlayerID, Status: ledger.ReportApplied, Hash: hash}
	balances := map[string]int64{}
	itemTotals := map[string]*ledger.ItemMove{}
	dupTotals := map[string]*ledger.ItemMove{}
	paidUnits := map[string]int64{}
	paidAny := false
	for _, pl := range lines {
		line := ledger.MatchReportLineResult{Class: pl.class, Requested: pl.requested, Reason: pl.reason}
		if pl.count > 0 {
			scaled := rules.RewardClass{Name: pl.class, Grants: make([]rules.Granted, len(pl.rc.Grants))}
			for i, g := range pl.rc.Grants {
				scaled.Grants[i] = rules.Granted{Currency: g.Currency, Item: g.Item, Amount: g.Amount * pl.count}
			}
			paid, err := l.payout(ctx, tx, set, ledger.GrantRequest{
				PlayerID: p.PlayerID, Key: key, Op: ledger.OpMatchReport, Reason: "match_reward", Ref: key,
				Class: pl.class, MatchID: matchID,
			}, scaled)
			switch {
			case errors.Is(err, ledger.ErrBudgetExceeded):
				// A money ceiling (T3). payout checks it before it writes an entry, so the line left
				// nothing behind and the rest of the report can still be paid.
				line.Reason = firstNonEmpty(line.Reason, "money_ceiling")
				pl.count = 0
			case err != nil:
				return ledger.MatchReportPlayerResult{}, err
			default:
				paidAny = true
				for _, b := range paid.Balances {
					balances[b.Currency] = b.Balance
				}
				for _, m := range paid.Items {
					addMove(itemTotals, m)
				}
				for _, m := range paid.Duplicates {
					addMove(dupTotals, m)
				}
				res.Instances = append(res.Instances, paid.Instances...)
				for u, n := range classUnits(pl.rc, pl.count) {
					paidUnits[u] += n
				}
			}
		}
		line.Paid = pl.count
		switch {
		case pl.count == line.Requested:
			line.Outcome = ledger.LinePaid
		case pl.count == 0:
			line.Outcome = ledger.LineDropped
		default:
			line.Outcome = ledger.LineClamped
		}
		res.Rewards = append(res.Rewards, line)
	}
	if paidAny {
		paidUnits["matches"] = 1
	}
	if t.Configured() {
		if err := recordRewards(ctx, tx, t, p.PlayerID, tier, "match:"+key, paidUnits); err != nil {
			return ledger.MatchReportPlayerResult{}, err
		}
	}

	res.Violations = violations
	for _, c := range sortedKeys(mapKeys(balances)) {
		res.Balances = append(res.Balances, ledger.Balance{Currency: c, Balance: balances[c]})
	}
	res.Items, res.Duplicates = flattenMoves(itemTotals), flattenMoves(dupTotals)

	requested, _ := json.Marshal(p.ReportedLines())
	paidJSON, _ := json.Marshal(res.Rewards)
	if _, err := tx.Exec(ctx, `
		INSERT INTO match_report (match_id, player_id, tier, mode, request_hash, requested, paid, violations)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6::jsonb, $7::jsonb, $8)`,
		matchID.String(), p.PlayerID.String(), tier, mode, hash, string(requested), string(paidJSON),
		nonNil(violations)); err != nil {
		return ledger.MatchReportPlayerResult{}, fmt.Errorf("record match report: %w", err)
	}
	if err := storeResult(ctx, tx, p.PlayerID, key, res); err != nil {
		return ledger.MatchReportPlayerResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.MatchReportPlayerResult{}, fmt.Errorf("commit: %w", err)
	}
	l.rec.Grant("applied")
	return res, nil
}

// originOf asks the match oracle where the player's match was hosted. An oracle that only answers
// Observed is read as dedicated, which every match was before the origin column existed.
func (l *Ledger) originOf(ctx context.Context, q Querier, matchID, playerID uuid.UUID) (string, bool, error) {
	if o, ok := l.claims.(OriginOracle); ok {
		origin, found, err := o.Origin(ctx, q, matchID, playerID)
		if err != nil {
			return "", false, fmt.Errorf("match claim: %w", err)
		}
		return origin, found, nil
	}
	observed, err := l.claims.Observed(ctx, q, matchID, playerID)
	if err != nil {
		return "", false, fmt.Errorf("match claim: %w", err)
	}
	return ledger.TierDedicated, observed, nil
}

// heldQty is how many of a stackable item the player holds now.
func heldQty(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, item string) (int64, error) {
	var held int64
	err := tx.QueryRow(ctx, `
		SELECT qty FROM inventory_item WHERE player_id = $1::uuid AND item_id = $2 AND unique_ref = ''`,
		playerID.String(), item).Scan(&held)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read held %s: %w", item, err)
	}
	return held, nil
}

// lockPayoutBalances creates, when needed, and locks the player's and the faucet's balance rows in
// each currency, exactly as a payout of those currencies would, so that a transaction about to
// pay several classes holds every balance before it takes anything later in the lock order.
func lockPayoutBalances(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, currencies []string) error {
	sorted := append([]string(nil), currencies...)
	sort.Strings(sorted)
	var ids []uuid.UUID
	for i, c := range sorted {
		if i > 0 && sorted[i-1] == c {
			continue
		}
		player, err := ensureAccount(ctx, tx, ledger.OwnerPlayer, playerID, c)
		if err != nil {
			return err
		}
		counter, err := ensureAccount(ctx, tx, ledger.OwnerFaucet, faucetOwner, c)
		if err != nil {
			return err
		}
		for _, id := range []uuid.UUID{player, counter} {
			if err := ensureBalance(ctx, tx, id); err != nil {
				return err
			}
		}
		ids = append(ids, player, counter)
	}
	_, err := lockBalances(ctx, tx, ids)
	return err
}

func addMove(into map[string]*ledger.ItemMove, m ledger.ItemMove) {
	if cur, ok := into[m.Item]; ok {
		cur.Qty += m.Qty
		cur.Total = m.Total
		return
	}
	c := m
	into[m.Item] = &c
}

func flattenMoves(m map[string]*ledger.ItemMove) []ledger.ItemMove {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]ledger.ItemMove, 0, len(keys))
	for _, k := range keys {
		out = append(out, *m[k])
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func mapKeys(m map[string]int64) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
