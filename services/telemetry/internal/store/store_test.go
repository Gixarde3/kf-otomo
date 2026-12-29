package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/ingest"
	"github.com/otomo-live/otomo/services/telemetry/internal/schema"
	"github.com/otomo-live/otomo/services/telemetry/internal/store"
	"github.com/otomo-live/otomo/services/telemetry/internal/testdb"
)

const sid = "6f1c0c3e-8f0a-4a3a-9d54-0c1d2e3f4a5b"

func open(t *testing.T) (*store.DB, context.Context) {
	t.Helper()
	db, ctx := testdb.Open(t)
	if err := db.EnsurePartitions(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	return db, ctx
}

func scalar[T any](t *testing.T, db *store.DB, ctx context.Context, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := db.Pool.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func batch(t *testing.T, events ...string) *ingest.Batch {
	t.Helper()
	sch, _ := schema.Parse([]byte(`{"events":{"level_complete":{"props":{
		"mode":{"type":"enum","values":["casual","ranked"]},"won":{"type":"bool"},"seconds":{"type":"int","min":0,"max":86400}}}}}`))
	b, err := ingest.ParseBatch([]byte(fmt.Sprintf(`{"v":1,"session_id":"%s","events":[%s]}`, sid, strings.Join(events, ","))), sch, 50)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const (
	start = `{"kind":"session_start","client_version":"1.4.2","os":"Windows 11","cpu":"Ryzen","gpu":"NVIDIA GeForce RTX 3060","vram_mb":12288,"ram_mb":16384,"resolution":"1920x1080"}`
	end   = `{"kind":"session_end","length_s":100,"frame_ms":{"p50":7,"p95":11,"p99":24},"hitch_count":3,"load_ms":{"boot":4000,"match":3000},"rtt_ms":{"p50":30,"p95":90},"loss_pct":0.5}`
)

func TestSessionLifecycleAndRollups(t *testing.T) {
	db, ctx := open(t)
	now := time.Now()
	w := store.BatchWrite{PlayerHMAC: "hmac-a", Now: now, Batch: batch(t, start)}
	if _, err := db.WriteBatch(ctx, w); err != nil {
		t.Fatal(err)
	}
	// A retried batch (the client did not see the 202) must not count the run twice.
	if _, err := db.WriteBatch(ctx, w); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, db, ctx, `SELECT count(*) FROM client_session`); n != 1 {
		t.Fatalf("%d session rows after a retried start", n)
	}
	if n := scalar[int64](t, db, ctx, `SELECT sessions FROM session_daily`); n != 1 {
		t.Fatalf("sessions = %d", n)
	}
	if n := scalar[int](t, db, ctx, `SELECT count(*) FROM device_profile`); n != 1 {
		t.Fatalf("%d device profiles", n)
	}

	// Another player's end event for this session id must not close it.
	res, err := db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: "hmac-b", Now: now, Batch: batch(t, end)})
	if err != nil || res.Orphans != 1 {
		t.Fatalf("a stranger's end: %+v %v", res, err)
	}
	res, err = db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: "hmac-a", Now: now.Add(time.Minute), Batch: batch(t, end)})
	if err != nil || res.Orphans != 0 {
		t.Fatalf("the owner's end: %+v %v", res, err)
	}
	// And a replayed end is an orphan, not a second sum.
	if res, _ := db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: "hmac-a", Now: now.Add(2 * time.Minute), Batch: batch(t, end)}); res.Orphans != 1 {
		t.Errorf("a replayed end was applied twice: %+v", res)
	}

	var ended, length, frameN, bootN, bootSum, matchN, patchN, rttN, lossN int64
	var p95, loss float64
	if err := db.Pool.QueryRow(ctx, `SELECT sessions_ended, length_s_sum, frame_n, frame_p95_sum, boot_n, boot_ms_sum, match_n, patch_n, rtt_n, loss_n, loss_pct_sum FROM session_daily`).
		Scan(&ended, &length, &frameN, &p95, &bootN, &bootSum, &matchN, &patchN, &rttN, &lossN, &loss); err != nil {
		t.Fatal(err)
	}
	if ended != 1 || length != 100 || frameN != 1 || p95 != 11 || bootN != 1 || bootSum != 4000 || matchN != 1 || patchN != 0 || rttN != 1 || lossN != 1 || loss != 0.5 {
		t.Errorf("rollup: ended %d length %d frameN %d p95 %v boot %d/%d match %d patch %d rtt %d loss %d/%v", ended, length, frameN, p95, bootN, bootSum, matchN, patchN, rttN, lossN, loss)
	}
	if v := scalar[string](t, db, ctx, `SELECT gpu_vendor || '|' || os || '|' || client_version FROM session_daily`); v != "nvidia|windows 11|1.4.2" {
		t.Errorf("rollup key %q", v)
	}
	// Nothing in any table names the player: only the HMAC string we passed in.
	if n := scalar[int](t, db, ctx, `SELECT count(*) FROM client_session WHERE player_hmac NOT IN ('hmac-a')`); n != 0 {
		t.Errorf("%d rows with an unexpected player value", n)
	}
}

