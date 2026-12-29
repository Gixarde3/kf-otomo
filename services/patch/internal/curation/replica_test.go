package curation

import (
	"context"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/patch/internal/recording"
	"github.com/otomo-live/otomo/services/patch/internal/testdb"
)

// Two copies of Patch on one database, one holding older rules than the other: the rolling
// deploy (of the code or of a release) that design/38-replica-audit.md risk 3 is about.

func copyOn(t *testing.T, pool *pgxpool.Pool, id string, headAt time.Time, body string) *Service {
	t.Helper()
	doc, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Rules: NewHolder(), Store: NewStore(pool), WorkerID: id, Now: func() time.Time { return t0 }}
	s.Rules.Publish(State{Document: doc, Version: 1, HeadAt: headAt, LoadedAt: t0})
	return s
}

func snapshotNames(t *testing.T, s *Store) []string {
	t.Helper()
	snaps, err := s.Snapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range snaps {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func TestAnOlderCopyNeverDropsTheListOfANewerOneAndTheSweepSparesIt(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	insert(t, pool,
		seed{id: "in-a", age: time.Minute, tags: []string{"a"}},
		seed{id: "in-b", age: 2 * time.Minute, tags: []string{"b"}},
		seed{id: "free", age: 3 * time.Minute})

	headOld := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	headNew := headOld.Add(time.Hour)
	listA, listB := named("a", true, `{"tag":{"equals":"a"}}`), named("b", true, `{"tag":{"equals":"b"}}`)
	newer := copyOn(t, pool, "00000000000000b2", headNew, ruleDoc(listA, listB))
	older := copyOn(t, pool, "00000000000000a1", headOld, ruleDoc(listA))

	newer.Pass(ctx)
	if got := snapshotNames(t, newer.Store); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("after the newer copy's pass: %v", got)
	}

	// The older copy sees a live copy with newer rules and leaves refresh and prune to it.
	older.Pass(ctx)
	if got := snapshotNames(t, older.Store); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("the older copy pruned the newer copy's list: %v", got)
	}
	// It still serves what is stored for the rules it has.
	if got, ok := older.List("a"); !ok || !reflect.DeepEqual(got, []string{"in-a"}) {
		t.Errorf("older copy serves a = %v, %v", got, ok)
	}

	// The store refuses the same writes per row, for a newer copy that turns up after the
	// older one checked in.
	genOld := Generation{Engine: EngineVersion, RulesAt: headOld}
	if err := older.Store.Prune(ctx, []string{"a"}, genOld); err != nil {
		t.Fatal(err)
	}
	if got := snapshotNames(t, older.Store); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("Prune with older rules deleted a newer list: %v", got)
	}
	edited := rule(t, named("b", true, ""))
	if out, err := older.Store.Refresh(ctx, edited, genOld, t0.Add(time.Second)); err != nil || out != Superseded {
		t.Errorf("Refresh with older rules over a newer snapshot = %v, %v; want Superseded", out, err)
	}
	if snaps, _ := older.Store.Snapshots(ctx); !reflect.DeepEqual(snaps["b"].IDs, []string{"in-b"}) {
		t.Errorf("list b was rewritten: %v", snaps["b"].IDs)
	}

	// The retention sweep, run with nothing in its own protected set (an older copy's view),
	// still spares every recording a stored snapshot names.
	cut := t0
	removed, err := recording.NewRepo(pool).SweepExpired(ctx, nil, &cut, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0].ID != "free" {
		t.Errorf("swept %v, want only the unlisted recording", removed)
	}

	// A newer copy that is gone stops protecting its rows after WorkerTTL: the older copy then
	// takes the lists over, so the guard cannot freeze them for ever.
	if _, err := pool.Exec(ctx, `UPDATE curation_worker SET seen_at = now() - interval '1 hour' WHERE worker_id = $1`,
		newer.WorkerID); err != nil {
		t.Fatal(err)
	}
	older.Pass(ctx)
	if got := snapshotNames(t, older.Store); !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("after the newer copy went away: %v", got)
	}
}

func TestANewerEngineWinsOverANewerHead(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	insert(t, pool, seed{id: "r", age: time.Minute})
	s := NewStore(pool)
	head := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	newEngine := Generation{Engine: EngineVersion + 1, RulesAt: head}
	oldEngine := Generation{Engine: EngineVersion, RulesAt: head.Add(time.Hour)}

	if newer, err := s.CheckIn(ctx, "00000000000000c1", newEngine); err != nil || newer {
		t.Fatalf("first check-in: %v, %v", newer, err)
	}
	if _, err := s.Refresh(ctx, rule(t, named("x", true, "")), newEngine, t0); err != nil {
		t.Fatal(err)
	}
	newer, err := s.CheckIn(ctx, "00000000000000c2", oldEngine)
	if err != nil || !newer {
		t.Errorf("a copy on the older engine was not told a newer one is live: %v, %v", newer, err)
	}
	if err := s.Prune(ctx, nil, oldEngine); err != nil {
		t.Fatal(err)
	}
	if got := snapshotNames(t, s); !reflect.DeepEqual(got, []string{"x"}) {
		t.Errorf("the older engine pruned the newer engine's list: %v", got)
	}
}

func TestARuleThisCopyCannotRunKeepsItsSnapshot(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	insert(t, pool, seed{id: "r", age: time.Minute})
	head := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

	// Newer code ran "x"; this copy has the same release but refuses the rule (here, a window
	// it cannot parse stands in for a field it does not know).
	runs := copyOn(t, pool, "00000000000000d1", head, ruleDoc(named("x", true, "")))
	runs.Pass(ctx)
	refuses := copyOn(t, pool, "00000000000000d2", head,
		ruleDoc(`{"name":"x","enabled":true,"window":"nope","refresh":"1h","limit":1,"filters":[]}`))
	refuses.Pass(ctx)
	if got := snapshotNames(t, refuses.Store); !reflect.DeepEqual(got, []string{"x"}) {
		t.Errorf("a rule this copy cannot run lost its snapshot: %v", got)
	}

	// Disabled is a decision, not a gap in this copy's knowledge: that one is pruned.
	disables := copyOn(t, pool, "00000000000000d3", head, ruleDoc(named("x", false, "")))
	disables.Pass(ctx)
	if got := snapshotNames(t, disables.Store); len(got) != 0 {
		t.Errorf("a disabled rule kept its snapshot: %v", got)
	}
}

func TestLoaderRecordsWhenTheHeadMoved(t *testing.T) {
	db := publication(t, 4, oneRule)
	at := time.Date(2026, 5, 1, 9, 30, 0, 0, time.UTC)
	db.rows[0].at = at
	h := NewHolder()
	if err := (&Loader{DB: db, Holder: h}).Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state, _ := h.Get(); state == nil || !state.HeadAt.Equal(at) {
		t.Errorf("state = %+v, want HeadAt %v", state, at)
	}
}
