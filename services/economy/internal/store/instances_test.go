package store_test

// Instanced items over Postgres (design/33): the grant branch, a roll that makes a copy, the copy
// limit, upgrade, dismantle, and the reads. The rules are the example documents in
// services/economy/testdata, so every test here runs on nine realistic items.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/api"
	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/instances"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

const (
	fireEssence   = "resource.fire_essence"
	waterEssence  = "resource.water_essence"
	natureEssence = "resource.nature_essence"
	fireball      = "spell.fireball"
)

var instanceFields = []string{"level", "main_kind", "main_val", "s1_kind", "s1_val", "s2_kind", "s2_val", "s3_kind", "s3_val", "s4_kind", "s4_val"}

type instanceEnv struct {
	db  *store.DB
	ctx context.Context
	l   *store.Ledger
	set *rules.Set
	p   uuid.UUID
}

func exampleRules(t *testing.T) *rules.Set {
	t.Helper()
	docs := map[string][]byte{}
	for ns, file := range map[string]string{rules.NamespaceRules: "economy.rules.json", rules.NamespaceGacha: "economy.gacha.json"} {
		raw, err := os.ReadFile("../../testdata/" + file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		docs[ns] = raw
	}
	set, err := rules.Load(docs, "r42", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	return set
}

func newInstanceEnv(t *testing.T) *instanceEnv {
	t.Helper()
	db, ctx := reviewDB(t)
	set := exampleRules(t)
	l := store.NewLedger(db, func() *rules.Set { return set }, nil)
	e := &instanceEnv{db: db, ctx: ctx, l: l, set: set, p: uuid.New()}
	// 100 of each essence.
	if _, err := grantOf(ctx, l, e.p, "dev.essences", "essences:"+e.p.String(), false); err != nil {
		t.Fatalf("grant essences: %v", err)
	}
	return e
}

// scripted makes the ledger's draws a fixed sequence, and fails the test on one draw too many.
func (e *instanceEnv) scripted(t *testing.T, values ...int64) *store.Ledger {
	t.Helper()
	var mu sync.Mutex
	i := 0
	return store.NewLedger(e.db, func() *rules.Set { return e.set }, nil).WithDrawSource(func(n int64) int64 {
		mu.Lock()
		defer mu.Unlock()
		if i >= len(values) {
			t.Errorf("draw %d (of %d) was not scripted", i+1, n)
			return 0
		}
		v := values[i]
		i++
		return v
	})
}

func (e *instanceEnv) held(t *testing.T, player uuid.UUID, item string) int64 {
	t.Helper()
	var n int64
	if err := e.db.Pool.QueryRow(e.ctx, `
		SELECT COALESCE(SUM(qty), 0)::bigint FROM inventory_item WHERE player_id = $1::uuid AND item_id = $2`,
		player.String(), item).Scan(&n); err != nil {
		t.Fatalf("held %s: %v", item, err)
	}
	return n
}

func (e *instanceEnv) events(t *testing.T, player uuid.UUID) int {
	t.Helper()
	return count(t, e.db, e.ctx, `SELECT count(*) FROM inventory_event WHERE player_id = $1::uuid`, player.String())
}

func (e *instanceEnv) attrEvents(t *testing.T, player uuid.UUID) int {
	t.Helper()
	return count(t, e.db, e.ctx, `SELECT count(*) FROM inventory_attr_event WHERE player_id = $1::uuid`, player.String())
}

func (e *instanceEnv) rolls(t *testing.T, player uuid.UUID, op string) int {
	t.Helper()
	return count(t, e.db, e.ctx, `SELECT count(*) FROM instance_roll WHERE player_id = $1::uuid AND op = $2`, player.String(), op)
}

func (e *instanceEnv) keyUsed(t *testing.T, player uuid.UUID, key string) bool {
	t.Helper()
	return count(t, e.db, e.ctx, `SELECT count(*) FROM idempotency WHERE player_id = $1::uuid AND key = $2`, player.String(), key) == 1
}

// seed stores one copy with known attrs, as a grant would have, and returns its ref.
func (e *instanceEnv) seed(t *testing.T, player uuid.UUID, item, uniqueRef string, numbers ...int64) string {
	t.Helper()
	a := map[string]int64{}
	for i, name := range instanceFields {
		if i < len(numbers) {
			a[name] = numbers[i]
		} else {
			a[name] = 0
		}
	}
	raw, _ := json.Marshal(a)
	if _, err := e.db.Pool.Exec(e.ctx, `
		INSERT INTO inventory_item (id, player_id, item_id, qty, unique_ref, attrs, source)
		VALUES ($1::uuid, $2::uuid, $3, 1, $4, $5::jsonb, 'test')`,
		uuid.New().String(), player.String(), item, uniqueRef, string(raw)); err != nil {
		t.Fatalf("seed a copy: %v", err)
	}
	return uniqueRef
}

func (e *instanceEnv) attrsOf(t *testing.T, player uuid.UUID, item, uniqueRef string) []int64 {
	t.Helper()
	var raw []byte
	if err := e.db.Pool.QueryRow(e.ctx, `
		SELECT attrs FROM inventory_item WHERE player_id = $1::uuid AND item_id = $2 AND unique_ref = $3`,
		player.String(), item, uniqueRef).Scan(&raw); err != nil {
		t.Fatalf("read the copy %s %s: %v", item, uniqueRef, err)
	}
	a, err := attrs.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return numbersOf(a)
}

func numbersOf(a attrs.Attrs) []int64 {
	out := make([]int64, len(instanceFields))
	for i, name := range instanceFields {
		out[i] = a.Int(name)
	}
	return out
}

func mats(pairs ...any) []instances.Material {
	var out []instances.Material
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, instances.Material{Item: pairs[i].(string), Amount: int64(pairs[i+1].(int))})
	}
	return out
}

func (e *instanceEnv) upgrade(l *store.Ledger, player uuid.UUID, item, uniqueRef, key string, pot []instances.Material) (ledger.InstanceUpgradeResult, error) {
	return l.UpgradeInstance(e.ctx, ledger.InstanceUpgradeRequest{PlayerID: player, ItemID: item, UniqueRef: uniqueRef, Materials: pot, Key: key})
}

var refPattern = regexp.MustCompile(`^[0-9a-z]{12}$`)

