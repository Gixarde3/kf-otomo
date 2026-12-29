package curation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/patch/internal/manifest"
	"github.com/otomo-live/otomo/services/patch/internal/testdb"
)

// ---- the loader, driven through a stub of the two queries it makes ----

type stubRow struct {
	blob []byte
	text string
	at   time.Time
	err  error
}

func (r stubRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for _, d := range dest {
		switch p := d.(type) {
		case *[]byte:
			*p = r.blob
		case *string:
			*p = r.text
		case *time.Time:
			*p = r.at
		default:
			return fmt.Errorf("stubRow: cannot scan into %T", d)
		}
	}
	return nil
}

type stubQuerier struct {
	rows  []stubRow
	calls int
}

func (s *stubQuerier) QueryRow(context.Context, string, ...any) pgx.Row {
	if s.calls >= len(s.rows) {
		return stubRow{err: errors.New("unexpected query")}
	}
	r := s.rows[s.calls]
	s.calls++
	return r
}

func publication(t *testing.T, version int, body string) *stubQuerier {
	t.Helper()
	canonical, err := manifest.Canonical([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(canonical)
	sha := hex.EncodeToString(sum[:])
	return &stubQuerier{rows: []stubRow{
		{blob: []byte(fmt.Sprintf(`{"version":%d,"sha256":%q}`, version, sha))},
		{blob: []byte(body), text: sha},
	}}
}

const oneRule = `{"lists":[{"name":"highlights","enabled":true,"window":"6h","refresh":"3h","limit":10,"filters":[]}]}`

func TestLoaderPublishesTheRulesAndNudges(t *testing.T) {
	h := NewHolder()
	nudged := 0
	l := &Loader{DB: publication(t, 4, oneRule), Holder: h, OnPublish: func() { nudged++ }}
	if err := l.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	state, loadErr := h.Get()
	if loadErr != "" || state == nil || state.Version != 4 || len(state.Document.Entries) != 1 || nudged != 1 {
		t.Fatalf("state = %+v, err %q, nudged %d", state, loadErr, nudged)
	}
}

func TestLoaderPublishesNoRulesWhenTheReleaseCarriesNone(t *testing.T) {
	h := NewHolder()
	l := &Loader{DB: &stubQuerier{rows: []stubRow{{blob: []byte("null")}}}, Holder: h}
	if err := l.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state, _ := h.Get(); state == nil || len(state.Document.Entries) != 0 || state.Version != 0 {
		t.Errorf("state = %+v", state)
	}
}

func TestLoaderKeepsTheLastGoodRulesAndRecordsWhy(t *testing.T) {
	h := NewHolder()
	l := &Loader{DB: publication(t, 1, oneRule), Holder: h}
	if err := l.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	for name, db := range map[string]*stubQuerier{
		"bad document": publication(t, 2, `{"lists":"nope"}`),
		"no head":      {rows: []stubRow{{err: pgx.ErrNoRows}}},
	} {
		l.DB = db
		if err := l.Load(context.Background()); err == nil {
			t.Errorf("%s: Load succeeded", name)
		}
		state, loadErr := h.Get()
		if state == nil || state.Version != 1 || len(state.Document.Entries) != 1 {
			t.Errorf("%s: the last good rules were replaced: %+v", name, state)
		}
		if loadErr == "" {
			t.Errorf("%s: the failure was not recorded", name)
		}
	}
}

// ---- the service, on a real database ----

type manualLists map[string][]string

func (m manualLists) List(name string) ([]string, bool) { v, ok := m[name]; return v, ok }

func newService(t *testing.T, manual Manual) (*Service, *Clock) {
	t.Helper()
	clock := &Clock{now: t0}
	return &Service{Rules: NewHolder(), Store: NewStore(testdb.Open(t)), Manual: manual, Now: clock.Now}, clock
}

// Clock is a settable clock.
type Clock struct{ now time.Time }

func (c *Clock) Now() time.Time { return c.now }

func publish(t *testing.T, s *Service, body string) {
	t.Helper()
	doc, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	s.Rules.Publish(State{Document: doc, Version: 1, LoadedAt: t0})
}

func ruleDoc(rules ...string) string { return `{"lists":[` + strings.Join(rules, ",") + `]}` }

func named(name string, enabled bool, extra string) string {
	return fmt.Sprintf(`{"name":%q,"enabled":%v,"window":"6h","refresh":"1h","limit":10,"filters":[%s]}`, name, enabled, extra)
}

func TestPassComputesServesAndStopsServingADisabledRule(t *testing.T) {
	s, clock := newService(t, nil)
	ctx := context.Background()
	insert(t, s.Store.pool, seed{id: "a", age: time.Minute}, seed{id: "b", age: 2 * time.Minute})

	// Before any pass, and before the document is loaded, there is nothing to serve.
	if _, ok := s.List("hl"); ok {
		t.Fatal("a list was served before it existed")
	}

	publish(t, s, ruleDoc(named("hl", true, "")))
	if _, ok := s.List("hl"); ok {
		t.Fatal("a rule that has not been computed was served")
	}
	s.Pass(ctx)
	got, ok := s.List("hl")
	if !ok || !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("List = %v, %v", got, ok)
	}

	// The served slice is a copy.
	got[0] = "mutated"
	if again, _ := s.List("hl"); again[0] != "a" {
		t.Error("a caller mutated the served snapshot")
	}

	// Disabling the rule stops it being served at once, and the next pass drops the snapshot.
	publish(t, s, ruleDoc(named("hl", false, "")))
	if _, ok := s.List("hl"); ok {
		t.Error("a disabled rule is still served")
	}
	clock.now = t0.Add(time.Second)
	s.Pass(ctx)
	if snaps, _ := s.Store.Snapshots(ctx); len(snaps) != 0 {
		t.Errorf("a disabled rule left a snapshot: %v", snaps)
	}

	// Re-enabled, it starts from a computation rather than a stale result.
	insert(t, s.Store.pool, seed{id: "c", age: 0})
	publish(t, s, ruleDoc(named("hl", true, "")))
	s.Pass(ctx)
	if got, _ := s.List("hl"); !reflect.DeepEqual(got, []string{"c", "a", "b"}) {
		t.Errorf("re-enabled list = %v", got)
	}

	// A removed rule is neither served nor kept.
	publish(t, s, ruleDoc())
	if _, ok := s.List("hl"); ok {
		t.Error("a removed rule is still served")
	}
	s.Pass(ctx)
	if snaps, _ := s.Store.Snapshots(ctx); len(snaps) != 0 {
		t.Errorf("a removed rule left a snapshot: %v", snaps)
	}
}

func TestPassDoesNotPruneBeforeTheDocumentIsLoaded(t *testing.T) {
	s, _ := newService(t, nil)
	ctx := context.Background()
	insert(t, s.Store.pool, seed{id: "a", age: time.Minute})
	publish(t, s, ruleDoc(named("hl", true, "")))
	s.Pass(ctx)

	// A restarted replica has loaded nothing yet: its first pass must not wipe the table.
	fresh := &Service{Rules: NewHolder(), Store: s.Store, Now: s.Now}
	fresh.Pass(ctx)
	if snaps, _ := s.Store.Snapshots(ctx); len(snaps) != 1 {
		t.Errorf("snapshots = %v", snaps)
	}
}

func TestAListIsStableUntilItsRefreshThenPicksUpNewRecordings(t *testing.T) {
	s, clock := newService(t, nil)
	ctx := context.Background()
	insert(t, s.Store.pool, seed{id: "a", age: time.Minute})
	publish(t, s, ruleDoc(named("hl", true, ""))) // refresh 1h
	s.Pass(ctx)

	insert(t, s.Store.pool, seed{id: "b", age: 0})
	clock.now = t0.Add(59 * time.Minute)
	s.Pass(ctx)
	if got, _ := s.List("hl"); !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("the list moved inside its refresh: %v", got)
	}
	clock.now = t0.Add(time.Hour)
	s.Pass(ctx)
	if got, _ := s.List("hl"); !reflect.DeepEqual(got, []string{"b", "a"}) {
		t.Errorf("the list did not refresh: %v", got)
	}
}

