package curation

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/patch/internal/testdb"
)

// These tests run the real SQL on a real Postgres (PATCH_TEST_RECORDINGS_DATABASE_URL) and
// skip without one. The vocabulary is deliberately neutral: tags such as "featured" and
// "mode:a", meta keys such as "score" and "players".

var t0 = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// gen0 is the Generation of a copy that has read no head time: what a single copy's tests use.
var gen0 = Generation{Engine: EngineVersion}

type seed struct {
	id   string
	age  time.Duration // how long before t0 it was created
	tags []string
	meta string
}

func insert(t *testing.T, pool *pgxpool.Pool, rows ...seed) {
	t.Helper()
	for _, r := range rows {
		tags := r.tags
		if tags == nil {
			tags = []string{}
		}
		meta := r.meta
		if meta == "" {
			meta = "{}"
		}
		sha := strings.Repeat("a", 64)
		if _, err := pool.Exec(context.Background(), `
			INSERT INTO recording (recording_id, kind, byte_size, sha256, meta, tags, created_at)
			VALUES ($1, 'replay', 10, $2, $3::jsonb, $4, $5)`,
			r.id, sha, meta, tags, t0.Add(-r.age)); err != nil {
			t.Fatalf("insert %s: %v", r.id, err)
		}
	}
}

// rule compiles a rule from JSON, failing the test on a validation error.
func rule(t *testing.T, body string) *Compiled {
	t.Helper()
	_, c, errs := ParseRule([]byte(body), "")
	if len(errs) > 0 {
		t.Fatalf("rule %s: %v", body, errs)
	}
	return c
}

func ids(ms []Match) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}
	return out
}

func eval(t *testing.T, s *Store, body string) []string {
	t.Helper()
	ms, err := s.Evaluate(context.Background(), rule(t, body), t0)
	if err != nil {
		t.Fatalf("Evaluate(%s): %v", body, err)
	}
	return ids(ms)
}

func base(filters, order string) string {
	if order != "" {
		order = `,"order":` + order
	}
	return `{"name":"l","enabled":true,"window":"6h","refresh":"1h","limit":50,"filters":[` + filters + `]` + order + `}`
}

