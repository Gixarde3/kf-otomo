package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/instances"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// The item journal: the movements a player's inventory is the sum of.
//
// It mirrors the money ledger on purpose — append-only events plus a state table they explain —
// because the two answer the same two questions: what does this player hold, and how did they
// come to hold it. A purchase, a roll, a reward and a consume all write here through the same
// three functions, so there is one implementation of "an item moved".

// itemLeg is one item and how many of it to move.
type itemLeg struct {
	item string
	qty  int64
}

// granted is one item's outcome in a grant: what moved, whether it was already owned, and — for
// an instanced item — the copies the grant created.
type granted struct {
	move      ledger.ItemMove
	duplicate bool
	instances []ledger.Instance
}

// ItemOwned is one row of a player's inventory as the player route reports it.
//
// Attrs is additive: it is the state a game set on this possession (a level, a counter, when it is
// next usable), and it is always present as an object — `{}` for an item no game has touched, so a
// client can read it without a nil check and an older client that ignores it is unaffected.
//
// UniqueRef is "" for a plain row, which is every stack and every ordinary possession. A copy of
// an instanced item (design/33) is its own row with its own ref, so one item id may appear on
// several rows, and Attrs is then that copy's rolled state.
type ItemOwned struct {
	Item       string      `json:"item"`
	UniqueRef  string      `json:"unique_ref"`
	Qty        int64       `json:"qty"`
	Stackable  bool        `json:"stackable"`
	Attrs      attrs.Attrs `json:"attrs"`
	AcquiredAt time.Time   `json:"acquired_at"`
	UpdatedAt  time.Time   `json:"updated_at"`
}

// Inventory lists what a player owns, sorted by item id and then by unique_ref, so two calls
// answer the same bytes.
//
// Stackability comes from the current rules rather than the row: an item that became a
// possession after the player was granted a stack of it reports as it is *now*, which is what a
// client needs to render it, while the quantity is what the player actually holds.
func (l *Ledger) Inventory(ctx context.Context, playerID uuid.UUID) ([]ItemOwned, error) {
	set := l.cur()
	rows, err := l.db.Pool.Query(ctx, `
		SELECT item_id, unique_ref, qty, COALESCE(attrs, '{}'::jsonb), acquired_at, updated_at
		FROM inventory_item
		WHERE player_id = $1::uuid AND qty > 0
		ORDER BY item_id, unique_ref`, playerID.String())
	if err != nil {
		return nil, fmt.Errorf("read inventory: %w", err)
	}
	defer rows.Close()

	out := make([]ItemOwned, 0, 16)
	for rows.Next() {
		var it ItemOwned
		var raw []byte
		if err := rows.Scan(&it.Item, &it.UniqueRef, &it.Qty, &raw, &it.AcquiredAt, &it.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan inventory: %w", err)
		}
		decoded, err := attrs.Decode(raw)
		if err != nil {
			return nil, fmt.Errorf("scan attrs for %s: %w", it.Item, err)
		}
		it.Attrs = set.ItemAttrs().Present(decoded)
		entry, _ := set.Item(it.Item)
		it.Stackable = entry.Stackable
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read inventory: %w", err)
	}
	return out, nil
}