func TestEditingARuleRecomputesOnTheNextPass(t *testing.T) {
	s, clock := newService(t, nil)
	ctx := context.Background()
	insert(t, s.Store.pool, seed{id: "a", age: time.Minute, tags: []string{"featured"}}, seed{id: "b", age: 2 * time.Minute})
	publish(t, s, ruleDoc(named("hl", true, "")))
	s.Pass(ctx)

	publish(t, s, ruleDoc(named("hl", true, `{"tag":{"equals":"featured"}}`)))
	// Until the pass lands, the previous result is served rather than a gap.
	if got, ok := s.List("hl"); !ok || len(got) != 2 {
		t.Errorf("before the pass: %v, %v", got, ok)
	}
	clock.now = t0.Add(time.Second)
	s.Pass(ctx)
	if got, _ := s.List("hl"); !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("after the pass: %v", got)
	}
}

func TestAManualListOwnsItsNameAndTheRuleIsALoadError(t *testing.T) {
	manual := manualLists{"featured": {"m-1", "m-2"}}
	s, _ := newService(t, manual)
	ctx := context.Background()
	insert(t, s.Store.pool, seed{id: "a", age: time.Minute})
	publish(t, s, ruleDoc(named("featured", true, ""), named("hl", true, "")))
	s.Pass(ctx)

	// Manual lists are unchanged, and the colliding rule computed nothing.
	if got, _ := s.List("featured"); !reflect.DeepEqual(got, []string{"m-1", "m-2"}) {
		t.Errorf("manual list = %v", got)
	}
	snaps, _ := s.Store.Snapshots(ctx)
	if _, ok := snaps["featured"]; ok || len(snaps) != 1 {
		t.Errorf("snapshots = %v, want only hl", snaps)
	}

	st, err := s.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Rules[0].State != StateError || len(st.Rules[0].Errors) != 1 ||
		!strings.Contains(st.Rules[0].Errors[0].Message, "patch.curated") ||
		st.Rules[0].Errors[0].Path != "lists[0].name" {
		t.Errorf("collision status = %+v", st.Rules[0])
	}
	if st.Rules[1].State != StateServing {
		t.Errorf("the other rule = %+v", st.Rules[1])
	}
}

