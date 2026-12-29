package store

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// Roll draws from a gacha pool. The pool is data: its price, its entries, its pity rule and what
// a duplicate becomes are all read from the rules the economy owns, so "only items of one kind" is a
// statement about a pool's contents rather than a rule in this code.
//
// The whole roll is one transaction: the price, every item, the pity counter and the record of
// what came out. A draw that would overflow a stack refuses the entire roll, which is the honest
// answer — a ten-pull is one purchase, not ten.
//
// The duplicate decision is made per draw against what the player owns *as this roll proceeds*,
// so a ten-pull that lands on the same already-owned skin twice reports two duplicates rather
// than granting it once and then silently failing on the second.
//
// An instanced item (design/33) is never a duplicate: each draw of one is a new copy, rolled and
// returned on the draw, and the pool's duplicate policy is not consulted for it. What bounds it is
// `instances.max_per_item`, and that is decided before the draw rather than by it: a pool is not
// rolled while the player could not hold `count` more copies of every instanced item it can drop.
// Refusing only the draws that land on a full item would refund exactly the rolls a player did
// not want, which is a free reroll.
func (l *Ledger) Roll(ctx context.Context, req ledger.RollRequest) (ledger.RollResult, error) {
	if err := req.Validate(); err != nil {
		return ledger.RollResult{}, err
	}
	set := l.cur()
	var pool rules.Pool
	if req.PoolID != "" {
		// Resolved before the transaction: a pool that does not exist, or a count it does not sell,
		// has nothing to replay.
		var err error
		if pool, err = l.rollPool(set, req); err != nil {
			return ledger.RollResult{}, err
		}
	}
	if err := l.spendHooks(ctx, set, req, pool); err != nil {
		return ledger.RollResult{}, err
	}

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.RollResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpRoll)
	if err != nil {
		return ledger.RollResult{}, err
	}
	if replay {
		var res ledger.RollResult
		if err := unmarshalStored(stored, &res); err != nil {
			return ledger.RollResult{}, err
		}
		res.Replayed = true
		return res, nil
	}

	now := l.now()
	if req.PoolID == "" {
		// A roll by payment resolves its pool only after the replay check, so a replayed key still
		// answers with what it stored even if the matching pool has closed since.
		payment := make([]rules.Granted, 0, len(req.Payment))
		for _, e := range req.Payment {
			payment = append(payment, rules.Granted{Currency: e.Currency, Item: e.Item, Amount: e.Amount})
		}
		matched, ok := set.PoolForPayment(payment, now)
		if !ok {
			return ledger.RollResult{}, ledger.ErrNoMatch
		}
		pool = matched
		req.PoolID = pool.ID
		if err := l.checkCount(pool, req); err != nil {
			return ledger.RollResult{}, err
		}
	}
	if !pool.Window.OpenAt(now) {
		return ledger.RollResult{}, fmt.Errorf("%w: %q", ledger.ErrPoolClosed, req.PoolID)
	}

	// The copy limit, before anything is charged. This read takes no lock, so it answers the
	// ordinary case without touching a balance; the same check is made again below under the
	// count lock, where a concurrent roll can no longer change the answer.
	instanced := instancedEntries(set, pool)
	if err := checkInstanceRoom(ctx, tx, set, req.PlayerID, instanced, req.Count, false); err != nil {
		l.recordInstance(rollOpGrant, "refused")
		return ledger.RollResult{}, err
	}

	// Currencies first, then items: the balance locks come before the item locks, the order a
	// purchase and a consume take them in, so two calls touching one balance and one item cannot
	// deadlock. A refusal in either returns here and the transaction rolls back whole, which also
	// releases the idempotency key.
	spent := ledger.Result{}
	price := pool.PriceOf(req.Count) // already for the whole purchase: scaled below by 1
	if costs := scaleCosts(price, 1); len(costs) > 0 {
		var err error
		if spent, err = l.spend(ctx, tx, req.PlayerID, req.Key, "gacha_roll", req.PoolID, costs); err != nil {
			return ledger.RollResult{}, err
		}
	}
	// The copy limit again, now under each item's count lock: after the balances and before the
	// first plain row, which is the one lock order every path keeps (db.go). It is still before
	// the first draw, so what is refused does not depend on what would have come out, and a
	// refusal rolls the charge back with everything else.
	if err := checkInstanceRoom(ctx, tx, set, req.PlayerID, instanced, req.Count, true); err != nil {
		l.recordInstance(rollOpGrant, "refused")
		return ledger.RollResult{}, err
	}
	inst := set.Instances()

	consumed := make([]ledger.ItemMove, 0)
	for _, c := range price { // Costs are sorted, so item locks are taken in id order.
		if c.Item == "" {
			continue
		}
		move, err := consumeItem(ctx, tx, req.PlayerID, c.Item, c.Amount, "gacha_roll", req.PoolID)
		if err != nil {
			return ledger.RollResult{}, err
		}
		consumed = append(consumed, move)
	}

	misses, err := lockPity(ctx, tx, req.PlayerID, req.PoolID)
	if err != nil {
		return ledger.RollResult{}, err
	}
	owned, err := ownedItems(ctx, tx, req.PlayerID)
	if err != nil {
		return ledger.RollResult{}, err
	}

	draws := make([]ledger.Draw, 0, req.Count)
	toGrant := map[string]int64{}
	order := make([]string, 0, req.Count)
	converted := map[string]int64{} // duplicate currency conversions, summed

	for i := int64(0); i < req.Count; i++ {
		entry, fromPity, err := l.pick(pool, misses)
		if err != nil {
			return ledger.RollResult{}, err
		}
		draw := ledger.Draw{Item: entry.Item, Rarity: entry.Rarity, FromPity: fromPity}
		meta, _ := set.Item(entry.Item)

		if !meta.Stackable && owned[entry.Item] && !inst.Instanced(entry.Item) {
			draw.Duplicate = true
			// A draw pity forced is not rerolled: the player earned that rarity, and a reroll
			// would replace it with an ordinary draw and leave the pity counter climbing.
			if pool.Duplicates.Policy == rules.DuplicateReroll && !fromPity {
				// A reroll is a second chance at something the player does not have, bounded by
				// the pool's attempts so an all-owned pool cannot loop for ever.
				for attempt := int64(0); attempt < pool.Duplicates.Attempts; attempt++ {
					again, _, err := l.pick(pool, 0)
					if err != nil {
						return ledger.RollResult{}, err
					}
					againMeta, _ := set.Item(again.Item)
					if againMeta.Stackable || !owned[again.Item] || inst.Instanced(again.Item) {
						draw = ledger.Draw{Item: again.Item, Rarity: again.Rarity, Duplicate: false}
						entry = again
						meta = againMeta
						break
					}
				}
			}
			if draw.Duplicate && pool.Duplicates.Pays() {
				draw.PaidCurrency = pool.Duplicates.Currency
				draw.PaidAmount = pool.Duplicates.Amount
				converted[pool.Duplicates.Currency] += pool.Duplicates.Amount
			}
			if draw.Duplicate && pool.Duplicates.Policy == rules.DuplicateCopyCurrency {
				// Provisional: fitCopies, below, takes it back if the copy's stack has no room.
				draw.CopyItem = pool.Duplicates.CopyItemFor(entry.Item)
			}
		}

		if !draw.Duplicate || (!meta.Stackable && !owned[entry.Item]) {
			if _, seen := toGrant[draw.Item]; !seen {
				order = append(order, draw.Item)
			}
			toGrant[draw.Item]++
			if !meta.Stackable {
				owned[draw.Item] = true
			}
		}

		draws = append(draws, draw)
		if pool.Pity.After > 0 {
			if pool.Pity.Hits(draw.Rarity) {
				misses = 0
			} else {
				misses++
			}
		}
	}

	if pool.Duplicates.Policy == rules.DuplicateCopyCurrency {
		// The copies go out through the same grant as the draws, so they share its locks, its
		// item journal and the roll's idempotency key: a replay answers them from the stored
		// result and grants nothing twice.
		if order, err = l.addCopies(ctx, tx, req.PlayerID, set, draws, toGrant, order); err != nil {
			return ledger.RollResult{}, err
		}
	}

	sort.Strings(order)
	legs := make([]itemLeg, 0, len(order))
	for _, item := range order {
		legs = append(legs, itemLeg{item: item, qty: toGrant[item]})
	}
	applied, _, made, err := l.grantItems(ctx, tx, req.PlayerID, legs, "gacha_roll", req.PoolID, set)
	if err != nil {
		return ledger.RollResult{}, err
	}
	// Each draw of an instanced item gets the copy it created: the copies of one item come back
	// in the order they were made, which is the order of that item's draws.
	next := map[string]int{}
	byItem := map[string][]ledger.Instance{}
	for _, c := range made {
		byItem[c.Item] = append(byItem[c.Item], c)
	}
	for i := range draws {
		copies := byItem[draws[i].Item]
		if n := next[draws[i].Item]; n < len(copies) {
			draws[i].Instance = &ledger.InstanceRef{UniqueRef: copies[n].UniqueRef, Attrs: copies[n].Attrs}
			next[draws[i].Item] = n + 1
		}
	}

	// A duplicate that converts is a faucet movement: the player is credited and the faucet
	// debited, in the same transaction as the roll. It is not capped by a faucet ceiling — the
	// roll was paid for, and the conversion is what the drop was worth.
	balances := append(make([]ledger.Balance, 0, len(spent.Balances)), spent.Balances...)
	entries := append(make([]ledger.Entry, 0, len(spent.Entries)), spent.Entries...)
	if len(converted) > 0 {
		currencies := make([]string, 0, len(converted))
		for c := range converted {
			currencies = append(currencies, c)
		}
		sort.Strings(currencies)
		grants := make([]rules.Granted, 0, len(currencies))
		for _, c := range currencies {
			grants = append(grants, rules.Granted{Currency: c, Amount: converted[c]})
		}
		class := rules.RewardClass{Name: "gacha.duplicate", Grants: grants}
		paid, err := l.payout(ctx, tx, set, ledger.GrantRequest{
			PlayerID: req.PlayerID,
			Key:      req.Key,
			Op:       ledger.OpRoll,
			Reason:   "gacha_duplicate",
			Ref:      req.PoolID,
			Class:    class.Name,
		}, class)
		switch {
		case errors.Is(err, ledger.ErrBudgetExceeded):
			// The player has taken as much of that currency as the ceiling allows today. The
			// conversion is refused, but the roll itself must not be: rolling the whole transaction
			// back would refund the pull, hand the player a free reroll and leave the pity counter
			// where it was, so a capped player could retry until the drop they wanted.
			for i := range draws {
				if draws[i].PaidAmount > 0 {
					draws[i].PaidCurrency, draws[i].PaidAmount = "", 0
				}
			}
			l.rec.Insufficient("duplicate")
		case err != nil:
			return ledger.RollResult{}, err
		default:
			entries = append(entries, paid.Entries...)
			balances = mergeBalances(balances, paid.Balances)
		}
	}

	if err := setPity(ctx, tx, req.PlayerID, req.PoolID, misses); err != nil {
		return ledger.RollResult{}, err
	}

	res := ledger.RollResult{
		PlayerID: req.PlayerID,
		PoolID:   req.PoolID,
		Release:  set.Release(),
		Count:    req.Count,
		Draws:    draws,
		Balances: balances,
		Entries:  entries,
		Items:    applied,
		Consumed: nonEmptyMoves(consumed),
		Pity:     misses,
	}
	// A duplicate that pays nothing still appears in Draws, so gacha_roll.results is the full
	// story of what came out rather than only what was kept.

	results, err := marshalDraws(draws)
	if err != nil {
		return ledger.RollResult{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO gacha_roll (id, player_id, pool_id, count, release, results)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6::jsonb)`,
		uuid.New().String(), req.PlayerID.String(), req.PoolID, req.Count, set.Release(), results); err != nil {
		return ledger.RollResult{}, fmt.Errorf("record roll: %w", err)
	}

	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.RollResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.RollResult{}, fmt.Errorf("commit: %w", err)
	}
	for range res.Entries {
		l.rec.EntryAppended(ledger.OpRoll)
	}
	return res, nil
}

// rollPool resolves a roll that names its pool by id, and checks the pool sells that many draws.
func (l *Ledger) rollPool(set *rules.Set, req ledger.RollRequest) (rules.Pool, error) {
	pool, ok := set.Pool(req.PoolID)
	if !ok {
		return rules.Pool{}, fmt.Errorf("%w: %q", ledger.ErrUnknownPool, req.PoolID)
	}
	if err := l.checkCount(pool, req); err != nil {
		return rules.Pool{}, err
	}
	return pool, nil
}

// checkCount: the pool, not the request, decides whether a count above its maximum is on offer;
// it is exactly when the pool declared that bundle and no other size.
func (l *Ledger) checkCount(pool rules.Pool, req ledger.RollRequest) error {
	if !pool.AllowsCount(req.Count, ledger.DefaultMaxRollCount) {
		return fmt.Errorf("%w: pool %q does not sell %d draws in one purchase",
			ledger.ErrInvalidRequest, pool.ID, req.Count)
	}
	return nil
}

// addCopies folds the copies a copy_currency roll's duplicates earned into the roll's item grant,
// and returns order with any copy item it added.
//
// A copy item may declare a max_stack. A copy that would overflow it is not granted — the draw's
// CopyItem is cleared and the currency is still paid — rather than refusing the roll: the roll was
// paid for, and a full stack of copies is the one state in which a player would otherwise be
// unable to pull at all. The room is read without a lock; a concurrent grant that fills the stack
// in between makes grantItems refuse the roll whole, which costs a retry and never money.
func (l *Ledger) addCopies(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, set *rules.Set,
	draws []ledger.Draw, toGrant map[string]int64, order []string) ([]string, error) {
	wanted := make([]string, 0)
	seen := map[string]bool{}
	for _, d := range draws {
		if d.CopyItem != "" && !seen[d.CopyItem] {
			seen[d.CopyItem] = true
			wanted = append(wanted, d.CopyItem)
		}
	}
	if len(wanted) == 0 {
		return order, nil
	}
	held, err := heldQuantities(ctx, tx, playerID, wanted)
	if err != nil {
		return nil, err
	}
	room := map[string]int64{}
	for _, item := range wanted {
		meta, _ := set.Item(item)
		if meta.MaxStack <= 0 {
			continue // no cap
		}
		// toGrant already holds whatever the draws themselves drop of this item.
		room[item] = max(0, meta.MaxStack-held[item]-toGrant[item])
	}
	copies, dropped := fitCopies(draws, room)
	for range dropped {
		l.rec.Insufficient("duplicate_copy")
	}
	for item, n := range copies {
		if _, already := toGrant[item]; !already {
			order = append(order, item)
		}
		toGrant[item] += n
	}
	return order, nil
}

// fitCopies counts the copies the draws earned, per item, within room: room[item] is how many more
// the player's stack can take, and an item absent from room has no cap. Draws are honoured in order
// and a copy past the room has its CopyItem cleared, so the result says exactly what was granted.
// It returns the copies to grant and how many were turned away.
func fitCopies(draws []ledger.Draw, room map[string]int64) (map[string]int64, int) {
	out := map[string]int64{}
	dropped := 0
	for i := range draws {
		item := draws[i].CopyItem
		if item == "" {
			continue
		}
		if r, capped := room[item]; capped && out[item] >= r {
			draws[i].CopyItem = ""
			dropped++
			continue
		}
		out[item]++
	}
	return out, dropped
}

// heldQuantities reads what the player holds of each item, 0 for one they hold none of.
func heldQuantities(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, items []string) (map[string]int64, error) {
	rows, err := tx.Query(ctx, `
		SELECT item_id, qty FROM inventory_item
		WHERE player_id = $1::uuid AND item_id = ANY($2) AND unique_ref = ''`, playerID.String(), items)
	if err != nil {
		return nil, fmt.Errorf("read copies: %w", err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var item string
		var qty int64
		if err := rows.Scan(&item, &qty); err != nil {
			return nil, fmt.Errorf("scan copies: %w", err)
		}
		out[item] = qty
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read copies: %w", err)
	}
	return out, nil
}

// nonEmptyMoves returns nil for an empty list so the field is omitted from the result.
func nonEmptyMoves(m []ledger.ItemMove) []ledger.ItemMove {
	if len(m) == 0 {
		return nil
	}
	return m
}

// pick draws one entry from a pool, honouring pity. `misses` is the number of consecutive draws
// that have dropped nothing of the pool's pity rarities: at or past the threshold, the draw is
// restricted to those rarities and reported as forced.
func (l *Ledger) pick(pool rules.Pool, misses int64) (rules.Entry, bool, error) {
	candidates := pool.Entries
	forced := false
	if pool.Pity.After > 0 && misses >= pool.Pity.After {
		if rare := pool.EntriesOfRarities(pool.Pity.Targets()); len(rare) > 0 {
			candidates = rare
			forced = true
		}
	}
	total := int64(0)
	for _, e := range candidates {
		total += e.Weight
	}
	if total <= 0 {
		return rules.Entry{}, false, fmt.Errorf("pool %s has no weight to draw from", pool.ID)
	}
	idx := l.draw(total)
	if idx < 0 {
		return rules.Entry{}, false, fmt.Errorf("the random source failed; refusing to draw")
	}
	for _, e := range candidates {
		if idx < e.Weight {
			return e, forced, nil
		}
		idx -= e.Weight
	}
	return candidates[len(candidates)-1], forced, nil
}

// lockPity reads (and locks) the pity row for a player and pool, creating it at zero on first
// use. The DO UPDATE is what takes the lock; `updated_at` is not the point of it.
func lockPity(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, poolID string) (int64, error) {
	var misses int64
	err := tx.QueryRow(ctx, `
		INSERT INTO gacha_pity (player_id, pool_id, misses) VALUES ($1::uuid, $2, 0)
		ON CONFLICT (player_id, pool_id) DO UPDATE SET updated_at = now()
		RETURNING misses`, playerID.String(), poolID).Scan(&misses)
	if err != nil {
		return 0, fmt.Errorf("read pity: %w", err)
	}
	return misses, nil
}

// setPity writes the pity counter back.
func setPity(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, poolID string, misses int64) error {
	if _, err := tx.Exec(ctx, `
		UPDATE gacha_pity SET misses = $3, updated_at = now()
		WHERE player_id = $1::uuid AND pool_id = $2`, playerID.String(), poolID, misses); err != nil {
		return fmt.Errorf("write pity: %w", err)
	}
	return nil
}

// ownedItems is the set of item ids the player holds, read once per roll so the duplicate
// decision does not become one query per draw.
func ownedItems(ctx context.Context, tx pgx.Tx, playerID uuid.UUID) (map[string]bool, error) {
	rows, err := tx.Query(ctx, `
		SELECT item_id FROM inventory_item WHERE player_id = $1::uuid AND qty > 0`, playerID.String())
	if err != nil {
		return nil, fmt.Errorf("read inventory: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var item string
		if err := rows.Scan(&item); err != nil {
			return nil, fmt.Errorf("scan inventory: %w", err)
		}
		out[item] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read inventory: %w", err)
	}
	return out, nil
}

// PityFor reports a player's pity counter for every pool they have rolled, so the player route
// can show "guaranteed in N more draws" without a query per pool.
//
// It is also the record of which pools a player has discovered: lockPity creates the row inside
// the roll transaction, for every pool whether or not it has pity, and nothing deletes it, so a
// pool is in this map exactly when the player has completed a roll of it.
func (l *Ledger) PityFor(ctx context.Context, playerID uuid.UUID) (map[string]int64, error) {
	rows, err := l.db.Pool.Query(ctx, `
		SELECT pool_id, misses FROM gacha_pity WHERE player_id = $1::uuid`, playerID.String())
	if err != nil {
		return nil, fmt.Errorf("read pity: %w", err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var pool string
		var misses int64
		if err := rows.Scan(&pool, &misses); err != nil {
			return nil, fmt.Errorf("scan pity: %w", err)
		}
		out[pool] = misses
	}
	return out, rows.Err()
}

// mergeBalances folds a later balance for the same currency over an earlier one, keeping the
// order the earlier list had.
func mergeBalances(base, added []ledger.Balance) []ledger.Balance {
	index := make(map[string]int, len(base))
	for i, b := range base {
		index[b.Currency] = i
	}
	for _, b := range added {
		if i, ok := index[b.Currency]; ok {
			base[i] = b
			continue
		}
		index[b.Currency] = len(base)
		base = append(base, b)
	}
	return base
}

// marshalDraws encodes a roll's draws for gacha_roll.results.
func marshalDraws(draws []ledger.Draw) (string, error) {
	raw, err := jsonMarshal(draws)
	if err != nil {
		return "", fmt.Errorf("encode draws: %w", err)
	}
	return raw, nil
}