// Owns reports whether a player holds an item, which is the one ownership question another
// service asks: chat, for the item a message carries as an attachment.
//
// It is a query and not a read of Inventory because the answer is a boolean, and because the
// caller is on a send's hot path: a possession is consumed whole and a stack's row is deleted
// when it reaches zero (consumeItem), so ownership is one row's existence. The `qty > 0` is the
// same predicate Inventory applies, stated here so the two reads of "holds it" cannot drift.
//
// An item id the catalogue does not know is `false`, not an error. Nothing is held under a name
// the rules never declared, and a caller that asked before checking its own document learns
// "not owned" rather than a 500.
func (l *Ledger) Owns(ctx context.Context, playerID uuid.UUID, itemID string) (bool, error) {
	if itemID == "" {
		return false, nil
	}
	var owned bool
	if err := l.db.Pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM inventory_item
			WHERE player_id = $1::uuid AND item_id = $2 AND qty > 0
		)`, playerID.String(), itemID).Scan(&owned); err != nil {
		return false, fmt.Errorf("read ownership of %s: %w", itemID, err)
	}
	return owned, nil
}

// The limits OwnedItems keeps its answer inside. They are the Allocator's limits on the roster it
// signs (services/allocator/internal/api/roster.go), restated here because a roster that breaks
// any of them is refused there whole, and the match it belongs to then has no roster at all:
// at most 128 entries per member, at most 128 characters per entry, and at most 256 KiB for the
// request body that carries every member's list.
const (
	ownedMaxEntries     = 128
	ownedMaxEntryLength = instances.MaxDescriptorLength
	// ownedBudgetBytes is what all the lists of one answer may weigh together, counted as the
	// JSON they become (each entry, its two quotes and a comma). It is three quarters of the
	// Allocator's 256 KiB: the rest is for the members' ids and display names (up to 64 runes
	// each, so at most about 26 KiB for 64 members) and a margin of about 38 KiB.
	ownedBudgetBytes = 192 << 10
	// OwnedOmittedPrefix starts the entry that says descriptors were left out of a player's list.
	// It is upper-case, which no item id is, so it cannot be mistaken for an item or a copy.
	OwnedOmittedPrefix = "OMITTED:"
)

// OwnedList is what OwnedItems answers.
type OwnedList struct {
	// Players is, for each player asked about, the list a roster carries.
	Players map[string][]string
	// Omitted counts, per player, the copies whose descriptor was left out to keep the answer
	// inside the roster's limits. A player with none is absent.
	Omitted map[string]int
}

// OwnedItems lists, for each player, the item ids they hold (qty > 0) that start with prefix,
// in item-id order, each id once however many rows hold it. A player who holds none is present
// with an empty list. It is the batch read behind a peer-hosted match's signed roster
// (docs/p2p-wire-contract.md §3.4): the host lets a player use exactly the items the roster
// lists, so the list is read once, here, rather than trusted from the host or the player.
func (l *Ledger) OwnedItems(ctx context.Context, playerIDs []uuid.UUID, prefix string) (map[string][]string, error) {
	list, err := l.OwnedList(ctx, playerIDs, prefix)
	return list.Players, err
}

// OwnedList is OwnedItems with the count of what was left out.
//
// After the id of an instanced item (design/33) come that player's copies of it, one descriptor
// string each, in unique_ref order: "<item_id>:<unique_ref>:<level>.<kind>.<value>…". The roster
// signs them like any other entry, so a host reads a copy's rolled attributes from a document the
// platform signed rather than from the player who claims them.
//
// The answer is kept inside the roster's limits, and never silently. Every player gets the same
// share of the byte budget, so the more players a match has the less each list may weigh. Ids are
// never left out. A descriptor that does not fit the player's share, or the 128 entries, is left
// out; the player's list then ends with one entry "OMITTED:<n>", which the roster signs and the
// host sees, and Omitted says the same to the caller. A copy that was left out is simply not in
// the roster: the host treats the item as held without that copy. Rules whose full collection
// could not fit 128 entries are refused at load, so with few players nothing is ever left out.
func (l *Ledger) OwnedList(ctx context.Context, playerIDs []uuid.UUID, prefix string) (OwnedList, error) {
	out := OwnedList{Players: make(map[string][]string, len(playerIDs)), Omitted: map[string]int{}}
	if len(playerIDs) == 0 {
		return out, nil
	}
	ids := make([]string, len(playerIDs))
	for i, id := range playerIDs {
		ids[i] = id.String()
		out.Players[ids[i]] = []string{}
	}
	inst := l.cur().Instances()
	// starts_with keeps the prefix literal: a LIKE pattern would read % and _ in it.
	rows, err := l.db.Pool.Query(ctx, `
		SELECT player_id::text, item_id, unique_ref, COALESCE(attrs, '{}'::jsonb) FROM inventory_item
		WHERE player_id = ANY($1::uuid[]) AND qty > 0 AND starts_with(item_id, $2)
		ORDER BY player_id, item_id, unique_ref`, ids, prefix)
	if err != nil {
		return out, fmt.Errorf("read owned items: %w", err)
	}
	defer rows.Close()

	type held struct {
		items       []string
		descriptors map[string][]string
		tooLong     int
	}
	byPlayer := make(map[string]*held, len(ids))
	for rows.Next() {
		var pid, item, uniqueRef string
		var raw []byte
		if err := rows.Scan(&pid, &item, &uniqueRef, &raw); err != nil {
			return out, fmt.Errorf("read owned items: %w", err)
		}
		h := byPlayer[pid]
		if h == nil {
			h = &held{descriptors: map[string][]string{}}
			byPlayer[pid] = h
		}
		if n := len(h.items); n == 0 || h.items[n-1] != item {
			h.items = append(h.items, item)
		}
		if uniqueRef == "" || !inst.Instanced(item) {
			continue
		}
		decoded, err := attrs.Decode(raw)
		if err != nil {
			return out, fmt.Errorf("read attrs of %s: %w", item, err)
		}
		if d := inst.Descriptor(item, uniqueRef, decoded); len(d) <= ownedMaxEntryLength {
			h.descriptors[item] = append(h.descriptors[item], d)
		} else {
			h.tooLong++
		}
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("read owned items: %w", err)
	}

	// Each entry weighs its characters, two quotes and a comma in the roster's JSON.
	const perEntry = 3
	share := ownedBudgetBytes / len(ids)
	// What the marker itself may need, kept back so that saying "left out" never pushes a list
	// past its share: "OMITTED:" and a count of up to ten digits.
	const markerRoom = len(OwnedOmittedPrefix) + 10 + perEntry
	for pid, h := range byPlayer {
		ids, all := 0, 0
		for _, item := range h.items {
			ids += len(item) + perEntry
			for _, d := range h.descriptors[item] {
				all += len(d) + perEntry
			}
		}
		count := len(h.items)
		for _, ds := range h.descriptors {
			count += len(ds)
		}
		// When everything fits, everything is listed and there is no marker. Otherwise one
		// entry and the marker's bytes are kept back, so that saying so always fits too.
		everything := h.tooLong == 0 && count <= ownedMaxEntries && ids+all <= share
		used, entries, omitted := ids, len(h.items), h.tooLong
		list := make([]string, 0, count+1)
		for _, item := range h.items {
			list = append(list, item)
			for _, d := range h.descriptors[item] {
				if !everything && (entries+1 >= ownedMaxEntries || used+len(d)+perEntry+markerRoom > share) {
					omitted++
					continue
				}
				list = append(list, d)
				entries++
				used += len(d) + perEntry
			}
		}
		if omitted > 0 {
			list = append(list, OwnedOmittedPrefix+strconv.Itoa(omitted))
			out.Omitted[pid] = omitted
		}
		out.Players[pid] = list
	}
	return out, nil
}

// grantItems applies a payout's item legs: one row in inventory_item and one event per item, in
// item-id order so two calls that grant the same set cannot deadlock.
//
// A possession the player already has is reported in duplicates and writes nothing — that is
// what "you drew it again" means, and it is the caller's (the pool's, the class's) job to decide
// whether a duplicate is worth something. A stackable item past its max_stack is refused
// instead: silently merging it would make "how many did I get" unanswerable.
//
// An instanced item (design/33) is never a duplicate: each one granted is a new copy, rolled
// here, and the third result lists the copies in the order they were made. It is a method because
// rolling a copy needs the ledger's draw source.
func (l *Ledger) grantItems(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, legs []itemLeg, reason, ref string, set *rules.Set) ([]ledger.ItemMove, []ledger.ItemMove, []ledger.Instance, error) {
	sorted := append([]itemLeg(nil), legs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].item < sorted[j].item })

	applied := make([]ledger.ItemMove, 0, len(sorted))
	duplicates := make([]ledger.ItemMove, 0, 0)
	var made []ledger.Instance
	for _, leg := range sorted {
		res, err := l.grantItem(ctx, tx, playerID, leg, reason, ref, set)
		if err != nil {
			return nil, nil, nil, err
		}
		if res.duplicate {
			duplicates = append(duplicates, res.move)
			continue
		}
		applied = append(applied, res.move)
		made = append(made, res.instances...)
	}
	return applied, duplicates, made, nil
}

// grantItem applies one item leg inside the caller's transaction.
//
// The lock is the row itself when it exists and the unique index when it does not, so two
// concurrent grants of one item serialise on the same index entry either way: the second one
// either waits and finds the row, or conflicts on insert.
func (l *Ledger) grantItem(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, leg itemLeg, reason, ref string, set *rules.Set) (granted, error) {
	entry, ok := set.Item(leg.item)
	if !ok {
		return granted{}, fmt.Errorf("%w: %q", ledger.ErrUnknownItem, leg.item)
	}
	if set.Instances().Instanced(leg.item) {
		// One row per copy, each with its own unique_ref: the plain row below is not involved,
		// and a plain row a player was granted before the item became instanced stays as it is.
		return l.grantInstances(ctx, tx, playerID, leg, reason, ref, set)
	}

	var id string
	var held int64
	err := tx.QueryRow(ctx, `
		SELECT id::text, qty FROM inventory_item
		WHERE player_id = $1::uuid AND item_id = $2 AND unique_ref = ''
		FOR UPDATE`, playerID.String(), leg.item).Scan(&id, &held)

	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if entry.Stackable && entry.MaxStack > 0 && leg.qty > entry.MaxStack {
			return granted{}, fmt.Errorf("%w: %s holds at most %d, this grant is %d", ledger.ErrStackOverflow, leg.item, entry.MaxStack, leg.qty)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory_item (id, player_id, item_id, qty, source, ref)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6)`,
			uuid.New().String(), playerID.String(), leg.item, leg.qty, reason, ref); err != nil {
			return granted{}, fmt.Errorf("grant %s: %w", leg.item, err)
		}
		if err := appendItemEvent(ctx, tx, playerID, leg.item, "", leg.qty, reason, ref); err != nil {
			return granted{}, err
		}
		return granted{move: ledger.ItemMove{Item: leg.item, Qty: leg.qty, Total: leg.qty}}, nil
	case err != nil:
		return granted{}, fmt.Errorf("read %s: %w", leg.item, err)
	}

	if !entry.Stackable {
		// A possession is a thing, not a count: the player already has it.
		return granted{duplicate: true, move: ledger.ItemMove{Item: leg.item, Qty: leg.qty, Total: held}}, nil
	}
	if entry.MaxStack > 0 && held+leg.qty > entry.MaxStack {
		return granted{}, fmt.Errorf("%w: %s holds at most %d and the player has %d, this grant is %d",
			ledger.ErrStackOverflow, leg.item, entry.MaxStack, held, leg.qty)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE inventory_item SET qty = qty + $2, updated_at = now()
		WHERE id = $1::uuid`, id, leg.qty); err != nil {
		return granted{}, fmt.Errorf("grant %s: %w", leg.item, err)
	}
	if err := appendItemEvent(ctx, tx, playerID, leg.item, "", leg.qty, reason, ref); err != nil {
		return granted{}, err
	}
	return granted{move: ledger.ItemMove{Item: leg.item, Qty: leg.qty, Total: held + leg.qty}}, nil
}

// consumeItem removes quantity from one item, refusing to go below zero. A possession is
// consumed whole; a stack is reduced and its row is deleted when it reaches zero, so "does the
// player own this" is one row's existence rather than a comparison against zero.
//
// It only ever touches the plain row (an empty unique_ref). A copy of an instanced item is not spent by
// quantity: it leaves an inventory through a dismantle, which names the copy.
func consumeItem(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, itemID string, qty int64, reason, ref string) (ledger.ItemMove, error) {
	var id string
	var held int64
	err := tx.QueryRow(ctx, `
		SELECT id::text, qty FROM inventory_item
		WHERE player_id = $1::uuid AND item_id = $2 AND unique_ref = ''
		FOR UPDATE`, playerID.String(), itemID).Scan(&id, &held)
	if errors.Is(err, pgx.ErrNoRows) {
		return ledger.ItemMove{}, fmt.Errorf("%w: %s (the player holds none)", ledger.ErrInsufficientItems, itemID)
	}
	if err != nil {
		return ledger.ItemMove{}, fmt.Errorf("read %s: %w", itemID, err)
	}
	if held < qty {
		return ledger.ItemMove{}, fmt.Errorf("%w: %s (holds %d, needs %d)", ledger.ErrInsufficientItems, itemID, held, qty)
	}
	if held == qty {
		if _, err := tx.Exec(ctx, `DELETE FROM inventory_item WHERE id = $1::uuid`, id); err != nil {
			return ledger.ItemMove{}, fmt.Errorf("consume %s: %w", itemID, err)
		}
	} else if _, err := tx.Exec(ctx, `
		UPDATE inventory_item SET qty = qty - $2, updated_at = now() WHERE id = $1::uuid`, id, qty); err != nil {
		return ledger.ItemMove{}, fmt.Errorf("consume %s: %w", itemID, err)
	}
	if err := appendItemEvent(ctx, tx, playerID, itemID, "", -qty, reason, ref); err != nil {
		return ledger.ItemMove{}, err
	}
	return ledger.ItemMove{Item: itemID, Qty: qty, Total: held - qty}, nil
}

// appendItemEvent writes one row of the item journal. It never updates one. uniqueRef names the
// copy for an instanced item and is "" for every plain row.
func appendItemEvent(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, itemID, uniqueRef string, delta int64, reason, ref string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory_event (id, player_id, item_id, unique_ref, delta, reason, ref)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7)`,
		uuid.New().String(), playerID.String(), itemID, uniqueRef, delta, reason, ref); err != nil {
		return fmt.Errorf("append item event for %s: %w", itemID, err)
	}
	return nil
}