func TestStatusReportsEveryRule(t *testing.T) {
	s, clock := newService(t, nil)
	ctx := context.Background()
	insert(t, s.Store.pool, seed{id: "a", age: time.Minute}, seed{id: "b", age: time.Minute})

	st, err := s.Status(ctx)
	if err != nil || st.Loaded || len(st.Rules) != 0 {
		t.Fatalf("before load: %+v, %v", st, err)
	}

	publish(t, s, ruleDoc(
		named("on", true, ""),
		named("off", false, ""),
		`{"name":"broken","enabled":true,"window":"nope","refresh":"1h","limit":1,"filters":[]}`,
		named("empty", true, `{"tag":{"equals":"zzz"}}`),
	))
	s.Rules.Fail(errors.New("later reload failed"))
	s.Pass(ctx)
	clock.now = t0.Add(10 * time.Minute)

	st, err = s.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Loaded || st.Version != 1 || st.LoadError == nil || *st.LoadError != "later reload failed" {
		t.Errorf("status header = %+v", st)
	}
	byName := map[string]RuleStatus{}
	for _, r := range st.Rules {
		byName[r.Name] = r
	}
	on := byName["on"]
	if on.State != StateServing || on.Size == nil || *on.Size != 2 || on.ComputedAt == nil ||
		!on.ComputedAt.Equal(t0) || on.NextRefreshAt == nil || !on.NextRefreshAt.Equal(t0.Add(time.Hour)) {
		t.Errorf("on = %+v", on)
	}
	if off := byName["off"]; off.State != StateDisabled || off.ComputedAt != nil || off.Size != nil {
		t.Errorf("off = %+v", off)
	}
	if br := byName["broken"]; br.State != StateError || len(br.Errors) == 0 || br.Errors[0].Path != "lists[2].window" {
		t.Errorf("broken = %+v", br)
	}
	if p := byName["empty"]; p.State != StateServing || p.Size == nil || *p.Size != 0 {
		t.Errorf("empty (computed, no matches) = %+v", p)
	}
}