// TestInstanceGrantMakesOneRowPerCopy: a class that grants instanced items makes a copy of each,
// rolled, journalled in all three places, and a replay of the key makes none.
func TestInstanceGrantMakesOneRowPerCopy(t *testing.T) {
	e := newInstanceEnv(t)
	before := e.events(t, e.p)

	res, err := grantOf(e.ctx, e.l, e.p, "starter.kit", "kit", false)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	if len(res.Instances) != 3 || len(res.Duplicates) != 0 {
		t.Fatalf("instances = %d, duplicates = %d; want 3 copies and no duplicate", len(res.Instances), len(res.Duplicates))
	}
	schema := e.set.ItemAttrs()
	for _, c := range res.Instances {
		if !refPattern.MatchString(c.UniqueRef) {
			t.Errorf("%s: unique_ref %q is not 12 characters of [0-9a-z]", c.Item, c.UniqueRef)
		}
		if err := attrs.Patch(c.Attrs).Validate(schema); err != nil || len(c.Attrs) != len(instanceFields) {
			t.Errorf("%s: rolled attrs %v do not fit the declaration: %v", c.Item, numbersOf(c.Attrs), err)
		}
		if n := numbersOf(c.Attrs); n[0] != 0 || n[1] == 0 || n[3] == 0 || n[5] == 0 {
			t.Errorf("%s: a fresh copy is level 0 with a primary and at least two secondaries, got %v", c.Item, n)
		}
		if got := e.attrsOf(t, e.p, c.Item, c.UniqueRef); !reflect.DeepEqual(got, numbersOf(c.Attrs)) {
			t.Errorf("%s: the row holds %v, the answer said %v", c.Item, got, numbersOf(c.Attrs))
		}
	}
	// Six item movements (three copies, three essence stacks), and the copies' carry their ref.
	if got := e.events(t, e.p) - before; got != 6 {
		t.Errorf("inventory_event rows = %d, want 6", got)
	}
	if got := count(t, e.db, e.ctx, `SELECT count(*) FROM inventory_event WHERE player_id = $1::uuid AND unique_ref <> '' AND delta = 1`, e.p.String()); got != 3 {
		t.Errorf("inventory_event rows naming a copy = %d, want 3", got)
	}
	if got := count(t, e.db, e.ctx, `SELECT count(*) FROM inventory_attr_event WHERE player_id = $1::uuid AND unique_ref <> ''`, e.p.String()); got != 3 {
		t.Errorf("inventory_attr_event rows naming a copy = %d, want 3", got)
	}
	if got := count(t, e.db, e.ctx, `SELECT count(*) FROM instance_roll WHERE player_id = $1::uuid AND op = 'grant' AND release = 'r42'
		AND result ? 'attrs' AND result->>'reason' = 'review'`, e.p.String()); got != 3 {
		t.Errorf("instance_roll grant rows = %d, want 3", got)
	}
	// A plain stack keeps unique_ref ''.
	if got := count(t, e.db, e.ctx, `SELECT count(*) FROM inventory_item WHERE player_id = $1::uuid AND item_id LIKE 'resource.%' AND unique_ref = ''`, e.p.String()); got != 3 {
		t.Errorf("plain essence rows = %d, want 3", got)
	}

	events, rolled := e.events(t, e.p), e.rolls(t, e.p, "grant")
	again, err := grantOf(e.ctx, e.l, e.p, "starter.kit", "kit", false)
	if err != nil || !again.Replayed {
		t.Fatalf("replay = %+v, %v", again, err)
	}
	if !reflect.DeepEqual(again.Instances, res.Instances) {
		t.Error("a replay answered different copies")
	}
	if e.events(t, e.p) != events || e.rolls(t, e.p, "grant") != rolled || e.held(t, e.p, fireball) != 1 {
		t.Error("a replayed grant moved something")
	}

	// A second grant is a second copy, never a duplicate.
	second, err := grantOf(e.ctx, e.l, e.p, "starter.kit", "kit2", false)
	if err != nil || len(second.Instances) != 3 || len(second.Duplicates) != 0 {
		t.Fatalf("second grant = %+v, %v", second, err)
	}
	if e.held(t, e.p, fireball) != 2 {
		t.Errorf("fireball copies = %d, want 2", e.held(t, e.p, fireball))
	}
	for _, m := range second.Items {
		if m.Item == fireball && (m.Qty != 1 || m.Total != 2) {
			t.Errorf("fireball move = %+v, want qty 1 total 2", m)
		}
	}
}

// TestRollOfAnInstancedItemReturnsTheCopy: a recipe pool's draw is a new copy every time, the draw
// carries it, and a replay answers the same copy without making another.
func TestRollOfAnInstancedItemReturnsTheCopy(t *testing.T) {
	e := newInstanceEnv(t)
	payment := []ledger.PaymentEntry{{Item: natureEssence, Amount: 2}} // recipe.fireball

	first, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, Payment: payment, Count: 1, Key: "brew-1"})
	if err != nil {
		t.Fatalf("roll: %v", err)
	}
	if len(first.Draws) != 1 || first.Draws[0].Item != fireball || first.Draws[0].Duplicate || first.Draws[0].Instance == nil {
		t.Fatalf("draws = %+v, want one fireball with its copy", first.Draws)
	}
	inst := first.Draws[0].Instance
	if !refPattern.MatchString(inst.UniqueRef) || len(inst.Attrs) != len(instanceFields) {
		t.Errorf("the draw's copy = %+v", inst)
	}
	if got := e.attrsOf(t, e.p, fireball, inst.UniqueRef); !reflect.DeepEqual(got, numbersOf(inst.Attrs)) {
		t.Errorf("the row holds %v, the draw said %v", got, numbersOf(inst.Attrs))
	}
	if e.held(t, e.p, natureEssence) != 98 {
		t.Errorf("nature essence = %d, want 98", e.held(t, e.p, natureEssence))
	}
	// The roll's own record names the copy too.
	if got := count(t, e.db, e.ctx, `SELECT count(*) FROM gacha_roll WHERE player_id = $1::uuid AND results->0->'instance'->>'unique_ref' = $2`,
		e.p.String(), inst.UniqueRef); got != 1 {
		t.Errorf("gacha_roll rows naming the copy = %d, want 1", got)
	}

	events := e.events(t, e.p)
	replay, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, Payment: payment, Count: 1, Key: "brew-1"})
	if err != nil || !replay.Replayed || replay.Draws[0].Instance == nil || replay.Draws[0].Instance.UniqueRef != inst.UniqueRef {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	if e.events(t, e.p) != events || e.held(t, e.p, fireball) != 1 || e.held(t, e.p, natureEssence) != 98 {
		t.Error("a replayed roll moved something")
	}

	second, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, Payment: payment, Count: 1, Key: "brew-2"})
	if err != nil {
		t.Fatalf("second roll: %v", err)
	}
	if second.Draws[0].Duplicate || second.Draws[0].Instance == nil || second.Draws[0].Instance.UniqueRef == inst.UniqueRef {
		t.Errorf("second draw = %+v, want a second, different copy and not a duplicate", second.Draws[0])
	}
	if e.held(t, e.p, fireball) != 2 {
		t.Errorf("fireball copies = %d, want 2", e.held(t, e.p, fireball))
	}
}

// TestRollAtTheCopyLimitSpendsNothing: with max_per_item copies held the roll is refused, nothing
// is charged or journalled, the key is not burnt, and room made by a dismantle lets the same key
// through.
func TestRollAtTheCopyLimitSpendsNothing(t *testing.T) {
	e := newInstanceEnv(t)
	payment := []ledger.PaymentEntry{{Item: natureEssence, Amount: 2}}
	for i := 0; i < 8; i++ {
		e.seed(t, e.p, fireball, "seed0000000"+string(rune('a'+i)), 0, 1, 30, 31, 30, 20, 8)
	}
	essences, events, rolled := e.held(t, e.p, natureEssence), e.events(t, e.p), e.rolls(t, e.p, "grant")

	_, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, Payment: payment, Count: 1, Key: "ninth"})
	if !errors.Is(err, ledger.ErrInstanceLimit) {
		t.Fatalf("a ninth copy = %v, want ErrInstanceLimit", err)
	}
	if e.held(t, e.p, natureEssence) != essences || e.events(t, e.p) != events || e.rolls(t, e.p, "grant") != rolled {
		t.Error("a roll refused at the copy limit spent or journalled something")
	}
	if e.held(t, e.p, fireball) != 8 || e.keyUsed(t, e.p, "ninth") {
		t.Error("a roll refused at the copy limit made a copy or burnt its key")
	}
	if got := count(t, e.db, e.ctx, `SELECT count(*) FROM gacha_roll WHERE player_id = $1::uuid`, e.p.String()); got != 0 {
		t.Errorf("gacha_roll rows = %d, want 0", got)
	}
	// A class that grants the item is refused the same way, whole.
	if _, err := grantOf(e.ctx, e.l, e.p, "starter.kit", "kit-at-cap", false); !errors.Is(err, ledger.ErrInstanceLimit) {
		t.Errorf("a grant at the copy limit = %v, want ErrInstanceLimit", err)
	}
	if e.held(t, e.p, "spell.water_slicer") != 0 || e.held(t, e.p, natureEssence) != essences {
		t.Error("a grant refused at the copy limit left part of the class behind")
	}

	if _, err := e.l.DismantleInstance(e.ctx, ledger.InstanceDismantleRequest{PlayerID: e.p, ItemID: fireball, UniqueRef: "seed0000000a", Key: "make-room"}); err != nil {
		t.Fatalf("dismantle: %v", err)
	}
	res, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, Payment: payment, Count: 1, Key: "ninth"})
	if err != nil || res.Draws[0].Instance == nil {
		t.Fatalf("the same key after making room = %+v, %v", res, err)
	}
	if e.held(t, e.p, fireball) != 8 || e.held(t, e.p, natureEssence) != essences-2 {
		t.Errorf("after the roll: %d copies, %d nature essence", e.held(t, e.p, fireball), e.held(t, e.p, natureEssence))
	}
}