// Consume takes value out of a player's inventory under a caller-chosen key, so a retried consume
// takes it once.
//
// It is one transaction over up to three kinds of movement: a currency price, any number of item
// legs, and a change to the attrs of one item the player holds. The order inside it is the
// ledger's order, price before goods, so the balance locks are taken before the item locks — the
// same order a purchase takes them in, which is what keeps two calls that touch one balance and
// one item from deadlocking.
//
// The attrs change is applied last, and only to a row that still exists. A call that spends an
// item's last copy and then asks to raise that item's level is therefore refused, and the whole
// call — the money included — rolls back: a level belongs to a possession, and a possession the
// player no longer holds has nothing to belong to. That is one rule rather than a special case,
// and it is why an upgrade spends a *separate* item id for its duplicate copies.
func (l *Ledger) Consume(ctx context.Context, req ledger.ConsumeRequest) (ledger.ConsumeResult, error) {
	if err := req.Validate(); err != nil {
		return ledger.ConsumeResult{}, err
	}
	set := l.cur()
	if req.Set != nil {
		if err := req.Set.Validate(set.ItemAttrs()); err != nil {
			return ledger.ConsumeResult{}, err
		}
	}
	if req.Advance != nil {
		if err := req.Advance.Validate(set.ItemAttrs()); err != nil {
			return ledger.ConsumeResult{}, err
		}
	}
	if req.ItemID != "" {
		if _, ok := set.Item(req.ItemID); !ok {
			return ledger.ConsumeResult{}, fmt.Errorf("%w: %q", ledger.ErrUnknownItem, req.ItemID)
		}
	}
	for _, it := range req.Items {
		if _, ok := set.Item(it.Item); !ok {
			return ledger.ConsumeResult{}, fmt.Errorf("%w: %q", ledger.ErrUnknownItem, it.Item)
		}
	}
	for _, m := range req.Currencies {
		if !set.Known(m.Currency) {
			return ledger.ConsumeResult{}, fmt.Errorf("%w: %q", ledger.ErrUnknownCurrency, m.Currency)
		}
	}

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.ConsumeResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpConsume)
	if err != nil {
		return ledger.ConsumeResult{}, err
	}
	if replay {
		var res ledger.ConsumeResult
		if err := unmarshalStored(stored, &res); err != nil {
			return ledger.ConsumeResult{}, err
		}
		res.Replayed = true
		return res, nil
	}

	res := ledger.ConsumeResult{PlayerID: req.PlayerID, Key: req.Key}

	// Money first. Every debit is guarded, so a call that cannot pay for its second currency
	// rolls back before an item has moved.
	if len(req.Currencies) > 0 {
		costs := make([]ledger.Cost, 0, len(req.Currencies))
		for _, m := range req.Currencies {
			costs = append(costs, ledger.Cost(m))
		}
		paid, err := l.spend(ctx, tx, req.PlayerID, req.Key, req.Reason, req.Ref, costs)
		if err != nil {
			return ledger.ConsumeResult{}, err
		}
		res.Balances, res.Entries = paid.Balances, paid.Entries
	}

	for _, leg := range consumeLegs(req) {
		move, err := consumeItem(ctx, tx, req.PlayerID, leg.item, leg.qty, req.Reason, req.Ref)
		if err != nil {
			return ledger.ConsumeResult{}, err
		}
		res.Items = append(res.Items, move)
		if leg.item == req.ItemID {
			res.Consumed = move
		}
	}

	if req.Set != nil || req.Advance != nil {
		after, err := applyAttrs(ctx, tx, l.cur().ItemAttrs(), req.PlayerID, req.ItemID, req.Set, req.Advance, req.Reason, req.Ref)
		if err != nil {
			return ledger.ConsumeResult{}, err
		}
		res.Attrs = &after
	}

	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.ConsumeResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.ConsumeResult{}, fmt.Errorf("commit: %w", err)
	}
	for range res.Entries {
		l.rec.EntryAppended(ledger.OpConsume)
	}
	return res, nil
}

// consumeLegs flattens a consume into the legs it moves, sorted by item id so two calls that touch
// the same two items take their row locks in one order.
func consumeLegs(req ledger.ConsumeRequest) []itemLeg {
	legs := make([]itemLeg, 0, len(req.Items)+1)
	if req.Qty > 0 {
		legs = append(legs, itemLeg{item: req.ItemID, qty: req.Qty})
	}
	for _, it := range req.Items {
		legs = append(legs, itemLeg{item: it.Item, qty: it.Qty})
	}
	sort.Slice(legs, func(i, j int) bool { return legs[i].item < legs[j].item })
	return legs
}

// randomIndex returns a uniform integer in [0, n) from crypto/rand. It is the shipping draw
// source: math/rand's global source is seeded predictably enough that a player who reads this
// code could predict a rare drop, which is the one thing a gacha must not allow.
func randomIndex(n int64) int64 {
	if n <= 0 {
		return 0
	}
	v, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		// crypto/rand failing is a broken host, not a bad draw. Returning 0 would hand out the
		// first entry of every pool, so the caller treats a non-positive result as fatal.
		return -1
	}
	return v.Int64()
}