func TestPreviewValidatesEvaluatesAndStoresNothing(t *testing.T) {
	s, _ := newService(t, nil)
	ctx := context.Background()
	insert(t, s.Store.pool,
		seed{id: "a", age: time.Minute, tags: []string{"featured"}, meta: `{"score":3,"info":{"x":"deep"}}`},
		seed{id: "b", age: 2 * time.Minute, tags: []string{"featured"}, meta: `{"score":9}`},
		seed{id: "c", age: 3 * time.Minute})

	body := `{"name":"p","enabled":false,"window":"1h","refresh":"5m","limit":5,
	  "filters":[{"tag":{"equals":"featured"}},{"meta":{"path":"info.x","op":"exists","value":false}}],
	  "order":{"meta":"score","direction":"desc"}}`
	rows, err := s.Preview(ctx, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].RecordingID != "b" || rows[0].Tags[0] != "featured" || rows[0].Meta["score"] == nil {
		t.Errorf("rows = %+v", rows)
	}
	if snaps, _ := s.Store.Snapshots(ctx); len(snaps) != 0 {
		t.Errorf("a preview stored %v", snaps)
	}

	_, err = s.Preview(ctx, []byte(`{"name":"P"}`))
	var invalid *ErrInvalidRule
	if !errors.As(err, &invalid) || len(invalid.Errors) < 3 {
		t.Errorf("err = %v", err)
	}
}

func TestRecentAndKeys(t *testing.T) {
	s, _ := newService(t, nil)
	ctx := context.Background()
	insert(t, s.Store.pool,
		seed{id: "a", age: 1 * time.Minute, tags: []string{"mode:a", "featured"}, meta: `{"score":3,"label":"x"}`},
		seed{id: "b", age: 2 * time.Minute, tags: []string{"mode:b", "season:2"}, meta: `{"score":"n/a"}`},
		seed{id: "c", age: 3 * time.Minute, tags: []string{"plain"}},
		seed{id: "old", age: 30 * 24 * time.Hour, tags: []string{"mode:old"}, meta: `{"ancient":1}`},
	)

	rows, err := s.Recent(ctx, "", 2)
	if err != nil || len(rows) != 2 || rows[0].RecordingID != "a" || rows[1].RecordingID != "b" {
		t.Fatalf("Recent = %+v, %v", rows, err)
	}
	if rows, _ := s.Recent(ctx, "featured", 10); len(rows) != 1 || rows[0].RecordingID != "a" {
		t.Errorf("Recent(tag) = %+v", rows)
	}
	if rows, _ := s.Recent(ctx, "unused", 10); rows == nil || len(rows) != 0 {
		t.Errorf("Recent(unused) = %#v, want an empty non-nil list", rows)
	}

	k, err := s.Keys(ctx, 3) // the newest three: "old" is outside the sample
	if err != nil {
		t.Fatal(err)
	}
	if k.Sampled != 3 {
		t.Errorf("sampled = %d", k.Sampled)
	}
	var prefixes []string
	for _, p := range k.TagPrefixes {
		prefixes = append(prefixes, p.Value)
	}
	if !reflect.DeepEqual(prefixes, []string{"mode:", "season:"}) {
		t.Errorf("prefixes = %v", prefixes)
	}
	var score *MetaKey
	for i := range k.MetaKeys {
		if k.MetaKeys[i].Value == "ancient" {
			t.Error("a key outside the sample was reported")
		}
		if k.MetaKeys[i].Value == "score" {
			score = &k.MetaKeys[i]
		}
	}
	if score == nil || score.Count != 2 || !reflect.DeepEqual(score.Types, []string{"number", "string"}) {
		t.Errorf("score key = %+v", score)
	}
	if len(k.Tags) != 5 {
		t.Errorf("tags = %+v", k.Tags)
	}
	if _, err := s.Keys(ctx, 0); err == nil {
		t.Error("last=0 was accepted")
	}
}
