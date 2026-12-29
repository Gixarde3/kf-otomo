// Instanced items over Postgres (design/33): the grant branch that makes a copy, the two keyed
// calls a player makes on one, and the reads a game server and the matchmaker ask.
//
// # What a copy is
//
// One inventory_item row with qty 1 and a non-empty unique_ref, whose attrs are the numbers
// internal/instances rolled. The rows of a plain item are untouched by all of this: they keep
// unique_ref '' and every statement that reads or writes them says so.
//
// # Lock order
//
// One rule for every path, stated in full at the top of db.go: balances, then the copy-count lock
// of every instanced item the call may grant (in item-id order), then plain item rows (in item-id
// order), then one copy's row. A payout and a roll take the count locks before they touch a plain
// row; an upgrade consumes its materials before it locks the copy; a dismantle grants what the
// copy is worth before it locks and deletes it.
//
// # Refusals spend nothing
//
// Each call is one transaction, so a refusal anywhere rolls back everything before it, the
// idempotency key included. The checks that can be made without a row are made before the
// transaction opens.

package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"sort"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/instances"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// The reasons the instance paths write into the two item journals.
const (
	reasonInstanceUpgrade   = "instance_upgrade"
	reasonInstanceDismantle = "instance_dismantle"
)

// The ops of instance_roll.
const (
	rollOpGrant   = "grant"
	rollOpUpgrade = "upgrade"
)

// refAlphabet is what a unique_ref is made of. Lower-case and digits only, so a ref is safe in a
// path, a log line and a roster entry without escaping.
const refAlphabet = "0123456789abcdefghijklmnopqrstuvwxyz"

// randomUniqueRef mints a ref from crypto/rand: instances.UniqueRefLength characters, about 62
// bits. A ref only has to be unique among one player's copies of one item (the table's key), so
// a collision is a retry, not a risk.
func randomUniqueRef() (string, error) {
	out := make([]byte, instances.UniqueRefLength)
	limit := big.NewInt(int64(len(refAlphabet)))
	for i := range out {
		v, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", fmt.Errorf("mint a unique_ref: %w", err)
		}
		out[i] = refAlphabet[v.Int64()]
	}
	return string(out), nil
}

// instanceRecorder is the optional metric surface of the instance paths: op is grant, upgrade or
// dismantle, result is applied, replayed or refused. A Recorder without it records nothing.
type instanceRecorder interface {
	Instance(op, result string)
}

func (l *Ledger) recordInstance(op, result string) {
	if r, ok := l.rec.(instanceRecorder); ok {
		r.Instance(op, result)
	}
}