// TestConcurrentRollsCannotPassTheCopyLimit: eight rolls race for the last slot and one gets it.
func TestConcurrentRollsCannotPassTheCopyLimit(t *testing.T) {
	e := newInstanceEnv(t)
	for i := 0; i < 7; i++ {
		e.seed(t, e.p, fireball, "seed0000000"+string(rune('a'+i)), 0, 1, 30, 31, 30, 20, 8)
	}
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p,
				Payment: []ledger.PaymentEntry{{Item: natureEssence, Amount: 2}}, Count: 1, Key: "race-" + string(rune('a'+i))})
		}(i)
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ledger.ErrInstanceLimit):
			t.Errorf("a losing roll = %v, want ErrInstanceLimit", err)
		}
	}
	if won != 1 || e.held(t, e.p, fireball) != 8 || e.held(t, e.p, natureEssence) != 98 {
		t.Errorf("%d rolls won, %d copies, %d nature essence; want 1, 8 and 98", won, e.held(t, e.p, fireball), e.held(t, e.p, natureEssence))
	}
}

// TestInstanceUpgradeIsOneCommit is design/33's worked answer against Postgres: the materials, the
// copy's attrs, both journals and the roll record land together, and the weights the answer
// carries are the weights the rules disclose for that copy and pot.
func TestInstanceUpgradeIsOneCommit(t *testing.T) {
	e := newInstanceEnv(t)
	ref := e.seed(t, e.p, fireball, "k3f9a2c17d0q", 3, 1, 54, 31, 30, 20, 8)
	pot := mats(fireEssence, 9, waterEssence, 2)
	disclosed := e.set.Instances().Odds(fireball, attrs.Attrs{
		"level": json.RawMessage("3"), "main_kind": json.RawMessage("1"), "main_val": json.RawMessage("54"),
		"s1_kind": json.RawMessage("31"), "s1_val": json.RawMessage("30"), "s2_kind": json.RawMessage("20"), "s2_val": json.RawMessage("8"),
	}, pot)
	events, attrEvents := e.events(t, e.p), e.attrEvents(t, e.p)

	res, err := e.upgrade(e.scripted(t, 28000, 5, 100, 2), e.p, fireball, ref, "up-1", pot)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if res.LevelBefore != 3 || res.LevelAfter != 5 || res.Release != "r42" || len(res.Steps) != 2 {
		t.Fatalf("result = %+v", res)
	}
	want := []int64{5, 1, 66, 31, 39, 20, 8, 5, 9, 0, 0}
	if got := numbersOf(res.Attrs); !reflect.DeepEqual(got, want) {
		t.Errorf("answered attrs = %v, want %v", got, want)
	}
	if got := e.attrsOf(t, e.p, fireball, ref); !reflect.DeepEqual(got, want) {
		t.Errorf("stored attrs = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(res.Steps[0].Odds, disclosed) {
		t.Errorf("the first level rolled with %+v, the rules disclosed %+v", res.Steps[0].Odds, disclosed)
	}
	if r := res.Steps[0].Rolled; r == nil || !r.Unlock || r.Slot != 3 || r.Kind != 5 || r.Value != 9 {
		t.Errorf("level 4 rolled %+v, want an unlock of kind 5 in slot 3 at 9", r)
	}
	if r := res.Steps[1].Rolled; r == nil || r.Unlock || r.Slot != 1 || r.Tier != 90 || r.Add != 9 || r.Value != 39 {
		t.Errorf("level 5 rolled %+v, want slot 1 raised by 9 at tier 90", r)
	}
	// Consumed in item-id order, each with what is left.
	if want := []ledger.ItemMove{{Item: fireEssence, Qty: 9, Total: 91}, {Item: waterEssence, Qty: 2, Total: 98}}; !reflect.DeepEqual(res.Consumed, want) {
		t.Errorf("consumed = %+v, want %+v", res.Consumed, want)
	}
	if e.held(t, e.p, fireEssence) != 91 || e.held(t, e.p, waterEssence) != 98 {
		t.Errorf("essences left: fire %d, water %d", e.held(t, e.p, fireEssence), e.held(t, e.p, waterEssence))
	}
	if got := e.events(t, e.p) - events; got != 2 {
		t.Errorf("inventory_event rows = %d, want 2 (one per material)", got)
	}
	if got := count(t, e.db, e.ctx, `SELECT count(*) FROM inventory_event WHERE player_id = $1::uuid AND reason = 'instance_upgrade'
		AND ref = 'spell.fireball:k3f9a2c17d0q' AND delta < 0`, e.p.String()); got != 2 {
		t.Errorf("material events naming the copy = %d, want 2", got)
	}
	if got := e.attrEvents(t, e.p) - attrEvents; got != 1 {
		t.Errorf("inventory_attr_event rows = %d, want 1", got)
	}
	if got := count(t, e.db, e.ctx, `SELECT count(*) FROM inventory_attr_event WHERE player_id = $1::uuid AND unique_ref = $2
		AND (attrs->>'level')::int = 5 AND reason = 'instance_upgrade'`, e.p.String(), ref); got != 1 {
		t.Errorf("attr events for the copy at level 5 = %d, want 1", got)
	}
	if got := count(t, e.db, e.ctx, `SELECT count(*) FROM instance_roll WHERE player_id = $1::uuid AND unique_ref = $2 AND op = 'upgrade'
		AND release = 'r42' AND jsonb_array_length(result->'steps') = 2 AND (result->>'level_after')::int = 5
		AND result->'steps'->1->'odds'->0->>'weight' = '3800'`, e.p.String(), ref); got != 1 {
		t.Errorf("instance_roll upgrade rows with the steps and their odds = %d, want 1", got)
	}

	// A replay answers the stored result, rolls included, and moves nothing. It would fail on a
	// draw if it rolled: the ledger it runs on has none scripted.
	events, attrEvents = e.events(t, e.p), e.attrEvents(t, e.p)
	again, err := e.upgrade(e.scripted(t), e.p, fireball, ref, "up-1", pot)
	if err != nil || !again.Replayed {
		t.Fatalf("replay = %+v, %v", again, err)
	}
	again.Replayed = false
	a, _ := json.Marshal(again)
	b, _ := json.Marshal(res)
	if string(a) != string(b) {
		t.Errorf("a replay answered\n%s\nthe first call answered\n%s", a, b)
	}
	if e.events(t, e.p) != events || e.attrEvents(t, e.p) != attrEvents || e.rolls(t, e.p, "upgrade") != 1 ||
		e.held(t, e.p, fireEssence) != 91 || !reflect.DeepEqual(e.attrsOf(t, e.p, fireball, ref), want) {
		t.Error("a replayed upgrade moved something")
	}
	// The key belongs to that operation: a dismantle under it is a reuse, not a replay.
	if _, err := e.l.DismantleInstance(e.ctx, ledger.InstanceDismantleRequest{PlayerID: e.p, ItemID: fireball, UniqueRef: ref, Key: "up-1"}); !errors.Is(err, ledger.ErrIdempotencyReuse) {
		t.Errorf("a dismantle under an upgrade's key = %v, want ErrIdempotencyReuse", err)
	}
}

// TestInstanceUpgradeRefusalsChangeNothing: every refusal leaves the item journal, the attrs
// journal, the materials, the copy and the idempotency key exactly as they were.
func TestInstanceUpgradeRefusalsChangeNothing(t *testing.T) {
	e := newInstanceEnv(t)
	other := uuid.New()
	ref := e.seed(t, e.p, fireball, "k3f9a2c17d0q", 3, 1, 54, 31, 30, 20, 8)
	maxed := e.seed(t, e.p, fireball, "maxedmaxed12", 12, 1, 112, 31, 30, 20, 8)
	theirs := e.seed(t, other, fireball, "theirs000001", 3, 1, 54, 31, 30, 20, 8)
	legacy := "spell.emberguard" // held as a plain row from before the item was instanced
	if _, err := e.db.Pool.Exec(e.ctx, `
		INSERT INTO inventory_item (id, player_id, item_id, qty, source) VALUES ($1::uuid, $2::uuid, $3, 1, 'test')`,
		uuid.New().String(), e.p.String(), legacy); err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		item, ref string
		pot       []instances.Material
		want      error
	}{
		"the pot is not exact":            {fireball, ref, mats(fireEssence, 6), ledger.ErrPotNotExact},
		"a copy of an item not held":      {"spell.wave_surge", "nonexistent1", mats(fireEssence, 2), ledger.ErrInstanceNotFound},
		"not a material":                  {fireball, ref, mats("spell.emberguard", 5), ledger.ErrMaterialUnknown},
		"an item that is not instanced":   {fireEssence, ref, mats(fireEssence, 5), ledger.ErrNotInstanced},
		"an item the catalogue lacks":     {"spell.nope", ref, mats(fireEssence, 5), ledger.ErrUnknownItem},
		"a ref nobody holds":              {fireball, "nobodyholds1", mats(fireEssence, 5), ledger.ErrInstanceNotFound},
		"another player's copy":           {fireball, theirs, mats(fireEssence, 5), ledger.ErrInstanceNotFound},
		"the plain row of the item":       {legacy, "", mats(fireEssence, 2), ledger.ErrInvalidRequest},
		"a ref that is not a ref":         {fireball, "K3F9-A2C1", mats(fireEssence, 5), ledger.ErrInvalidRequest},
		"at the maximum level":            {fireball, maxed, mats(fireEssence, 2), ledger.ErrInstanceMaxLevel},
		"a pot past the maximum level":    {fireball, ref, mats(fireEssence, 50, waterEssence, 32), ledger.ErrInstanceMaxLevel},
		"a material twice and inexact":    {fireball, ref, mats(fireEssence, 2, fireEssence, 4), ledger.ErrPotNotExact},
		"an empty pot":                    {fireball, ref, nil, ledger.ErrPotNotExact},
		"an empty pot at the maximum":     {fireball, maxed, nil, ledger.ErrInstanceMaxLevel},
		"a negative quantity":             {fireball, ref, mats(fireEssence, -5), ledger.ErrInvalidPot},
		"a material with a zero quantity": {fireball, ref, mats(fireEssence, 0), ledger.ErrPotNotExact},
		"zero of something unknown":       {fireball, ref, mats("nope", 0), ledger.ErrPotNotExact},
		"something that is not an id":     {fireball, ref, mats("NOT AN ID", 5), ledger.ErrMaterialUnknown},
	} {
		events, attrEvents := e.events(t, e.p), e.attrEvents(t, e.p)
		key := "refused-" + strings.ReplaceAll(name, " ", "-")
		key = strings.ReplaceAll(key, "'", "")
		_, err := e.upgrade(e.scripted(t), e.p, tc.item, tc.ref, key, tc.pot)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
		if e.events(t, e.p) != events || e.attrEvents(t, e.p) != attrEvents {
			t.Errorf("%s: a refused upgrade wrote to a journal", name)
		}
		if e.held(t, e.p, fireEssence) != 100 || e.held(t, e.p, waterEssence) != 100 {
			t.Errorf("%s: a refused upgrade spent materials", name)
		}
		if e.keyUsed(t, e.p, key) {
			t.Errorf("%s: a refused upgrade burnt its key", name)
		}
	}
	if got := e.attrsOf(t, e.p, fireball, ref); !reflect.DeepEqual(got, []int64{3, 1, 54, 31, 30, 20, 8, 0, 0, 0, 0}) {
		t.Errorf("the copy changed: %v", got)
	}
	if got := e.attrsOf(t, other, fireball, theirs); !reflect.DeepEqual(got, []int64{3, 1, 54, 31, 30, 20, 8, 0, 0, 0, 0}) {
		t.Errorf("another player's copy changed: %v", got)
	}
	if e.rolls(t, e.p, "upgrade") != 0 {
		t.Error("a refused upgrade left a roll record")
	}

	// A player who cannot pay: an exact pot of materials they do not hold.
	poor := uuid.New()
	poorRef := e.seed(t, poor, fireball, "poorplayer01", 3, 1, 54, 31, 30, 20, 8)
	if _, err := grantOf(e.ctx, e.l, poor, "loot.resource.fire_essence", "one-essence", false); err != nil {
		t.Fatal(err)
	}
	events := e.events(t, poor)
	for name, pot := range map[string][]instances.Material{
		"too few of one material": mats(fireEssence, 5),
		"none of the other":       mats(fireEssence, 1, waterEssence, 4),
	} {
		if _, err := e.upgrade(e.scripted(t), poor, fireball, poorRef, "poor", pot); !errors.Is(err, ledger.ErrInsufficientItems) {
			t.Errorf("%s: err = %v, want ErrInsufficientItems", name, err)
		}
		if e.events(t, poor) != events || e.held(t, poor, fireEssence) != 1 || e.keyUsed(t, poor, "poor") {
			t.Errorf("%s: an upgrade the player could not pay for changed something", name)
		}
	}
	if got := e.attrsOf(t, poor, fireball, poorRef)[0]; got != 3 {
		t.Errorf("the unpaid copy is level %d, want 3", got)
	}

	// Legs of one material are one quantity: 2 + 3 fire and a leg of zero water is the 5 that
	// level 3 costs, taken as one movement of 5.
	split, err := e.upgrade(e.scripted(t, 0, 0), e.p, fireball, ref, "split", mats(fireEssence, 2, waterEssence, 0, fireEssence, 3))
	if err != nil || split.LevelAfter != 4 {
		t.Fatalf("a pot split over two legs = %+v, %v", split, err)
	}
	if want := []ledger.ItemMove{{Item: fireEssence, Qty: 5, Total: 95}}; !reflect.DeepEqual(split.Consumed, want) {
		t.Errorf("consumed = %+v, want %+v", split.Consumed, want)
	}
	if got := count(t, e.db, e.ctx, `SELECT count(*) FROM inventory_event WHERE player_id = $1::uuid AND reason = 'instance_upgrade'`, e.p.String()); got != 1 {
		t.Errorf("material events = %d, want 1: the two legs are one movement", got)
	}
	ref = e.seed(t, e.p, fireball, "k3f9a2c17d1q", 3, 1, 54, 31, 30, 20, 8)

	// The pot refusal carries the totals that would have been accepted.
	_, err = e.upgrade(e.l, e.p, fireball, ref, "inexact", mats(fireEssence, 6))
	var inexact *instances.PotError
	if !errors.As(err, &inexact) || !reflect.DeepEqual(inexact.ValidTotals[:3], []int64{5, 11, 18}) {
		t.Errorf("pot error = %v, want valid totals starting 5, 11, 18", err)
	}
}