func TestEventRollups(t *testing.T) {
	db, ctx := open(t)
	ev := func(mode string, won bool, secs int) string {
		return fmt.Sprintf(`{"kind":"event","name":"level_complete","props":{"mode":%q,"won":%v,"seconds":%d}}`, mode, won, secs)
	}
	b := batch(t, ev("ranked", true, 100), ev("ranked", false, 300), ev("casual", true, 50))
	if _, err := db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: "p", Now: time.Now(), Batch: b}); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int64](t, db, ctx, `SELECT count FROM analytics_event_daily WHERE name = 'level_complete'`); n != 3 {
		t.Errorf("count %d", n)
	}
	if n := scalar[int64](t, db, ctx, `SELECT count FROM analytics_event_prop_daily WHERE prop = 'mode' AND value = 'ranked'`); n != 2 {
		t.Errorf("ranked %d", n)
	}
	if n := scalar[int64](t, db, ctx, `SELECT count FROM analytics_event_prop_daily WHERE prop = 'won' AND value = 'true'`); n != 2 {
		t.Errorf("won %d", n)
	}
	var n int64
	var sum, min, max float64
	if err := db.Pool.QueryRow(ctx, `SELECT n, sum, min, max FROM analytics_event_metric_daily WHERE prop = 'seconds'`).Scan(&n, &sum, &min, &max); err != nil {
		t.Fatal(err)
	}
	if n != 3 || sum != 450 || min != 50 || max != 300 {
		t.Errorf("metric n %d sum %v min %v max %v", n, sum, min, max)
	}
	rows, err := db.EventOverview(ctx, 7)
	if err != nil || len(rows) < 5 {
		t.Fatalf("overview %v %v", rows, err)
	}
}

func TestAMonthWithoutAPartitionIsCreatedOnDemand(t *testing.T) {
	db, ctx := open(t)
	future := time.Now().AddDate(3, 0, 0)
	if _, err := db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: "p", Now: future, Batch: batch(t, start)}); err != nil {
		t.Fatalf("no partition for %s: %v", future.Format("2006-01"), err)
	}
	if n := scalar[int](t, db, ctx, `SELECT count(*) FROM client_session`); n != 1 {
		t.Errorf("%d rows", n)
	}
}

func TestSessionOverview(t *testing.T) {
	db, ctx := open(t)
	_, _ = db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: "p", Now: time.Now(), Batch: batch(t, start, end)})
	rows, err := db.SessionOverview(ctx, 7)
	if err != nil || len(rows) != 1 || rows[0].Sessions != 1 || rows[0].SessionsEnded != 1 {
		t.Fatalf("%+v %v", rows, err)
	}
}

// --- crashes -------------------------------------------------------------------------------------