// lockInstanceCount serialises every grant of one instanced item to one player and returns how
// many copies they hold. The count has no row of its own to lock, so two grants could otherwise
// both see room for the last copy; the advisory lock is on the count's own key and is released
// with the transaction.
func lockInstanceCount(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, itemID string) (int64, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0::bigint))`,
		"instances:"+playerID.String()+"/"+itemID); err != nil {
		return 0, fmt.Errorf("lock the copies of %s: %w", itemID, err)
	}
	return instanceCount(ctx, tx, playerID, itemID)
}

// instanceCount is how many copies of an instanced item a player holds. A plain row of the same
// item (granted before it became instanced) is not a copy and is not counted.
func instanceCount(ctx context.Context, q rowQuerier, playerID uuid.UUID, itemID string) (int64, error) {
	var n int64
	if err := q.QueryRow(ctx, `
		SELECT count(*) FROM inventory_item
		WHERE player_id = $1::uuid AND item_id = $2 AND unique_ref <> '' AND qty > 0`,
		playerID.String(), itemID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count the copies of %s: %w", itemID, err)
	}
	return n, nil
}

// checkInstanceRoom refuses with ErrInstanceLimit when a player could not hold `more` further
// copies of every item named. With lock it takes each item's count lock first, in item-id order,
// so the answer holds until the transaction ends.
func checkInstanceRoom(ctx context.Context, tx pgx.Tx, set *rules.Set, playerID uuid.UUID, items []string, more int64, lock bool) error {
	limit := set.Instances().MaxPerItem()
	for _, item := range items {
		var held int64
		var err error
		if lock {
			held, err = lockInstanceCount(ctx, tx, playerID, item)
		} else {
			held, err = instanceCount(ctx, tx, playerID, item)
		}
		if err != nil {
			return err
		}
		if held+more > limit {
			return fmt.Errorf("%w: %s (holds %d of %d, this would add %d)", ledger.ErrInstanceLimit, item, held, limit, more)
		}
	}
	return nil
}

// reserveInstanceRoom takes the copy-count lock of every instanced item among legs, in item-id
// order, and refuses with ErrInstanceLimit when the player could not hold what the legs would add.
// A payout calls it after its balances are locked and before it writes anything, so a class that
// cannot be granted whole leaves no entry behind, and the count locks are held before the first
// plain row is.
func reserveInstanceRoom(ctx context.Context, tx pgx.Tx, set *rules.Set, playerID uuid.UUID, legs []itemLeg) error {
	inst := set.Instances()
	want := map[string]int64{}
	for _, leg := range legs {
		if inst.Instanced(leg.item) {
			want[leg.item] += leg.qty
		}
	}
	items := make([]string, 0, len(want))
	for item := range want {
		items = append(items, item)
	}
	sort.Strings(items)
	limit := inst.MaxPerItem()
	for _, item := range items {
		held, err := lockInstanceCount(ctx, tx, playerID, item)
		if err != nil {
			return err
		}
		if held+want[item] > limit {
			return fmt.Errorf("%w: %s (holds %d of %d, this grant is %d)", ledger.ErrInstanceLimit, item, held, limit, want[item])
		}
	}
	return nil
}

// instancedEntries lists the instanced items a pool can drop, sorted.
func instancedEntries(set *rules.Set, pool rules.Pool) []string {
	inst := set.Instances()
	seen := map[string]bool{}
	var out []string
	for _, e := range pool.Entries {
		if e.Weight > 0 && inst.Instanced(e.Item) && !seen[e.Item] {
			seen[e.Item] = true
			out = append(out, e.Item)
		}
	}
	sort.Strings(out)
	return out
}

// grantInstances makes leg.qty new copies of an instanced item: each one rolled by the rules from
// the ledger's draw source, stored as its own row, and written to both item journals and to
// instance_roll. It refuses the whole leg, before the first copy, when the player would pass
// max_per_item.
func (l *Ledger) grantInstances(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, leg itemLeg, reason, ref string, set *rules.Set) (granted, error) {
	inst := set.Instances()
	// Every caller has already taken this lock and made this check before its first plain row
	// (reserveInstanceRoom, or a roll's own check); taking it again is free inside one
	// transaction, and checking again is what keeps a new caller from skipping it.
	held, err := lockInstanceCount(ctx, tx, playerID, leg.item)
	if err != nil {
		return granted{}, err
	}
	if limit := inst.MaxPerItem(); held+leg.qty > limit {
		l.recordInstance(rollOpGrant, "refused")
		return granted{}, fmt.Errorf("%w: %s (holds %d of %d, this grant is %d)", ledger.ErrInstanceLimit, leg.item, held, limit, leg.qty)
	}

	made := make([]ledger.Instance, 0, leg.qty)
	for i := int64(0); i < leg.qty; i++ {
		rolled, err := inst.Grant(leg.item, l.draw)
		if err != nil {
			return granted{}, fmt.Errorf("roll a copy of %s: %w", leg.item, err)
		}
		if err := checkInstanceAttrs(set.ItemAttrs(), inst, rolled); err != nil {
			return granted{}, fmt.Errorf("roll a copy of %s: %w", leg.item, err)
		}
		uniqueRef, err := l.insertInstance(ctx, tx, playerID, leg.item, rolled, reason, ref)
		if err != nil {
			return granted{}, err
		}
		if err := appendItemEvent(ctx, tx, playerID, leg.item, uniqueRef, 1, reason, ref); err != nil {
			return granted{}, err
		}
		if err := appendAttrEvent(ctx, tx, playerID, leg.item, uniqueRef, rolled, reason, ref); err != nil {
			return granted{}, err
		}
		if err := appendInstanceRoll(ctx, tx, playerID, leg.item, uniqueRef, rollOpGrant, set.Release(),
			grantRollRecord{Reason: reason, Ref: ref, Attrs: rolled}); err != nil {
			return granted{}, err
		}
		made = append(made, ledger.Instance{Item: leg.item, UniqueRef: uniqueRef, Attrs: set.ItemAttrs().Present(rolled)})
		l.recordInstance(rollOpGrant, "applied")
	}

	// Total is every row of the item, a plain one included: "how many of this do I have now".
	var total int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(qty), 0)::bigint FROM inventory_item
		WHERE player_id = $1::uuid AND item_id = $2`, playerID.String(), leg.item).Scan(&total); err != nil {
		return granted{}, fmt.Errorf("read %s: %w", leg.item, err)
	}
	return granted{move: ledger.ItemMove{Item: leg.item, Qty: leg.qty, Total: total}, instances: made}, nil
}