// TestConcurrentUpgradesOfOneCopySerialise: eight upgrades of one level-0 copy race, each with
// the cost of exactly one level from 0. They serialise on the copy's row: the first lands, and
// each of the others then finds a level-1 copy for which its pot is no longer exact. Had two of
// them read level 0 together, both would have spent and the copy would have been rolled twice.
func TestConcurrentUpgradesOfOneCopySerialise(t *testing.T) {
	e := newInstanceEnv(t)
	ref := e.seed(t, e.p, fireball, "racecopy0001", 0, 1, 30, 31, 30, 20, 8)

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = e.upgrade(e.l, e.p, fireball, ref, "race-"+string(rune('a'+i)), mats(fireEssence, 2))
		}(i)
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ledger.ErrPotNotExact):
			t.Errorf("a losing upgrade = %v, want ErrPotNotExact", err)
		}
	}
	if won != 1 {
		t.Errorf("%d upgrades landed, want 1", won)
	}
	if got := e.attrsOf(t, e.p, fireball, ref)[0]; got != 1 {
		t.Errorf("level = %d, want 1", got)
	}
	if e.held(t, e.p, fireEssence) != 98 || e.rolls(t, e.p, "upgrade") != 1 {
		t.Errorf("fire essence = %d, upgrade rolls = %d; want 98 and 1", e.held(t, e.p, fireEssence), e.rolls(t, e.p, "upgrade"))
	}
}