func report(version, typ, msg string, frames ...string) *ingest.CrashReport {
	if frames == nil {
		frames = []string{"Game.Foo.Bar()"}
	}
	return &ingest.CrashReport{Kind: "exception", Type: typ, Message: msg, Frames: frames, ClientVersion: version, OS: "Windows 11", GPU: "NVIDIA GeForce RTX 3060"}
}

func crash(t *testing.T, db *store.DB, ctx context.Context, r *ingest.CrashReport, at time.Time, withLog bool) store.CrashResult {
	t.Helper()
	js, err := r.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	fp := r.Fingerprint()
	res, err := db.WriteCrash(ctx, store.CrashWrite{
		EventID: uuid.New(), PlayerHMAC: "p", Now: at, Report: r, ReportJSON: js,
		Fingerprint: fp.Fingerprint, Frames: fp.Frames, LogStored: withLog, LogBytes: 10, GroupEventCap: 3, RegressionMinPlayers: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestCrashGroupingCountsAndVersions(t *testing.T) {
	db, ctx := open(t)
	now := time.Now()
	a := crash(t, db, ctx, report("1.4.2", "T", "boom"), now, false)
	b := crash(t, db, ctx, report("1.4.3", "T", "boom again"), now.Add(time.Minute), false)
	c := crash(t, db, ctx, report("1.4.1", "T", "boom older"), now.Add(2*time.Minute), false)
	other := crash(t, db, ctx, report("1.4.2", "Different", "x"), now, false)
	if !a.NewGroup || b.NewGroup || c.NewGroup || a.GroupID != b.GroupID || a.GroupID == other.GroupID {
		t.Fatalf("grouping: %+v %+v %+v %+v", a, b, c, other)
	}
	g, total, err := db.ListGroups(ctx, store.GroupFilter{Sort: "count", Desc: true, Limit: 10})
	if err != nil || total != 2 {
		t.Fatalf("%v %d", err, total)
	}
	first := g[0]
	if first.Count != 3 || first.FirstVersion != "1.4.2" || first.LastVersion != "1.4.3" || first.Title != "boom" || first.TextEncoding != "plain" {
		t.Errorf("%+v", first)
	}
	if n := scalar[int](t, db, ctx, `SELECT count(*) FROM crash_group_dim WHERE dim = 'version'`); n != 4 {
		t.Errorf("%d version breakdown rows (3 versions for the first group, 1 for the other)", n)
	}
	if n := scalar[int64](t, db, ctx, `SELECT crashes FROM session_daily WHERE client_version = '1.4.2' AND os = 'windows 11'`); n != 2 {
		t.Errorf("crash counter in the rollup = %d", n)
	}
}

func TestRegressionRule(t *testing.T) {
	db, ctx := open(t)
	now := time.Now()
	id := func(r store.CrashResult) uuid.UUID { return r.GroupID }

	t.Run("resolved with a fix version", func(t *testing.T) {
		r := crash(t, db, ctx, report("1.4.2", "T1", "m"), now, false)
		if _, err := db.Resolve(ctx, id(r), "1.4.3", "dana"); err != nil {
			t.Fatal(err)
		}
		if res := crash(t, db, ctx, report("1.4.2", "T1", "m"), now, false); res.Regressed {
			t.Error("an older client reopened a resolved group")
		}
		if g := group(t, db, ctx, id(r)); g.Status != "resolved" || g.Count != 2 {
			t.Errorf("an old report must still count and leave it resolved: %+v", g)
		}
		res := crash(t, db, ctx, report("1.4.3", "T1", "m"), now, false)
		g := group(t, db, ctx, id(r))
		if !res.Regressed || g.Status != "open" || !g.Regressed || g.RegressionCount != 1 || g.ResolvedInVersion == nil || *g.ResolvedInVersion != "1.4.3" {
			t.Errorf("the fix version itself is a regression: %+v", g)
		}
	})

	t.Run("resolved as of the last version seen", func(t *testing.T) {
		r := crash(t, db, ctx, report("2.0.0", "T2", "m"), now, false)
		if _, err := db.Resolve(ctx, id(r), "", "dana"); err != nil {
			t.Fatal(err)
		}
		if g := group(t, db, ctx, id(r)); g.ResolvedInVersion == nil || *g.ResolvedInVersion != "2.0.0" || g.ResolvedInclusive {
			t.Fatalf("%+v", g)
		}
		if res := crash(t, db, ctx, report("2.0.0", "T2", "m"), now, false); res.Regressed {
			t.Error("the version it was resolved as of must not reopen it")
		}
		if res := crash(t, db, ctx, report("2.0.1", "T2", "m"), now, false); !res.Regressed {
			t.Error("a newer version must reopen it")
		}
	})

	t.Run("ignored is never reopened", func(t *testing.T) {
		r := crash(t, db, ctx, report("3.0.0", "T3", "m"), now, false)
		if _, err := db.Ignore(ctx, id(r), "dana"); err != nil {
			t.Fatal(err)
		}
		if res := crash(t, db, ctx, report("9.9.9", "T3", "m"), now, false); res.Regressed {
			t.Error("an ignored group was reopened")
		}
		if g := group(t, db, ctx, id(r)); g.Status != "ignored" || g.Count != 2 {
			t.Errorf("%+v", g)
		}
	})

	t.Run("an unparseable version never reopens", func(t *testing.T) {
		r := crash(t, db, ctx, report("4.0.0", "T4", "m"), now, false)
		_, _ = db.Resolve(ctx, id(r), "4.0.1", "dana")
		if res := crash(t, db, ctx, report("nightly", "T4", "m"), now, false); res.Regressed {
			t.Error("a non-version reopened a group")
		}
	})

	t.Run("manual reopen clears the regression flag", func(t *testing.T) {
		r := crash(t, db, ctx, report("5.0.0", "T5", "m"), now, false)
		_, _ = db.Resolve(ctx, id(r), "5.0.1", "dana")
		crash(t, db, ctx, report("5.0.1", "T5", "m"), now, false)
		g, err := db.Reopen(ctx, id(r), "dana")
		if err != nil || g.Status != "open" || g.Regressed || g.ResolvedInVersion != nil {
			t.Errorf("%+v %v", g, err)
		}
	})
}

func group(t *testing.T, db *store.DB, ctx context.Context, id uuid.UUID) store.Group {
	t.Helper()
	d, err := db.GetGroup(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return d.Group
}

func TestEventCapKeepsTheNewestAndReportsTrimmedLogs(t *testing.T) {
	db, ctx := open(t)
	now := time.Now()
	var first store.CrashResult
	var trimmed []uuid.UUID
	for i := 0; i < 5; i++ {
		res := crash(t, db, ctx, report("1.0.0", "Cap", "m"), now.Add(time.Duration(i)*time.Second), true)
		if i == 0 {
			first = res
		}
		trimmed = append(trimmed, res.TrimmedLog...)
	}
	d, err := db.GetGroup(ctx, first.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Events) != 3 || d.Group.Count != 5 {
		t.Fatalf("%d events kept (cap 3), count %d", len(d.Events), d.Group.Count)
	}
	if len(trimmed) != 2 {
		t.Errorf("%d trimmed logs reported, want 2", len(trimmed))
	}
	// The breakdown counters outlive the events they were counted from.
	var osCount int64
	for _, r := range d.Breakdown {
		if r.Dim == "os" {
			osCount += r.Count
		}
	}
	if osCount != 5 {
		t.Errorf("os breakdown sums to %d, want 5", osCount)
	}
}

func TestBreakdownCardinalityIsCapped(t *testing.T) {
	db, ctx := open(t)
	now := time.Now()
	var id uuid.UUID
	for i := 0; i < store.MaxDimValues+10; i++ {
		r := report("1.0.0", "Dim", "m")
		r.GPU = fmt.Sprintf("GPU %d", i)
		res := crash(t, db, ctx, r, now.Add(time.Duration(i)*time.Second), false)
		id = res.GroupID
	}
	if n := scalar[int](t, db, ctx, `SELECT count(*) FROM crash_group_dim WHERE group_id = $1::uuid AND dim = 'gpu'`, id.String()); n != store.MaxDimValues+1 {
		t.Errorf("%d gpu values, want %d plus 'other'", n, store.MaxDimValues)
	}
	if n := scalar[int64](t, db, ctx, `SELECT count FROM crash_group_dim WHERE group_id = $1::uuid AND dim = 'gpu' AND value = 'other'`, id.String()); n != 10 {
		t.Errorf("other = %d", n)
	}
}

// Hostile text is stored as text. If any statement were built from a string, one of these would end the
// test (a syntax error) or drop a table.
func TestHostileTextIsStoredVerbatimAndNeverExecuted(t *testing.T) {
	db, ctx := open(t)
	evil := []string{
		`'); DROP TABLE crash_group; --`,
		`" OR 1=1 --`,
		`\'; TRUNCATE crash_event; --`,
		"$1 $2 $$ ; SELECT pg_sleep(30); --",
		`<script>alert(1)</script>`,
		"unicode ‮\u0000"[:len("unicode ‮")],
	}
	for i, s := range evil {
		r := report("1.0.0", s, s, s)
		r.OS, r.GPU, r.ReleaseID = s, s, "rel"
		res := crash(t, db, ctx, r, time.Now().Add(time.Duration(i)*time.Second), false)
		g := group(t, db, ctx, res.GroupID)
		if g.Type != s || g.Title != clip(s) {
			t.Errorf("%q came back as %q / %q", s, g.Type, g.Title)
		}
	}
	if n := scalar[int](t, db, ctx, `SELECT count(*) FROM crash_group`); n != len(evil) {
		t.Errorf("%d groups, want %d", n, len(evil))
	}
	for _, v := range evil {
		if _, _, err := db.ListGroups(ctx, store.GroupFilter{Version: v, Status: "open", Sort: "count", Limit: 5}); err != nil {
			t.Errorf("a version filter %q broke the query: %v", v, err)
		}
	}
	// An unknown sort column falls back to the default rather than reaching SQL.
	if _, _, err := db.ListGroups(ctx, store.GroupFilter{Sort: "count; DROP TABLE crash_group", Limit: 5}); err != nil {
		t.Errorf("an unknown sort: %v", err)
	}
	if n := scalar[int](t, db, ctx, `SELECT count(*) FROM crash_group`); n != len(evil) {
		t.Error("a table lost rows")
	}
	hostile := ingest.SessionStart{ClientVersion: "1.0", OS: evil[0], GPU: evil[1], CPU: evil[2]}
	b := &ingest.Batch{SessionID: sid, Start: &hostile, Accepted: 1}
	if _, err := db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: evil[0], Now: time.Now(), Batch: b}); err != nil {
		t.Fatalf("a hostile session start: %v", err)
	}
}

func clip(s string) string {
	if len([]rune(s)) > 200 {
		return string([]rune(s)[:200])
	}
	return s
}

func TestListFiltersAndSorts(t *testing.T) {
	db, ctx := open(t)
	now := time.Now()
	a := crash(t, db, ctx, report("1.0.0", "A", "a"), now, false)
	crash(t, db, ctx, report("1.0.0", "A", "a"), now.Add(time.Second), false)
	b := crash(t, db, ctx, report("2.0.0", "B", "b"), now.Add(2*time.Second), false)
	_, _ = db.Resolve(ctx, b.GroupID, "2.0.1", "dana")
	crash(t, db, ctx, report("2.0.1", "B", "b"), now.Add(3*time.Second), false) // regression
	crash(t, db, ctx, report("2.0.1", "B", "b"), now.Add(3*time.Second), false)
	crash(t, db, ctx, report("3.0.0", "C", "c"), now.Add(4*time.Second), false)

	list := func(f store.GroupFilter) []string {
		f.Limit = 10
		gs, _, err := db.ListGroups(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var types []string
		for _, g := range gs {
			types = append(types, g.Type)
		}
		return types
	}
	eq := func(got []string, want ...string) {
		t.Helper()
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	eq(list(store.GroupFilter{Sort: "last_seen", Desc: true}), "C", "B", "A")
	eq(list(store.GroupFilter{Sort: "last_seen"}), "A", "B", "C")
	eq(list(store.GroupFilter{Sort: "count", Desc: true}), "B", "A", "C")
	eq(list(store.GroupFilter{Status: "regressed"}), "B")
	eq(list(store.GroupFilter{Status: "open", Sort: "first_seen"}), "A", "B", "C")
	eq(list(store.GroupFilter{Status: "resolved"}))
	eq(list(store.GroupFilter{Version: "2.0.1"}), "B")
	eq(list(store.GroupFilter{Version: "1.0.0"}), "A")
	_, _ = db.Ignore(ctx, a.GroupID, "dana")
	eq(list(store.GroupFilter{Status: "ignored"}), "A")

	page, total, _ := db.ListGroups(ctx, store.GroupFilter{Sort: "first_seen", Limit: 1, Offset: 1})
	if len(page) != 1 || total != 3 || page[0].Type != "B" {
		t.Errorf("paging: %d rows of %d, first %v", len(page), total, page)
	}
}

func TestTriageWritesAnAuditTrail(t *testing.T) {
	db, ctx := open(t)
	r := crash(t, db, ctx, report("1.0.0", "Audit", "m"), time.Now(), false)
	_, _ = db.Resolve(ctx, r.GroupID, "1.0.1", "Dana Staff")
	_, _ = db.Reopen(ctx, r.GroupID, "Lee Staff")
	d, _ := db.GetGroup(ctx, r.GroupID)
	if len(d.Audit) != 2 || d.Audit[0].Actor != "Lee Staff" || d.Audit[0].Action != "reopen" || d.Audit[1].Detail != "1.0.1" {
		t.Errorf("%+v", d.Audit)
	}
	if _, err := db.Resolve(ctx, uuid.New(), "", "x"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a missing group: %v", err)
	}
	if _, err := db.GetGroup(ctx, uuid.New()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a missing group: %v", err)
	}
}

func TestLogOf(t *testing.T) {
	db, ctx := open(t)
	r := report("1.0.0", "L", "m")
	js, _ := r.Marshal()
	fp := r.Fingerprint()
	eid := uuid.New()
	res, _ := db.WriteCrash(ctx, store.CrashWrite{EventID: eid, PlayerHMAC: "p", Now: time.Now(), Report: r, ReportJSON: js, Fingerprint: fp.Fingerprint, LogStored: true, LogBytes: 5, GroupEventCap: 5})
	if ok, err := db.LogOf(ctx, res.GroupID, eid); err != nil || !ok {
		t.Errorf("%v %v", ok, err)
	}
	if _, err := db.LogOf(ctx, uuid.New(), eid); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an event asked for under another group: %v", err)
	}
}

// --- retention -----------------------------------------------------------------------------------

func TestRetention(t *testing.T) {
	db, ctx := open(t)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	old := now.AddDate(0, -5, 0) // June 2026

	// Partitions for an old month and the current one, and a session in each.
	if err := db.EnsurePartitions(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsurePartitions(ctx, now); err != nil {
		t.Fatal(err)
	}
	for i, at := range []time.Time{old, now} {
		b := &ingest.Batch{SessionID: uuid.New().String(), Start: &ingest.SessionStart{ClientVersion: "1.0", OS: "x"}, Accepted: 1}
		if _, err := db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: fmt.Sprint(i), Now: at, Batch: b}); err != nil {
			t.Fatal(err)
		}
	}
	cutoff := now.AddDate(0, 0, -90) // late August
	dropped, err := db.DropExpiredPartitions(ctx, cutoff)
	if err != nil || len(dropped) == 0 {
		t.Fatalf("dropped %v %v", dropped, err)
	}
	for _, d := range dropped {
		if d >= "client_session_y2026m09" {
			t.Errorf("dropped a partition that was not fully expired: %s", d)
		}
	}
	if n := scalar[int](t, db, ctx, `SELECT count(*) FROM client_session`); n != 1 {
		t.Errorf("%d session rows after dropping the old partition, want the current month's 1", n)
	}
	// The straddling partition is trimmed by row, not dropped.
	straddle := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC) // in August, whose partition ends after the cutoff
	_ = db.EnsurePartitions(ctx, straddle)
	b := &ingest.Batch{SessionID: uuid.New().String(), Start: &ingest.SessionStart{ClientVersion: "1.0", OS: "x"}, Accepted: 1}
	_, _ = db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: "s", Now: straddle, Batch: b})
	if n, err := db.DeleteSessionsBefore(ctx, cutoff); err != nil || n != 1 {
		t.Errorf("deleted %d %v", n, err)
	}

	// Crash events and groups.
	r1 := crash(t, db, ctx, report("1.0.0", "Old", "m"), old, true)
	crash(t, db, ctx, report("1.0.0", "Fresh", "m"), now, true)
	n, logs, err := db.DeleteCrashEventsBefore(ctx, now.AddDate(0, 0, -60))
	if err != nil || n != 1 || len(logs) != 1 {
		t.Errorf("events: %d %v %v", n, logs, err)
	}
	groups, _, err := db.DeleteStaleGroups(ctx, now.AddDate(0, 0, -30))
	if err != nil || groups != 1 {
		t.Errorf("groups: %d %v", groups, err)
	}
	if _, err := db.GetGroup(ctx, r1.GroupID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a stale group survived: %v", err)
	}
	if n := scalar[int](t, db, ctx, `SELECT count(*) FROM crash_group`); n != 1 {
		t.Errorf("%d groups left", n)
	}

	// Rollups and devices.
	if n, err := db.DeleteRollupsBefore(ctx, now); err != nil || n == 0 {
		t.Errorf("rollups: %d %v", n, err)
	}
	if n, err := db.DeleteDevicesBefore(ctx, now.Add(24*time.Hour)); err != nil || n == 0 {
		t.Errorf("devices: %d %v", n, err)
	}
	g, err := db.Gauges(ctx)
	if err != nil || g.OpenGroups != 1 {
		t.Errorf("gauges %+v %v", g, err)
	}
}