func TestWindowIsALookbackOnCreatedAt(t *testing.T) {
	pool := testdb.Open(t)
	s := NewStore(pool)
	insert(t, pool,
		seed{id: "new", age: time.Minute},
		seed{id: "edge", age: 6 * time.Hour}, // exactly on the boundary: included
		seed{id: "old", age: 6*time.Hour + time.Second},
	)
	if got, want := eval(t, s, base("", "")), []string{"new", "edge"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestLimitAndDefaultOrderWithTieBreak(t *testing.T) {
	pool := testdb.Open(t)
	s := NewStore(pool)
	// b and a share a timestamp: the tie breaks on recording_id ascending.
	insert(t, pool,
		seed{id: "z-old", age: 3 * time.Hour},
		seed{id: "b", age: time.Hour},
		seed{id: "a", age: time.Hour},
		seed{id: "c", age: time.Minute},
	)
	if got, want := eval(t, s, base("", "")), []string{"c", "a", "b", "z-old"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	limited := strings.Replace(base("", ""), `"limit":50`, `"limit":2`, 1)
	if got, want := eval(t, s, limited), []string{"c", "a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("limited: got %v, want %v", got, want)
	}
}

func TestTagFilters(t *testing.T) {
	pool := testdb.Open(t)
	s := NewStore(pool)
	insert(t, pool,
		seed{id: "r1", age: 1 * time.Minute, tags: []string{"featured", "mode:a"}},
		seed{id: "r2", age: 2 * time.Minute, tags: []string{"featured"}},
		seed{id: "r3", age: 3 * time.Minute, tags: []string{"mode:b"}},
		seed{id: "r4", age: 4 * time.Minute, tags: []string{"mode_x"}}, // '_' must not act as a wildcard
		seed{id: "r5", age: 5 * time.Minute},
	)
	tests := map[string]struct {
		filters string
		want    []string
	}{
		"equals":            {`{"tag":{"equals":"featured"}}`, []string{"r1", "r2"}},
		"equals no match":   {`{"tag":{"equals":"feature"}}`, []string{}},
		"prefix":            {`{"tag":{"prefix":"mode:"}}`, []string{"r1", "r3"}},
		"prefix underscore": {`{"tag":{"prefix":"mode_"}}`, []string{"r4"}},
		"prefix not LIKE":   {`{"tag":{"prefix":"mode-"}}`, []string{}},
		"all must hold":     {`{"tag":{"equals":"featured"}},{"tag":{"prefix":"mode:"}}`, []string{"r1"}},
		"no filters":        {``, []string{"r1", "r2", "r3", "r4", "r5"}},
	}
	for name, tc := range tests {
		if got := eval(t, s, base(tc.filters, "")); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

func TestMetaFilters(t *testing.T) {
	pool := testdb.Open(t)
	s := NewStore(pool)
	insert(t, pool,
		seed{id: "m1", age: 1 * time.Minute, meta: `{"players":4,"mode":"a","ranked":true,"score":10,"nested":{"depth":{"v":7}}}`},
		seed{id: "m2", age: 2 * time.Minute, meta: `{"players":8,"mode":"b","ranked":false,"score":"high"}`},
		seed{id: "m3", age: 3 * time.Minute, meta: `{"players":"4","mode":"a"}`}, // string where a number is expected
		seed{id: "m4", age: 4 * time.Minute, meta: `{"nothing":null}`},
		seed{id: "m5", age: 5 * time.Minute, meta: `{}`},
	)
	f := func(path, op, value string) string {
		return fmt.Sprintf(`{"meta":{"path":%q,"op":%q,"value":%s}}`, path, op, value)
	}
	tests := map[string]struct {
		filters string
		want    []string
	}{
		"eq number":                 {f("players", "eq", "4"), []string{"m1"}},
		"eq number is numeric":      {f("players", "eq", "4.0"), []string{"m1"}},
		"eq string":                 {f("mode", "eq", `"a"`), []string{"m1", "m3"}},
		"eq string is not number":   {f("players", "eq", `"4"`), []string{"m3"}},
		"eq bool":                   {f("ranked", "eq", "true"), []string{"m1"}},
		"ne needs the path":         {f("mode", "ne", `"a"`), []string{"m2"}},
		"ne number":                 {f("players", "ne", "4"), []string{"m2", "m3"}},
		"gt":                        {f("players", "gt", "4"), []string{"m2"}},
		"gte":                       {f("players", "gte", "4"), []string{"m1", "m2"}},
		"lt":                        {f("players", "lt", "8"), []string{"m1"}},
		"lte":                       {f("players", "lte", "8"), []string{"m1", "m2"}},
		"numeric skips strings":     {f("score", "gt", "0"), []string{"m1"}},
		"numeric skips missing":     {f("absent", "lt", "100"), []string{}},
		"in":                        {f("mode", "in", `["a","c"]`), []string{"m1", "m3"}},
		"in numbers":                {f("players", "in", `[8,9]`), []string{"m2"}},
		"in mixed types":            {f("players", "in", `["4",8]`), []string{"m2", "m3"}},
		"exists true":               {f("mode", "exists", "true"), []string{"m1", "m2", "m3"}},
		"exists true counts null":   {f("nothing", "exists", "true"), []string{"m4"}},
		"exists false":              {f("mode", "exists", "false"), []string{"m4", "m5"}},
		"nested path":               {f("nested.depth.v", "eq", "7"), []string{"m1"}},
		"nested path numeric":       {f("nested.depth.v", "gte", "7"), []string{"m1"}},
		"path through a non-object": {f("mode.x", "exists", "true"), []string{}},
		"conjunction":               {f("players", "gte", "4") + "," + f("mode", "eq", `"b"`), []string{"m2"}},
	}
	for name, tc := range tests {
		if got := eval(t, s, base(tc.filters, "")); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

func TestOrderByMeta(t *testing.T) {
	pool := testdb.Open(t)
	s := NewStore(pool)
	insert(t, pool,
		seed{id: "low", age: 1 * time.Minute, meta: `{"score":5}`},
		seed{id: "high-old", age: 4 * time.Minute, meta: `{"score":90}`},
		seed{id: "high-new", age: 2 * time.Minute, meta: `{"score":90}`},
		seed{id: "text", age: 3 * time.Minute, meta: `{"score":"99"}`}, // not a number: sorts last
		seed{id: "none", age: 30 * time.Second},
		seed{id: "mid", age: 5 * time.Minute, meta: `{"score":50.5}`},
	)
	desc := `{"meta":"score","direction":"desc"}`
	asc := `{"meta":"score","direction":"asc"}`
	// Ties break on created_at DESC then recording_id; records without a number come last
	// in either direction, newest first among themselves.
	if got, want := eval(t, s, base("", desc)), []string{"high-new", "high-old", "mid", "low", "none", "text"}; !reflect.DeepEqual(got, want) {
		t.Errorf("desc: got %v, want %v", got, want)
	}
	if got, want := eval(t, s, base("", asc)), []string{"low", "mid", "high-new", "high-old", "none", "text"}; !reflect.DeepEqual(got, want) {
		t.Errorf("asc: got %v, want %v", got, want)
	}
	// The limit applies after the order, so asc/limit 2 is the two lowest.
	two := strings.Replace(base("", asc), `"limit":50`, `"limit":2`, 1)
	if got, want := eval(t, s, two), []string{"low", "mid"}; !reflect.DeepEqual(got, want) {
		t.Errorf("asc limit 2: got %v, want %v", got, want)
	}
}

// TestNoRuleFieldReachesTheStatementText: hostile-looking values are data. (The validators
// already refuse them as tags and paths; this proves the query would hold if they did not.)
func TestValuesAreBoundNotSpliced(t *testing.T) {
	c := rule(t, base(`{"tag":{"equals":"featured"}},{"meta":{"path":"a.b","op":"eq","value":"x'); DROP TABLE recording; --"}}`, `{"meta":"score","direction":"asc"}`))
	sql, args := selectSQL(c, t0)
	for _, secret := range []string{"featured", "DROP", "a.b", "score"} {
		if strings.Contains(sql, secret) {
			t.Errorf("the statement contains %q: %s", secret, sql)
		}
	}
	if len(args) < 5 {
		t.Errorf("args = %v", args)
	}
}

func TestTheWindowQueryCanUseTheCreatedAtIndex(t *testing.T) {
	pool := testdb.Open(t)
	insert(t, pool, seed{id: "x", age: time.Minute})
	c := rule(t, base(`{"tag":{"equals":"featured"}}`, ""))
	sql, args := selectSQL(c, t0.Add(-6*time.Hour))

	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	// On a handful of rows the planner rightly prefers a sequential scan; forbidding it
	// shows an index path exists for the window and the order, which is what matters at scale.
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN "+sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var line string
		_ = rows.Scan(&line)
		plan = append(plan, line)
	}
	rows.Close()
	text := strings.Join(plan, "\n")
	if !strings.Contains(text, "recording_created_idx") && !strings.Contains(text, "recording_tags_idx") {
		t.Errorf("the plan uses neither the created_at nor the tags index:\n%s", text)
	}
}

func TestEvaluateWritesNothing(t *testing.T) {
	pool := testdb.Open(t)
	s := NewStore(pool)
	insert(t, pool, seed{id: "x", age: time.Minute})
	eval(t, s, base("", ""))
	snaps, err := s.Snapshots(context.Background())
	if err != nil || len(snaps) != 0 {
		t.Errorf("snapshots = %v, %v", snaps, err)
	}
}

func TestStatementTimeoutIsApplied(t *testing.T) {
	pool := testdb.Open(t)
	s := NewStore(pool)
	ctx := context.Background()
	tx, _ := pool.BeginTx(ctx, pgx.TxOptions{})
	defer tx.Rollback(ctx)
	if _, err := s.evaluateIn(ctx, tx, rule(t, base("", "")), t0); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := tx.QueryRow(ctx, `SHOW statement_timeout`).Scan(&got); err != nil || got != "10s" {
		t.Errorf("statement_timeout = %q, %v", got, err)
	}
}

// ---- snapshots ----

func TestRefreshHoldsASnapshotStableBetweenRefreshes(t *testing.T) {
	pool := testdb.Open(t)
	s := NewStore(pool)
	ctx := context.Background()
	insert(t, pool, seed{id: "a", age: time.Minute}, seed{id: "b", age: 2 * time.Minute})
	c := rule(t, base("", "")) // refresh 1h

	if out, err := s.Refresh(ctx, c, gen0, t0); err != nil || out != Recomputed {
		t.Fatalf("first Refresh = %v, %v", out, err)
	}
	insert(t, pool, seed{id: "new", age: 0})

	// Inside the refresh period the list does not move, however many times it is asked.
	for _, dt := range []time.Duration{time.Second, 30 * time.Minute, time.Hour - time.Second} {
		out, err := s.Refresh(ctx, c, gen0, t0.Add(dt))
		if err != nil || out != Fresh {
			t.Fatalf("Refresh(+%v) = %v, %v; want Fresh", dt, out, err)
		}
		snaps, _ := s.Snapshots(ctx)
		if got := snaps["l"].IDs; !reflect.DeepEqual(got, []string{"a", "b"}) {
			t.Fatalf("snapshot at +%v = %v", dt, got)
		}
	}

	// At the refresh boundary it is recomputed and the new recording enters.
	if out, err := s.Refresh(ctx, c, gen0, t0.Add(time.Hour)); err != nil || out != Recomputed {
		t.Fatalf("Refresh(+1h) = %v, %v; want Recomputed", out, err)
	}
	snaps, _ := s.Snapshots(ctx)
	if got := snaps["l"].IDs; !reflect.DeepEqual(got, []string{"new", "a", "b"}) {
		t.Errorf("snapshot after refresh = %v", got)
	}
	if !snaps["l"].ComputedAt.Equal(t0.Add(time.Hour)) {
		t.Errorf("computed_at = %v", snaps["l"].ComputedAt)
	}
}

func TestRefreshRecomputesAtOnceWhenTheRuleChanges(t *testing.T) {
	pool := testdb.Open(t)
	s := NewStore(pool)
	ctx := context.Background()
	insert(t, pool,
		seed{id: "a", age: time.Minute, tags: []string{"featured"}},
		seed{id: "b", age: 2 * time.Minute})
	if _, err := s.Refresh(ctx, rule(t, base("", "")), gen0, t0); err != nil {
		t.Fatal(err)
	}

	// One second later, well inside the 1h refresh, but the selection is different.
	changed := rule(t, base(`{"tag":{"equals":"featured"}}`, ""))
	out, err := s.Refresh(ctx, changed, gen0, t0.Add(time.Second))
	if err != nil || out != Recomputed {
		t.Fatalf("Refresh(changed) = %v, %v", out, err)
	}
	snaps, _ := s.Snapshots(ctx)
	if got := snaps["l"].IDs; !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("snapshot = %v", got)
	}
	if snaps["l"].RuleHash != changed.Hash {
		t.Error("the stored hash is not the new rule's")
	}

	// Only `enabled` and `refresh` differ: same selection, nothing recomputed.
	toggled := rule(t, strings.Replace(base(`{"tag":{"equals":"featured"}}`, ""), `"refresh":"1h"`, `"refresh":"2h"`, 1))
	if out, err := s.Refresh(ctx, toggled, gen0, t0.Add(2*time.Second)); err != nil || out != Fresh {
		t.Errorf("Refresh(refresh edited) = %v, %v; want Fresh", out, err)
	}
}

// TestReplicasDoNotBothWrite: many replicas call Refresh for the same due rule at once, and
// the rule is evaluated exactly once.
func TestReplicasDoNotBothWrite(t *testing.T) {
	pool := testdb.Open(t)
	insert(t, pool, seed{id: "a", age: time.Minute})
	c := rule(t, base("", ""))

	var evaluations atomic.Int32
	const replicas = 8
	stores := make([]*Store, replicas)
	for i := range stores {
		stores[i] = NewStore(pool)
		stores[i].OnEvaluate = func(string) { evaluations.Add(1) }
	}

	var wg sync.WaitGroup
	outcomes := make([]Outcome, replicas)
	start := make(chan struct{})
	for i := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out, err := stores[i].Refresh(context.Background(), c, gen0, t0)
			if err != nil {
				t.Errorf("replica %d: %v", i, err)
			}
			outcomes[i] = out
		}()
	}
	close(start)
	wg.Wait()

	if n := evaluations.Load(); n != 1 {
		t.Errorf("evaluated %d times by %d replicas, want once", n, replicas)
	}
	recomputed := 0
	for _, o := range outcomes {
		if o == Recomputed {
			recomputed++
		}
	}
	if recomputed != 1 {
		t.Errorf("%d replicas wrote, want 1: %v", recomputed, outcomes)
	}
}

// TestALockedListIsLeftToItsHolder: while another session holds the list's advisory lock,
// Refresh returns Locked without evaluating or writing.
func TestALockedListIsLeftToItsHolder(t *testing.T) {
	pool := testdb.Open(t)
	insert(t, pool, seed{id: "a", age: time.Minute})
	c := rule(t, base("", ""))
	ctx := context.Background()

	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got bool
	if err := holder.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, lockNamespace+c.Name).Scan(&got); err != nil || !got {
		t.Fatalf("could not take the lock: %v %v", got, err)
	}

	s := NewStore(pool)
	var evaluated atomic.Bool
	s.OnEvaluate = func(string) { evaluated.Store(true) }
	out, err := s.Refresh(ctx, c, gen0, t0)
	if err != nil || out != Locked || evaluated.Load() {
		t.Fatalf("Refresh under a held lock = %v, %v (evaluated %v)", out, err, evaluated.Load())
	}
	if snaps, _ := s.Snapshots(ctx); len(snaps) != 0 {
		t.Errorf("a locked refresh wrote %v", snaps)
	}

	_ = holder.Rollback(ctx) // releasing the lock lets the next call through
	if out, err := s.Refresh(ctx, c, gen0, t0); err != nil || out != Recomputed {
		t.Errorf("Refresh after release = %v, %v", out, err)
	}
}

// TestAnOlderResultNeverReplacesANewerOne is the conditional upsert on its own, with the lock
// out of the picture.
func TestAnOlderResultNeverReplacesANewerOne(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	h := strings.Repeat("0", 64)
	upsert := func(ids []string, at time.Time) {
		if _, err := pool.Exec(ctx, `
			INSERT INTO curation_snapshot (list_name, recording_ids, computed_at, rule_hash)
			VALUES ('l', $1, $2, $3)
			ON CONFLICT (list_name) DO UPDATE
			   SET recording_ids = EXCLUDED.recording_ids, computed_at = EXCLUDED.computed_at, rule_hash = EXCLUDED.rule_hash
			 WHERE curation_snapshot.computed_at <= EXCLUDED.computed_at`, ids, at, h); err != nil {
			t.Fatal(err)
		}
	}
	// The statement is copied from Store.Refresh; the test below ties the two together.
	upsert([]string{"newer"}, t0.Add(time.Hour))
	upsert([]string{"older"}, t0)
	var got []string
	_ = pool.QueryRow(ctx, `SELECT recording_ids FROM curation_snapshot WHERE list_name='l'`).Scan(&got)
	if !reflect.DeepEqual(got, []string{"newer"}) {
		t.Errorf("got %v", got)
	}
	// And Refresh's own write refuses to go backwards when handed an earlier clock after a
	// later computation by a rule whose hash differs (so the due check does not skip it).
	insert(t, pool, seed{id: "fresh", age: time.Minute})
	s := NewStore(pool)
	if out, err := s.Refresh(ctx, rule(t, base("", "")), gen0, t0); err != nil || out != Superseded {
		t.Fatalf("Refresh = %v, %v; want Superseded (nothing was stored)", out, err)
	}
	_ = pool.QueryRow(ctx, `SELECT recording_ids FROM curation_snapshot WHERE list_name='l'`).Scan(&got)
	if !reflect.DeepEqual(got, []string{"newer"}) {
		t.Errorf("an older computation replaced a newer snapshot: %v", got)
	}
}

func TestPruneDropsSnapshotsOfListsNoLongerActive(t *testing.T) {
	pool := testdb.Open(t)
	s := NewStore(pool)
	ctx := context.Background()
	insert(t, pool, seed{id: "a", age: time.Minute})
	for _, name := range []string{"keep", "drop"} {
		c := rule(t, strings.Replace(base("", ""), `"name":"l"`, `"name":"`+name+`"`, 1))
		if _, err := s.Refresh(ctx, c, gen0, t0); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Prune(ctx, []string{"keep"}, gen0); err != nil {
		t.Fatal(err)
	}
	snaps, _ := s.Snapshots(ctx)
	if _, ok := snaps["keep"]; !ok || len(snaps) != 1 {
		t.Errorf("snapshots = %v", snaps)
	}
	if err := s.Prune(ctx, nil, gen0); err != nil {
		t.Fatal(err)
	}
	if snaps, _ := s.Snapshots(ctx); len(snaps) != 0 {
		t.Errorf("snapshots after pruning everything = %v", snaps)
	}
}

func TestExcerpt(t *testing.T) {
	long := strings.Repeat("x", 200)
	meta := json.RawMessage(`{"a":1,"b":"two","c":true,"d":{"e":1},"f":[1],"g":"` + long + `","nested":{"v":9}}`)
	got := Excerpt(meta, []string{"nested.v", "missing.path"})
	if got["a"].(json.Number).String() != "1" || got["b"] != "two" || got["c"] != true {
		t.Errorf("scalars = %v", got)
	}
	if _, ok := got["d"]; ok {
		t.Error("an object was shown whole")
	}
	if _, ok := got["f"]; ok {
		t.Error("an array was shown whole")
	}
	if s := got["g"].(string); len([]rune(s)) != 81 {
		t.Errorf("long string = %d runes", len([]rune(s)))
	}
	if got["nested.v"].(json.Number).String() != "9" {
		t.Errorf("nested.v = %v", got["nested.v"])
	}
	if _, ok := got["missing.path"]; ok {
		t.Error("a missing path appeared")
	}
}