// TestInstanceUpgradeStormOnOneKey: eight identical requests under one key upgrade once and all
// answer the same rolls.
func TestInstanceUpgradeStormOnOneKey(t *testing.T) {
	e := newInstanceEnv(t)
	ref := e.seed(t, e.p, fireball, "stormcopy001", 0, 1, 30, 31, 30, 20, 8)

	var wg sync.WaitGroup
	results := make([]ledger.InstanceUpgradeResult, 8)
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = e.upgrade(e.l, e.p, fireball, ref, "one-key", mats(fireEssence, 2, waterEssence, 3))
		}(i)
	}
	wg.Wait()
	applied := 0
	var first string
	for i, err := range errs {
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if !results[i].Replayed {
			applied++
		}
		results[i].Replayed = false
		raw, _ := json.Marshal(results[i])
		if first == "" {
			first = string(raw)
		} else if string(raw) != first {
			t.Errorf("request %d answered a different result", i)
		}
	}
	if applied != 1 || e.held(t, e.p, fireEssence) != 98 || e.held(t, e.p, waterEssence) != 97 || e.rolls(t, e.p, "upgrade") != 1 {
		t.Errorf("applied = %d, fire = %d, water = %d, rolls = %d; want 1, 98, 97, 1",
			applied, e.held(t, e.p, fireEssence), e.held(t, e.p, waterEssence), e.rolls(t, e.p, "upgrade"))
	}
	if got := e.attrsOf(t, e.p, fireball, ref)[0]; got != 2 {
		t.Errorf("level = %d, want 2", got)
	}
}

// TestInstanceDismantle: the copy is deleted, the item's dismantle list is granted, both are
// journalled, a replay does neither again, and a copy that is not the caller's is not found.
func TestInstanceDismantle(t *testing.T) {
	e := newInstanceEnv(t)
	other := uuid.New()
	ref := e.seed(t, e.p, fireball, "dismantle001", 5, 1, 66, 31, 39, 20, 8, 5, 9)
	keep := e.seed(t, e.p, fireball, "keepthisone1", 0, 1, 30, 31, 30, 20, 8)
	theirs := e.seed(t, other, fireball, "theirs000001", 0, 1, 30, 31, 30, 20, 8)

	for name, tc := range map[string]struct {
		item, ref string
		want      error
	}{
		"a ref nobody holds":            {fireball, "nobodyholds1", ledger.ErrInstanceNotFound},
		"another player's copy":         {fireball, theirs, ledger.ErrInstanceNotFound},
		"an item that is not instanced": {fireEssence, ref, ledger.ErrNotInstanced},
		"an item the catalogue lacks":   {"spell.nope", ref, ledger.ErrUnknownItem},
		"no ref":                        {fireball, "", ledger.ErrInvalidRequest},
	} {
		events := e.events(t, e.p)
		key := "refused-" + strings.ReplaceAll(strings.ReplaceAll(name, " ", "-"), "'", "")
		if _, err := e.l.DismantleInstance(e.ctx, ledger.InstanceDismantleRequest{PlayerID: e.p, ItemID: tc.item, UniqueRef: tc.ref, Key: key}); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
		if e.events(t, e.p) != events || e.held(t, e.p, fireEssence) != 100 || e.held(t, e.p, fireball) != 2 || e.keyUsed(t, e.p, key) {
			t.Errorf("%s: a refused dismantle changed something", name)
		}
	}
	if e.held(t, other, fireball) != 1 {
		t.Error("another player's copy was touched")
	}

	events := e.events(t, e.p)
	res, err := e.l.DismantleInstance(e.ctx, ledger.InstanceDismantleRequest{PlayerID: e.p, ItemID: fireball, UniqueRef: ref, Key: "dismantle"})
	if err != nil {
		t.Fatalf("dismantle: %v", err)
	}
	if want := []ledger.ItemMove{{Item: fireEssence, Qty: 1, Total: 101}}; !reflect.DeepEqual(res.Items, want) {
		t.Errorf("granted = %+v, want %+v", res.Items, want)
	}
	if e.held(t, e.p, fireball) != 1 || e.held(t, e.p, fireEssence) != 101 {
		t.Errorf("after: %d copies, %d fire essence; want 1 and 101", e.held(t, e.p, fireball), e.held(t, e.p, fireEssence))
	}
	if got := e.attrsOf(t, e.p, fireball, keep)[0]; got != 0 {
		t.Errorf("the other copy changed: level %d", got)
	}
	if got := e.events(t, e.p) - events; got != 2 {
		t.Errorf("inventory_event rows = %d, want 2 (the copy out, the essence in)", got)
	}
	if got := count(t, e.db, e.ctx, `SELECT count(*) FROM inventory_event WHERE player_id = $1::uuid AND item_id = $2 AND unique_ref = $3
		AND delta = -1 AND reason = 'instance_dismantle'`, e.p.String(), fireball, ref); got != 1 {
		t.Errorf("journal rows for the copy leaving = %d, want 1", got)
	}

	events = e.events(t, e.p)
	again, err := e.l.DismantleInstance(e.ctx, ledger.InstanceDismantleRequest{PlayerID: e.p, ItemID: fireball, UniqueRef: ref, Key: "dismantle"})
	if err != nil || !again.Replayed || !reflect.DeepEqual(again.Items, res.Items) {
		t.Fatalf("replay = %+v, %v", again, err)
	}
	if e.events(t, e.p) != events || e.held(t, e.p, fireEssence) != 101 {
		t.Error("a replayed dismantle granted again")
	}
	// A new key for the copy that is gone is not a second payout.
	if _, err := e.l.DismantleInstance(e.ctx, ledger.InstanceDismantleRequest{PlayerID: e.p, ItemID: fireball, UniqueRef: ref, Key: "again"}); !errors.Is(err, ledger.ErrInstanceNotFound) {
		t.Errorf("dismantling a copy twice = %v, want ErrInstanceNotFound", err)
	}
	if e.held(t, e.p, fireEssence) != 101 {
		t.Error("dismantling a copy twice paid twice")
	}
}