// insertInstance stores one copy under a fresh unique_ref and returns the ref. A ref that
// collides with one of the player's own copies of the item is minted again; ON CONFLICT keeps the
// collision from aborting the transaction.
func (l *Ledger) insertInstance(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, itemID string, rolled attrs.Attrs, reason, ref string) (string, error) {
	for attempt := 0; attempt < 4; attempt++ {
		uniqueRef, err := l.newRef()
		if err != nil {
			return "", err
		}
		if !ledger.ValidUniqueRef(uniqueRef) {
			return "", fmt.Errorf("mint a unique_ref: %q is not 1-%d characters of [0-9a-z]", uniqueRef, ledger.MaxUniqueRefLength)
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO inventory_item (id, player_id, item_id, qty, unique_ref, attrs, source, ref)
			VALUES ($1::uuid, $2::uuid, $3, 1, $4, $5::jsonb, $6, $7)
			ON CONFLICT (player_id, item_id, unique_ref) DO NOTHING`,
			uuid.New().String(), playerID.String(), itemID, uniqueRef, rolled.Stored(), reason, ref)
		if err != nil {
			return "", fmt.Errorf("grant %s: %w", itemID, err)
		}
		if tag.RowsAffected() == 1 {
			return uniqueRef, nil
		}
	}
	return "", fmt.Errorf("grant %s: could not mint a unique_ref the player does not already hold", itemID)
}

// checkInstanceAttrs holds what the rules rolled to the declared attribute schema before it is
// stored. Load already refuses a block whose numbers could not fit, so a failure here is a fault
// in this service and not something a caller sent; it is checked because a value past a declared
// max is exactly what the schema exists to keep out of the column.
func checkInstanceAttrs(schema *attrs.Schema, inst *instances.Rules, a attrs.Attrs) error {
	patch := attrs.Patch{}
	for _, name := range inst.FieldNames() {
		raw, ok := a[name]
		if !ok {
			return fmt.Errorf("the rolled attributes lack %q", name)
		}
		patch[name] = raw
	}
	return patch.Validate(schema)
}

// checkChangedAttrs is checkInstanceAttrs for an upgrade: it validates the instance attributes
// whose value differs between before and after, and leaves the rest alone.
func checkChangedAttrs(schema *attrs.Schema, inst *instances.Rules, before, after attrs.Attrs) error {
	patch := attrs.Patch{}
	for _, name := range inst.FieldNames() {
		raw, ok := after[name]
		if !ok {
			return fmt.Errorf("the rolled attributes lack %q", name)
		}
		if old, had := before[name]; had && before.Int(name) == after.Int(name) && len(old) > 0 {
			continue
		}
		patch[name] = raw
	}
	if patch.Empty() {
		return nil
	}
	return patch.Validate(schema)
}

// grantRollRecord is instance_roll.result for a grant: where the copy came from and what it
// started as.
type grantRollRecord struct {
	Reason string      `json:"reason"`
	Ref    string      `json:"ref,omitempty"`
	Attrs  attrs.Attrs `json:"attrs"`
}

// upgradeRollRecord is instance_roll.result for an upgrade: the pot, every level's weights and
// outcome, and the attributes afterwards.
type upgradeRollRecord struct {
	Key         string               `json:"key"`
	Materials   []instances.Material `json:"materials"`
	LevelBefore int64                `json:"level_before"`
	LevelAfter  int64                `json:"level_after"`
	Steps       []instances.Step     `json:"steps"`
	Attrs       attrs.Attrs          `json:"attrs"`
}

// appendInstanceRoll writes one row of the roll record. It never updates one.
func appendInstanceRoll(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, itemID, uniqueRef, op, release string, result any) error {
	raw, err := jsonMarshal(result)
	if err != nil {
		return fmt.Errorf("encode the roll of %s: %w", itemID, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO instance_roll (id, player_id, item_id, unique_ref, op, release, result)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7::jsonb)`,
		uuid.New().String(), playerID.String(), itemID, uniqueRef, op, release, raw); err != nil {
		return fmt.Errorf("record the roll of %s: %w", itemID, err)
	}
	return nil
}

// lockInstance reads one copy's row id and attrs under a row lock. The lookup is among the
// player's own rows only, so a ref that belongs to somebody else is ErrInstanceNotFound exactly
// as a ref nobody holds is.
func lockInstance(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, itemID, uniqueRef string) (string, attrs.Attrs, error) {
	var id string
	var raw []byte
	err := tx.QueryRow(ctx, `
		SELECT id::text, COALESCE(attrs, '{}'::jsonb)
		FROM inventory_item
		WHERE player_id = $1::uuid AND item_id = $2 AND unique_ref = $3 AND qty > 0
		FOR UPDATE`, playerID.String(), itemID, uniqueRef).Scan(&id, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, fmt.Errorf("%w: %s %s", ledger.ErrInstanceNotFound, itemID, uniqueRef)
	}
	if err != nil {
		return "", nil, fmt.Errorf("read the copy %s %s: %w", itemID, uniqueRef, err)
	}
	cur, err := attrs.Decode(raw)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %s %s: %v", ledger.ErrItemAttrsCorrupt, itemID, uniqueRef, err)
	}
	return id, cur, nil
}