func TestLogEventBookkeeping(t *testing.T) {
	db, ctx := open(t)
	now := time.Now()
	var ids []uuid.UUID
	for i := 0; i < 3; i++ {
		r := report("1.0.0", fmt.Sprintf("T%d", i), "m")
		js, _ := r.Marshal()
		id := uuid.New()
		ids = append(ids, id)
		_, err := db.WriteCrash(ctx, store.CrashWrite{EventID: id, PlayerHMAC: "p", Now: now.Add(time.Duration(i) * time.Minute), Report: r, ReportJSON: js,
			Fingerprint: r.Fingerprint().Fingerprint, LogStored: true, LogBytes: 5, LogVolume: "vol-a", GroupEventCap: 5})
		if err != nil {
			t.Fatal(err)
		}
	}
	known, err := db.LogEvents(ctx)
	if err != nil || len(known) != 3 {
		t.Fatalf("%v %v", known, err)
	}
	// Another volume's copy sees none of them as its own to evict.
	if other, err := db.OldestLogEvents(ctx, "vol-b", 10); err != nil || len(other) != 0 {
		t.Fatalf("another volume would evict %v %v", other, err)
	}
	oldest, err := db.OldestLogEvents(ctx, "vol-a", 2)
	if err != nil || len(oldest) != 2 || oldest[0] != ids[0] || oldest[1] != ids[1] {
		t.Fatalf("%v %v", oldest, err)
	}
	if err := db.MarkLogsRemoved(ctx, oldest); err != nil {
		t.Fatal(err)
	}
	if known, _ := db.LogEvents(ctx); len(known) != 1 {
		t.Errorf("%d events still claim a log", len(known))
	}
}