// TestConcurrentDismantlesPayOnce: eight dismantles of one copy under different keys pay once.
func TestConcurrentDismantlesPayOnce(t *testing.T) {
	e := newInstanceEnv(t)
	ref := e.seed(t, e.p, fireball, "dismantle001", 0, 1, 30, 31, 30, 20, 8)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = e.l.DismantleInstance(e.ctx, ledger.InstanceDismantleRequest{PlayerID: e.p, ItemID: fireball, UniqueRef: ref, Key: "race-" + string(rune('a'+i))})
		}(i)
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ledger.ErrInstanceNotFound):
			t.Errorf("a losing dismantle = %v, want ErrInstanceNotFound", err)
		}
	}
	if won != 1 || e.held(t, e.p, fireEssence) != 101 || e.held(t, e.p, fireball) != 0 {
		t.Errorf("%d dismantles won, fire essence = %d, copies = %d; want 1, 101, 0", won, e.held(t, e.p, fireEssence), e.held(t, e.p, fireball))
	}
}

// rosterEntry and the two limits are the Allocator's rules for a signed roster's item list
// (services/allocator/internal/api/roster.go), restated because that package is internal to
// another module.
var rosterEntry = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)

const (
	rosterMaxEntries     = 128
	rosterMaxEntryLength = 128
)

// TestInstanceReads: the inventory carries refs, the game server's read lists held ids and copies,
// and the roster read puts each copy's descriptor after its item's id, inside the roster's limits.
func TestInstanceReads(t *testing.T) {
	e := newInstanceEnv(t)
	other, nobody := uuid.New(), uuid.New()
	e.seed(t, e.p, "spell.flame_sigil", "k3f9a2c17d0q", 3, 1, 54, 31, 30, 20, 8)
	e.seed(t, e.p, "spell.flame_sigil", "a000000000zz", 12, 4, 154, 54, 275, 3, 180, 20, 55, 21, 120)
	e.seed(t, e.p, fireball, "b00000000001", 0, 5, 12, 21, 15, 22, 3)
	e.seed(t, other, fireball, "theirs000001", 1, 1, 30, 31, 30, 20, 8)
	// A plain row of an instanced item: held as a baseline, with no copy to describe.
	if _, err := e.db.Pool.Exec(e.ctx, `
		INSERT INTO inventory_item (id, player_id, item_id, qty, source) VALUES ($1::uuid, $2::uuid, 'spell.emberguard', 1, 'test')`,
		uuid.New().String(), e.p.String()); err != nil {
		t.Fatal(err)
	}

	// The player's own inventory: sorted by item then ref, every row with its unique_ref.
	rows, err := e.l.Inventory(e.ctx, e.p)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range rows {
		got = append(got, row.Item+"|"+row.UniqueRef)
		if strings.HasPrefix(row.Item, "resource.") != (row.UniqueRef == "" && row.Stackable) {
			t.Errorf("row %s|%s stackable=%v: a stack is a plain row and a copy is not", row.Item, row.UniqueRef, row.Stackable)
		}
	}
	want := []string{"resource.fire_essence|", "resource.nature_essence|", "resource.water_essence|",
		"spell.emberguard|", "spell.fireball|b00000000001", "spell.flame_sigil|a000000000zz", "spell.flame_sigil|k3f9a2c17d0q"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("inventory rows = %v\nwant %v", got, want)
	}
	if n := numbersOf(rows[6].Attrs); !reflect.DeepEqual(n, []int64{3, 1, 54, 31, 30, 20, 8, 0, 0, 0, 0}) {
		t.Errorf("a copy's attrs in the inventory = %v", n)
	}

	// The game server's read.
	held, copies, err := e.l.Instances(e.ctx, e.p, "spell.")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"spell.emberguard", "spell.fireball", "spell.flame_sigil"}; !reflect.DeepEqual(held, want) {
		t.Errorf("held = %v, want %v", held, want)
	}
	if len(copies) != 3 || copies[0].UniqueRef != "b00000000001" || copies[1].UniqueRef != "a000000000zz" || copies[2].UniqueRef != "k3f9a2c17d0q" {
		t.Errorf("copies = %+v", copies)
	}
	if held, copies, err := e.l.Instances(e.ctx, nobody, "spell."); err != nil || held == nil || copies == nil || len(held)+len(copies) != 0 {
		t.Errorf("a player who holds nothing = %v, %v, %v; want two empty lists", held, copies, err)
	}

	// The roster read.
	owned, err := e.l.OwnedItems(e.ctx, []uuid.UUID{e.p, other, nobody}, "spell.")
	if err != nil {
		t.Fatal(err)
	}
	wantOwned := []string{
		"spell.emberguard",
		"spell.fireball", "spell.fireball:b00000000001:0.5.12.21.15.22.3.0.0.0.0",
		"spell.flame_sigil", "spell.flame_sigil:a000000000zz:12.4.154.54.275.3.180.20.55.21.120",
		"spell.flame_sigil:k3f9a2c17d0q:3.1.54.31.30.20.8.0.0.0.0",
	}
	if !reflect.DeepEqual(owned[e.p.String()], wantOwned) {
		t.Errorf("owned = %q\nwant %q", owned[e.p.String()], wantOwned)
	}
	if want := []string{"spell.fireball", "spell.fireball:theirs000001:1.1.30.31.30.20.8.0.0.0.0"}; !reflect.DeepEqual(owned[other.String()], want) {
		t.Errorf("the other player's list = %q, want %q", owned[other.String()], want)
	}
	if list, ok := owned[nobody.String()]; !ok || list == nil || len(list) != 0 {
		t.Errorf("a player who holds nothing = %v, want an empty list", list)
	}
	for _, list := range owned {
		for _, entry := range list {
			if !rosterEntry.MatchString(entry) || len(entry) > rosterMaxEntryLength {
				t.Errorf("%q is not a roster entry", entry)
			}
		}
	}

	// A full collection: nine items at eight copies each is 9 ids and 72 descriptors, inside the
	// roster's 128 entries.
	full := uuid.New()
	for _, item := range e.set.Instances().Items() {
		for i := 0; i < 8; i++ {
			e.seed(t, full, item, "full0000000"+string(rune('a'+i)), 12, 255, 10000, 255, 10000, 255, 10000, 255, 10000, 255, 10000)
		}
	}
	owned, err = e.l.OwnedItems(e.ctx, []uuid.UUID{full}, "spell.")
	if err != nil {
		t.Fatal(err)
	}
	list := owned[full.String()]
	if len(list) != 81 || len(list) > rosterMaxEntries {
		t.Errorf("a full collection lists %d entries, want 81", len(list))
	}
	for _, entry := range list {
		if !rosterEntry.MatchString(entry) || len(entry) > rosterMaxEntryLength {
			t.Errorf("%q (%d characters) is not a roster entry", entry, len(entry))
		}
	}
}