// instanceRef is the journal `ref` of a movement made for a copy: which copy it was for.
func instanceRef(itemID, uniqueRef string) string { return itemID + ":" + uniqueRef }

// UpgradeInstance spends a pot of materials on one copy the player holds.
//
// One transaction, in a consume's order: claim the key, take the materials in item-id order, lock
// the copy, roll, write its attrs, journal, store the result. The rules decide how many levels the
// pot buys and what each one rolls; the weights each level used are in the answer and in
// instance_roll, and they are the same weights instances.Odds discloses for that copy and pot.
//
// A replay of the key answers the stored result, rolls included, and moves nothing.
func (l *Ledger) UpgradeInstance(ctx context.Context, req ledger.InstanceUpgradeRequest) (ledger.InstanceUpgradeResult, error) {
	res, err := l.upgradeInstance(ctx, req)
	switch {
	case err != nil:
		l.recordInstance(rollOpUpgrade, "refused")
	case res.Replayed:
		l.recordInstance(rollOpUpgrade, "replayed")
	default:
		l.recordInstance(rollOpUpgrade, "applied")
	}
	return res, err
}

func (l *Ledger) upgradeInstance(ctx context.Context, req ledger.InstanceUpgradeRequest) (ledger.InstanceUpgradeResult, error) {
	if err := req.Validate(); err != nil {
		return ledger.InstanceUpgradeResult{}, err
	}
	set := l.cur()
	inst := set.Instances()

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.InstanceUpgradeResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The key first, and nothing that depends on the rules before it: a retry of an upgrade that
	// committed must be answered with what it did, even when the rules have since been
	// republished without that item or that material. Judging the retry by today's rules would
	// tell the player nothing was spent when it was.
	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpInstanceUpgrade)
	if err != nil {
		return ledger.InstanceUpgradeResult{}, err
	}
	if replay {
		var res ledger.InstanceUpgradeResult
		if err := unmarshalStored(stored, &res); err != nil {
			return ledger.InstanceUpgradeResult{}, err
		}
		res.Replayed = true
		return res, nil
	}

	// A caller that worked its odds out under one release is not rolled under another.
	if req.Release != "" && req.Release != set.Release() {
		return ledger.InstanceUpgradeResult{}, fmt.Errorf("%w: the request names release %q and %q is in force",
			ledger.ErrReleaseChanged, req.Release, set.Release())
	}
	if _, ok := set.Item(req.ItemID); !ok {
		return ledger.InstanceUpgradeResult{}, fmt.Errorf("%w: %q", ledger.ErrUnknownItem, req.ItemID)
	}
	if !inst.Instanced(req.ItemID) {
		return ledger.InstanceUpgradeResult{}, fmt.Errorf("%w: %q", ledger.ErrNotInstanced, req.ItemID)
	}
	// The pot as the rules count it: legs of one material summed, empty legs dropped, in item-id
	// order.
	legs, err := inst.Pot(req.Materials)
	if err != nil {
		return ledger.InstanceUpgradeResult{}, err
	}

	journalRef := instanceRef(req.ItemID, req.UniqueRef)
	consumed := make([]ledger.ItemMove, 0, len(legs))
	for _, m := range legs {
		move, err := consumeItem(ctx, tx, req.PlayerID, m.Item, m.Amount, reasonInstanceUpgrade, journalRef)
		if err != nil {
			return ledger.InstanceUpgradeResult{}, err
		}
		consumed = append(consumed, move)
	}

	id, cur, err := lockInstance(ctx, tx, req.PlayerID, req.ItemID, req.UniqueRef)
	if err != nil {
		return ledger.InstanceUpgradeResult{}, err
	}
	next, steps, err := inst.Upgrade(req.ItemID, cur, legs, l.draw)
	if err != nil {
		return ledger.InstanceUpgradeResult{}, err
	}
	// Only what the upgrade changed is held to the declaration. A value the copy already stored
	// stays as it is, even above a maximum that was lowered since: the rules never raise it, and
	// refusing the write would freeze the whole copy over a number nobody is changing.
	if err := checkChangedAttrs(set.ItemAttrs(), inst, cur, next); err != nil {
		return ledger.InstanceUpgradeResult{}, fmt.Errorf("upgrade %s %s: %w", req.ItemID, req.UniqueRef, err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE inventory_item SET attrs = $2::jsonb, updated_at = now()
		WHERE id = $1::uuid`, id, next.Stored()); err != nil {
		return ledger.InstanceUpgradeResult{}, fmt.Errorf("write attrs for %s %s: %w", req.ItemID, req.UniqueRef, err)
	}
	if err := appendAttrEvent(ctx, tx, req.PlayerID, req.ItemID, req.UniqueRef, next, reasonInstanceUpgrade, req.Key); err != nil {
		return ledger.InstanceUpgradeResult{}, err
	}

	res := ledger.InstanceUpgradeResult{
		PlayerID:    req.PlayerID,
		Item:        req.ItemID,
		UniqueRef:   req.UniqueRef,
		Release:     set.Release(),
		LevelBefore: inst.Level(cur),
		LevelAfter:  inst.Level(next),
		Steps:       steps,
		Attrs:       set.ItemAttrs().Present(next),
		Consumed:    consumed,
	}
	if err := appendInstanceRoll(ctx, tx, req.PlayerID, req.ItemID, req.UniqueRef, rollOpUpgrade, set.Release(),
		upgradeRollRecord{Key: req.Key, Materials: legs, LevelBefore: res.LevelBefore, LevelAfter: res.LevelAfter, Steps: steps, Attrs: next}); err != nil {
		return ledger.InstanceUpgradeResult{}, err
	}
	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.InstanceUpgradeResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.InstanceUpgradeResult{}, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// DismantleInstance destroys one copy the player holds and grants the item's `dismantle` list.
//
// One transaction: claim the key, grant the list (plain rows, in item-id order), lock the copy,
// delete it, journal. The grants come first only because of the lock order; a copy that is not
// there rolls them back. What was spent upgrading the copy is not returned.
func (l *Ledger) DismantleInstance(ctx context.Context, req ledger.InstanceDismantleRequest) (ledger.InstanceDismantleResult, error) {
	res, err := l.dismantleInstance(ctx, req)
	switch {
	case err != nil:
		l.recordInstance("dismantle", "refused")
	case res.Replayed:
		l.recordInstance("dismantle", "replayed")
	default:
		l.recordInstance("dismantle", "applied")
	}
	return res, err
}

func (l *Ledger) dismantleInstance(ctx context.Context, req ledger.InstanceDismantleRequest) (ledger.InstanceDismantleResult, error) {
	if err := req.Validate(); err != nil {
		return ledger.InstanceDismantleResult{}, err
	}
	set := l.cur()
	inst := set.Instances()

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.InstanceDismantleResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The key before anything the rules decide, for the reason upgradeInstance gives.
	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpInstanceDismantle)
	if err != nil {
		return ledger.InstanceDismantleResult{}, err
	}
	if replay {
		var res ledger.InstanceDismantleResult
		if err := unmarshalStored(stored, &res); err != nil {
			return ledger.InstanceDismantleResult{}, err
		}
		res.Replayed = true
		return res, nil
	}
	if _, ok := set.Item(req.ItemID); !ok {
		return ledger.InstanceDismantleResult{}, fmt.Errorf("%w: %q", ledger.ErrUnknownItem, req.ItemID)
	}
	if !inst.Instanced(req.ItemID) {
		return ledger.InstanceDismantleResult{}, fmt.Errorf("%w: %q", ledger.ErrNotInstanced, req.ItemID)
	}

	journalRef := instanceRef(req.ItemID, req.UniqueRef)
	grants := inst.Dismantle(req.ItemID)
	legs := make([]itemLeg, 0, len(grants))
	for _, g := range grants {
		legs = append(legs, itemLeg{item: g.Item, qty: g.Amount})
	}
	// Load refuses a dismantle list that names an instanced item, so these are plain stacks.
	applied, _, _, err := l.grantItems(ctx, tx, req.PlayerID, legs, reasonInstanceDismantle, journalRef, set)
	if err != nil {
		return ledger.InstanceDismantleResult{}, err
	}

	id, _, err := lockInstance(ctx, tx, req.PlayerID, req.ItemID, req.UniqueRef)
	if err != nil {
		return ledger.InstanceDismantleResult{}, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM inventory_item WHERE id = $1::uuid`, id); err != nil {
		return ledger.InstanceDismantleResult{}, fmt.Errorf("dismantle %s %s: %w", req.ItemID, req.UniqueRef, err)
	}
	if err := appendItemEvent(ctx, tx, req.PlayerID, req.ItemID, req.UniqueRef, -1, reasonInstanceDismantle, req.Key); err != nil {
		return ledger.InstanceDismantleResult{}, err
	}

	res := ledger.InstanceDismantleResult{PlayerID: req.PlayerID, Item: req.ItemID, UniqueRef: req.UniqueRef, Items: applied}
	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.InstanceDismantleResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.InstanceDismantleResult{}, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// Instances reads what one player holds of the items whose id starts with prefix: the distinct
// item ids (any row, a plain one included), and every copy with its attrs, in item-id then
// unique_ref order. It is the read a dedicated game server makes once when a player joins, in
// place of one ownership question per item.
func (l *Ledger) Instances(ctx context.Context, playerID uuid.UUID, prefix string) ([]string, []ledger.Instance, error) {
	schema := l.cur().ItemAttrs()
	// starts_with keeps the prefix literal: a LIKE pattern would read % and _ in it.
	rows, err := l.db.Pool.Query(ctx, `
		SELECT item_id, unique_ref, COALESCE(attrs, '{}'::jsonb) FROM inventory_item
		WHERE player_id = $1::uuid AND qty > 0 AND starts_with(item_id, $2)
		ORDER BY item_id, unique_ref`, playerID.String(), prefix)
	if err != nil {
		return nil, nil, fmt.Errorf("read instances: %w", err)
	}
	defer rows.Close()

	held := []string{}
	copies := []ledger.Instance{}
	for rows.Next() {
		var item, uniqueRef string
		var raw []byte
		if err := rows.Scan(&item, &uniqueRef, &raw); err != nil {
			return nil, nil, fmt.Errorf("read instances: %w", err)
		}
		if n := len(held); n == 0 || held[n-1] != item {
			held = append(held, item)
		}
		if uniqueRef == "" {
			continue
		}
		decoded, err := attrs.Decode(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("read attrs of %s %s: %w", item, uniqueRef, err)
		}
		copies = append(copies, ledger.Instance{Item: item, UniqueRef: uniqueRef, Attrs: schema.Present(decoded)})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read instances: %w", err)
	}
	return held, copies, nil
}