// TestInstanceRollIsAppendOnly: the roll record is a journal.
func TestInstanceRollIsAppendOnly(t *testing.T) {
	e := newInstanceEnv(t)
	if _, err := grantOf(e.ctx, e.l, e.p, "starter.kit", "kit", false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Pool.Exec(e.ctx, `UPDATE instance_roll SET release = 'x' WHERE player_id = $1::uuid`, e.p.String()); err == nil ||
		!strings.Contains(err.Error(), "append-only") {
		t.Errorf("UPDATE instance_roll = %v, want the append-only refusal", err)
	}
	if _, err := e.db.Pool.Exec(e.ctx, `DELETE FROM instance_roll WHERE player_id = $1::uuid`, e.p.String()); err == nil ||
		!strings.Contains(err.Error(), "append-only") {
		t.Errorf("DELETE FROM instance_roll = %v, want the append-only refusal", err)
	}
}

// TestInternalAttrRoutesCannotReachACopy: the game server's attrs, advance and consume calls act
// on the plain row of an item, so a copy's rolled attributes change through an upgrade only.
func TestInternalAttrRoutesCannotReachACopy(t *testing.T) {
	e := newInstanceEnv(t)
	ref := e.seed(t, e.p, fireball, "k3f9a2c17d0q", 3, 1, 54, 31, 30, 20, 8)
	if _, err := e.l.SetAttrs(e.ctx, ledger.AttrsRequest{PlayerID: e.p, ItemID: fireball, Set: attrs.P("level", 12), Key: "set", Reason: "test"}); !errors.Is(err, ledger.ErrItemNotHeld) {
		t.Errorf("SetAttrs on an item held only as copies = %v, want ErrItemNotHeld", err)
	}
	if _, err := e.l.AdvanceAttr(e.ctx, ledger.AdvanceRequest{PlayerID: e.p, ItemID: fireball, Advance: attrs.Advance{Field: "main_val", By: 100}, Key: "adv", Reason: "test"}); !errors.Is(err, ledger.ErrItemNotHeld) {
		t.Errorf("AdvanceAttr on an item held only as copies = %v, want ErrItemNotHeld", err)
	}
	if _, err := e.l.Consume(e.ctx, ledger.ConsumeRequest{PlayerID: e.p, ItemID: fireball, Qty: 1, Key: "eat", Reason: "test"}); !errors.Is(err, ledger.ErrInsufficientItems) {
		t.Errorf("Consume of an item held only as copies = %v, want ErrInsufficientItems", err)
	}
	if got := e.attrsOf(t, e.p, fireball, ref); !reflect.DeepEqual(got, []int64{3, 1, 54, 31, 30, 20, 8, 0, 0, 0, 0}) {
		t.Errorf("the copy changed: %v", got)
	}
}

// --- the routes, over the real store ---

func (e *instanceEnv) deps() api.Deps {
	return api.Deps{Ledger: e.l, Instances: e.l, Possessions: e.l, Rules: func() *rules.Set { return e.set }}
}

func (e *instanceEnv) asPlayer(player uuid.UUID, h http.Handler, method, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/", strings.NewReader(body)).WithContext(auth.WithIdentity(e.ctx, &auth.Identity{Subject: player}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type errorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	ValidTotals []int64 `json:"valid_totals"`
}

// TestInstanceRoutes: the rules route discloses the block the upgrade rolls with, the upgrade
// answers the documented body, and each refusal is its code in the service's envelope.
func TestInstanceRoutes(t *testing.T) {
	e := newInstanceEnv(t)
	other := uuid.New()
	ref := e.seed(t, e.p, fireball, "k3f9a2c17d0q", 3, 1, 54, 31, 30, 20, 8)
	theirs := e.seed(t, other, fireball, "theirs000001", 3, 1, 54, 31, 30, 20, 8)
	d := e.deps()

	// Rules: the release and the block, and the block parses back into the same rules.
	rec := e.asPlayer(e.p, api.PlayerInstanceRules(d), http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("rules = %d %s", rec.Code, rec.Body.String())
	}
	var disclosed struct {
		Release   string                `json:"release"`
		ItemAttrs map[string]attrs.Spec `json:"item_attrs"`
		Instances json.RawMessage       `json:"instances"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &disclosed); err != nil {
		t.Fatal(err)
	}
	if disclosed.Release != "r42" {
		t.Errorf("release = %q, want r42", disclosed.Release)
	}
	// The attributes a copy is stored in are disclosed with their bounds, and only those.
	if len(disclosed.ItemAttrs) != len(instanceFields) || disclosed.ItemAttrs["s4_kind"].Max == nil || *disclosed.ItemAttrs["s4_kind"].Max != 255 ||
		disclosed.ItemAttrs["level"].Type != "integer" {
		t.Errorf("item_attrs = %+v, want the eleven fields of a copy with their bounds", disclosed.ItemAttrs)
	}
	// Everything a client needs to work the odds out is in the block.
	var block map[string]json.RawMessage
	if err := json.Unmarshal(disclosed.Instances, &block); err != nil {
		t.Fatal(err)
	}
	for _, member := range []string{"max_per_item", "fields", "tiers", "kinds", "materials", "upgrade", "items"} {
		if _, ok := block[member]; !ok {
			t.Errorf("the disclosed block has no %q", member)
		}
	}
	for _, part := range []string{`"group":"power"`, `"unlock_every":4`, `"base_weight":100`, `"affinity_gain":3`, `"cost":{"base":2,"step":1}`,
		`"scale":{"flow":600,"power":700}`, `"affinity":[{"group":"power","weight":100},{"group":"player_power","weight":100}]`, `"secondary_count":[{"count":2,"weight":70}`} {
		if !strings.Contains(string(disclosed.Instances), part) {
			t.Errorf("the disclosed block does not contain %s", part)
		}
	}
	parsed, problems := instances.Parse(disclosed.Instances, e.set.ItemAttrs(), func(id string) (bool, bool) {
		it, ok := e.set.Item(id)
		return it.Stackable, ok
	})
	if len(problems) > 0 || string(parsed.Document()) != string(e.set.Instances().Document()) {
		t.Errorf("the disclosed block is not the rules in force: %v", problems)
	}
	// A deployment with no block answers null, not an error.
	bare, err := rules.LoadEnv("coin", `[{"id":"x","stackable":true}]`, `{"c":[{"currency":"coin","amount":1}]}`, "")
	if err != nil {
		t.Fatal(err)
	}
	rec = e.asPlayer(e.p, api.PlayerInstanceRules(api.Deps{Rules: func() *rules.Set { return bare }}), http.MethodGet, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"instances":null`) {
		t.Errorf("rules with no block = %d %s", rec.Code, rec.Body.String())
	}

	upgrade := api.PlayerInstanceUpgrade(d)
	body := func(item, ref, key, materials string) string {
		return `{"item":"` + item + `","unique_ref":"` + ref + `","idempotency_key":"` + key + `","materials":` + materials + `}`
	}
	for name, tc := range map[string]struct {
		body   string
		status int
		code   string
	}{
		"not JSON":              {`{`, 400, "invalid_body"},
		"an unknown member":     {`{"item":"spell.fireball","unique_ref":"k3f9a2c17d0q","materials":[],"level":12}`, 400, "invalid_body"},
		"no materials":          {body(fireball, ref, "k1", `[]`), 422, "pot_not_exact"},
		"a negative amount":     {body(fireball, ref, "k0", `[{"item":"resource.fire_essence","amount":-5}]`), 400, "invalid_request"},
		"a bad ref":             {body(fireball, "NOT A REF", "k2", `[{"item":"resource.fire_essence","amount":5}]`), 400, "invalid_request"},
		"another player's copy": {body(fireball, theirs, "k3", `[{"item":"resource.fire_essence","amount":5}]`), 404, "instance_not_found"},
		"a ref nobody holds":    {body(fireball, "nobodyholds1", "k4", `[{"item":"resource.fire_essence","amount":5}]`), 404, "instance_not_found"},
		"too few materials":     {body(fireball, ref, "k5", `[{"item":"resource.fire_essence","amount":101}]`), 409, "insufficient_items"},
		"an unknown item":       {body("spell.nope", ref, "k6", `[{"item":"resource.fire_essence","amount":5}]`), 422, "unknown_item"},
		"not instanced":         {body(fireEssence, ref, "k7", `[{"item":"resource.fire_essence","amount":5}]`), 422, "not_instanced"},
		"not a material":        {body(fireball, ref, "k8", `[{"item":"spell.emberguard","amount":5}]`), 422, "material_unknown"},
		"an inexact pot":        {body(fireball, ref, "k9", `[{"item":"resource.fire_essence","amount":6}]`), 422, "pot_not_exact"},
	} {
		rec := e.asPlayer(e.p, upgrade, http.MethodPost, tc.body)
		var env errorEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		if rec.Code != tc.status || env.Error.Code != tc.code {
			t.Errorf("%s: %d %s, want %d %s (%s)", name, rec.Code, env.Error.Code, tc.status, tc.code, rec.Body.String())
		}
		if tc.code == "pot_not_exact" && !reflect.DeepEqual(env.ValidTotals[:3], []int64{5, 11, 18}) {
			t.Errorf("pot_not_exact carries valid_totals %v, want them starting 5, 11, 18", env.ValidTotals)
		}
		// The two not-found answers must be the same words: nothing tells another player's copy
		// from one that does not exist.
		if tc.code == "instance_not_found" && strings.Contains(env.Error.Message, "theirs") {
			t.Errorf("%s: the message names the ref: %q", name, env.Error.Message)
		}
	}
	if e.held(t, e.p, fireEssence) != 100 {
		t.Error("a refused upgrade spent materials")
	}

	// The documented answer.
	rec = e.asPlayer(e.p, upgrade, http.MethodPost, body(fireball, ref, "up",
		`[{"item":"resource.fire_essence","amount":9},{"item":"resource.water_essence","amount":2}]`))
	if rec.Code != http.StatusOK {
		t.Fatalf("upgrade = %d %s", rec.Code, rec.Body.String())
	}
	var answer struct {
		PlayerID    string           `json:"player_id"`
		Item        string           `json:"item"`
		UniqueRef   string           `json:"unique_ref"`
		Release     string           `json:"release"`
		LevelBefore int64            `json:"level_before"`
		LevelAfter  int64            `json:"level_after"`
		Steps       []instances.Step `json:"steps"`
		Attrs       map[string]int64 `json:"attrs"`
		Consumed    []ledger.ItemMove
		Replayed    *bool `json:"replayed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if answer.PlayerID != e.p.String() || answer.Item != fireball || answer.UniqueRef != ref || answer.Release != "r42" ||
		answer.LevelBefore != 3 || answer.LevelAfter != 5 || len(answer.Steps) != 2 || len(answer.Attrs) != 11 ||
		len(answer.Consumed) != 2 || answer.Replayed == nil || *answer.Replayed {
		t.Errorf("answer = %s", rec.Body.String())
	}
	if answer.Steps[0].Level != 4 || answer.Steps[0].Rolled == nil || !answer.Steps[0].Rolled.Unlock || len(answer.Steps[0].Odds) != 9 {
		t.Errorf("level 4 = %+v, want an unlock among nine kinds", answer.Steps[0])
	}
	rec = e.asPlayer(e.p, upgrade, http.MethodPost, body(fireball, ref, "up",
		`[{"item":"resource.fire_essence","amount":9},{"item":"resource.water_essence","amount":2}]`))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"replayed":true`) || e.held(t, e.p, fireEssence) != 91 {
		t.Errorf("replay = %d %s", rec.Code, rec.Body.String())
	}

	// Dismantle.
	dismantle := api.PlayerInstanceDismantle(d)
	rec = e.asPlayer(e.p, dismantle, http.MethodPost, `{"item":"spell.fireball","unique_ref":"`+theirs+`","idempotency_key":"d1"}`)
	if rec.Code != http.StatusNotFound || e.held(t, other, fireball) != 1 {
		t.Errorf("dismantling another player's copy = %d %s", rec.Code, rec.Body.String())
	}
	rec = e.asPlayer(e.p, dismantle, http.MethodPost, `{"item":"spell.fireball","unique_ref":"`+ref+`","idempotency_key":"d2"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"items":[{"item":"resource.fire_essence","qty":1,"total":92}]`) ||
		!strings.Contains(rec.Body.String(), `"replayed":false`) {
		t.Errorf("dismantle = %d %s", rec.Code, rec.Body.String())
	}

	// The roll route: a draw of an instanced item carries its copy, and the copy limit is its code.
	roll := api.PlayerRoll(d)
	rec = e.asPlayer(e.p, roll, http.MethodPost, `{"payment":[{"item":"resource.nature_essence","amount":2}],"idempotency_key":"brew"}`)
	var rolled struct {
		Draws []struct {
			Item     string `json:"item"`
			Instance *struct {
				UniqueRef string           `json:"unique_ref"`
				Attrs     map[string]int64 `json:"attrs"`
			} `json:"instance"`
		} `json:"draws"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rolled); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("roll = %d %s", rec.Code, rec.Body.String())
	}
	if len(rolled.Draws) != 1 || rolled.Draws[0].Instance == nil || !refPattern.MatchString(rolled.Draws[0].Instance.UniqueRef) || len(rolled.Draws[0].Instance.Attrs) != 11 {
		t.Errorf("roll = %s", rec.Body.String())
	}
	for i := 0; i < 7; i++ {
		e.seed(t, e.p, fireball, "seed0000000"+string(rune('a'+i)), 0, 1, 30, 31, 30, 20, 8)
	}
	rec = e.asPlayer(e.p, roll, http.MethodPost, `{"payment":[{"item":"resource.nature_essence","amount":2}],"idempotency_key":"brew-9"}`)
	var env errorEnvelope
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if rec.Code != http.StatusConflict || env.Error.Code != "instance_limit" || e.held(t, e.p, natureEssence) != 98 {
		t.Errorf("a roll at the copy limit = %d %s, nature essence %d", rec.Code, rec.Body.String(), e.held(t, e.p, natureEssence))
	}

	// The inventory route carries unique_ref on every row.
	rec = e.asPlayer(e.p, api.PlayerInventory(d), http.MethodGet, "")
	var inv struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &inv); err != nil {
		t.Fatal(err)
	}
	for _, row := range inv.Items {
		if _, ok := row["unique_ref"]; !ok {
			t.Errorf("an inventory row has no unique_ref: %v", row)
		}
	}

	// The game server's read, through the route table so the path parameter is real.
	mux := http.NewServeMux()
	for _, rt := range api.Routes() {
		if rt.Path == api.InternalPrefix+"/players/{player_id}/instances" {
			mux.Handle(rt.Pattern(), api.Handlers(d)[rt.Pattern()])
		}
	}
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	rec = get("/internal/economy/players/" + other.String() + "/instances?prefix=spell.")
	var read struct {
		PlayerID  string            `json:"player_id"`
		Held      []string          `json:"held"`
		Instances []ledger.Instance `json:"instances"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &read); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("instances read = %d %s", rec.Code, rec.Body.String())
	}
	if read.PlayerID != other.String() || !reflect.DeepEqual(read.Held, []string{fireball}) || len(read.Instances) != 1 ||
		read.Instances[0].UniqueRef != theirs || read.Instances[0].Attrs.Int("main_val") != 54 {
		t.Errorf("instances read = %s", rec.Body.String())
	}
	for name, path := range map[string]string{
		"no prefix":      "/internal/economy/players/" + other.String() + "/instances",
		"a long prefix":  "/internal/economy/players/" + other.String() + "/instances?prefix=" + strings.Repeat("s", 65),
		"a wild prefix":  "/internal/economy/players/" + other.String() + "/instances?prefix=spell%25",
		"not a uuid":     "/internal/economy/players/someone/instances?prefix=spell.",
		"the nil player": "/internal/economy/players/00000000-0000-0000-0000-000000000000/instances?prefix=spell.",
	} {
		if rec := get(path); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, rec.Code, rec.Body.String())
		}
	}
	rec = get("/internal/economy/players/" + uuid.New().String() + "/instances?prefix=spell.")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"held":[]`) || !strings.Contains(rec.Body.String(), `"instances":[]`) {
		t.Errorf("a player who holds nothing = %d %s", rec.Code, rec.Body.String())
	}
}
