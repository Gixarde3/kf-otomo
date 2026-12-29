package store_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/ingest"
	"github.com/otomo-live/otomo/services/telemetry/internal/store"
	"github.com/otomo-live/otomo/services/telemetry/internal/version"
)

// crashBy writes one report as one player with the caps given, and returns the event id.
func crashBy(t *testing.T, db *store.DB, player string, r *ingest.CrashReport, at time.Time, withLog bool, w store.CrashWrite) (uuid.UUID, store.CrashResult) {
	t.Helper()
	js, err := r.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	fp := r.Fingerprint()
	w.EventID, w.PlayerHMAC, w.Now, w.Report, w.ReportJSON = uuid.New(), player, at, r, js
	w.Fingerprint, w.Frames, w.LogStored, w.LogBytes = fp.Fingerprint, fp.Frames, withLog, 10
	if w.GroupEventCap == 0 {
		w.GroupEventCap = 10
	}
	res, err := db.WriteCrash(t.Context(), w)
	if err != nil {
		t.Fatal(err)
	}
	return w.EventID, res
}

// H1: the version a client reports is a claim. "unknown" (what the handler stores for a claim the policy does
// not believe) can neither move a group's last version nor reopen it, and a real newer version reopens a
// resolved group only after several distinct players have reported it.
func TestRegressionNeedsSeveralDistinctPlayers(t *testing.T) {
	db, ctx := open(t)
	now := time.Now()
	first, _ := crashBy(t, db, "p0", report("1.4.2", "H1", "m"), now, false, store.CrashWrite{})
	_ = first
	var gid uuid.UUID
	{
		_, res := crashBy(t, db, "p0", report("1.4.2", "H1", "m"), now.Add(time.Second), false, store.CrashWrite{})
		gid = res.GroupID
	}
	if _, err := db.Resolve(ctx, gid, "", "dana"); err != nil { // as of the last version seen: 1.4.2
		t.Fatal(err)
	}

	// An attacker claims a huge version. The handler would store "unknown"; the store must not let it move anything.
	for i := 0; i < 20; i++ {
		crashBy(t, db, fmt.Sprintf("atk%d", i), report(version.Unknown, "H1", "m"), now.Add(time.Duration(i+2)*time.Second), false, store.CrashWrite{})
	}
	g := group(t, db, ctx, gid)
	if g.LastVersion != "1.4.2" || g.Status != "resolved" || g.RegressionCount != 0 {
		t.Fatalf("an unrecognised version moved the group: last %s status %s regressions %d", g.LastVersion, g.Status, g.RegressionCount)
	}

	// One player, however often, is one vote.
	for i := 0; i < 5; i++ {
		crashBy(t, db, "real1", report("1.4.3", "H1", "m"), now.Add(time.Duration(30+i)*time.Second), false, store.CrashWrite{})
	}
	if g := group(t, db, ctx, gid); g.Status != "resolved" {
		t.Fatalf("one player reopened a resolved group: %s", g.Status)
	}
	crashBy(t, db, "real2", report("1.4.3", "H1", "m"), now.Add(40*time.Second), false, store.CrashWrite{})
	if g := group(t, db, ctx, gid); g.Status != "resolved" {
		t.Fatalf("two players reopened it: %s", g.Status)
	}
	_, res := crashBy(t, db, "real3", report("1.4.3", "H1", "m"), now.Add(41*time.Second), false, store.CrashWrite{})
	g = group(t, db, ctx, gid)
	if !res.Regressed || g.Status != "open" || !g.Regressed || g.RegressionCount != 1 || g.LastVersion != "1.4.3" {
		t.Fatalf("three distinct players should reopen it: %+v", g)
	}
}

func TestAGroupBornUnknownTakesTheFirstRealVersion(t *testing.T) {
	db, ctx := open(t)
	now := time.Now()
	_, res := crashBy(t, db, "a", report(version.Unknown, "H1b", "m"), now, false, store.CrashWrite{})
	crashBy(t, db, "b", report("2.0.0", "H1b", "m"), now.Add(time.Second), false, store.CrashWrite{})
	if g := group(t, db, ctx, res.GroupID); g.LastVersion != "2.0.0" {
		t.Errorf("last version %q", g.LastVersion)
	}
}

// H2: five anonymous accounts reporting ten times each must not push a real player's report out.
func TestAnonymousAccountsCannotPushRealReportsOut(t *testing.T) {
	db, ctx := open(t)
	now := time.Now()
	caps := store.CrashWrite{GroupEventCap: 10, KeepFirst: 5, PerPlayerCap: 3}
	realID, res := crashBy(t, db, "real", report("1.0.0", "H2", "m"), now, true, caps)
	for p := 0; p < 5; p++ {
		for i := 0; i < 10; i++ {
			crashBy(t, db, fmt.Sprintf("atk%d", p), report("1.0.0", "H2", "m"), now.Add(time.Duration(1+p*10+i)*time.Second), true, caps)
		}
	}
	d, err := db.GetGroup(ctx, res.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Events) > 10 {
		t.Errorf("%d events kept, cap 10", len(d.Events))
	}
	foundReal := false
	perPlayer := map[string]int{}
	for _, e := range d.Events {
		if e.ID == realID.String() {
			foundReal = true
		}
	}
	if !foundReal {
		t.Error("the real player's first report was pushed out by anonymous accounts")
	}
	rows, err := db.Pool.Query(ctx, `SELECT player_hmac, count(*) FROM crash_event WHERE group_id = $1::uuid GROUP BY 1`, res.GroupID.String())
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p string
		var n int
		_ = rows.Scan(&p, &n)
		perPlayer[p] = n
	}
	rows.Close()
	for p, n := range perPlayer {
		if n > 3 {
			t.Errorf("%s holds %d events, cap 3", p, n)
		}
	}
	if n := group(t, db, ctx, res.GroupID).Count; n != 51 {
		t.Errorf("the count must stay exact: %d", n)
	}
}

// H3: a group keeps at most GroupLogCap logs and always keeps the newest.
func TestAGroupKeepsAtMostItsLogCapAndTheNewestLog(t *testing.T) {
	db, ctx := open(t)
	now := time.Now()
	caps := store.CrashWrite{GroupEventCap: 50, PerPlayerCap: 50, GroupLogCap: 4}
	var ids []uuid.UUID
	var gid uuid.UUID
	var trimmed []uuid.UUID
	for i := 0; i < 7; i++ {
		id, res := crashBy(t, db, fmt.Sprintf("p%d", i), report("1.0.0", "H3", "m"), now.Add(time.Duration(i)*time.Second), true, caps)
		ids, gid = append(ids, id), res.GroupID
		trimmed = append(trimmed, res.TrimmedLog...)
	}
	var withLog int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM crash_event WHERE group_id = $1::uuid AND log_stored`, gid.String()).Scan(&withLog); err != nil {
		t.Fatal(err)
	}
	if withLog != 4 {
		t.Errorf("%d logs kept, cap 4", withLog)
	}
	var newest bool
	_ = db.Pool.QueryRow(ctx, `SELECT log_stored FROM crash_event WHERE id = $1::uuid`, ids[6].String()).Scan(&newest)
	if !newest {
		t.Error("the newest log was refused")
	}
	if len(trimmed) != 3 || trimmed[0] != ids[0] {
		t.Errorf("the oldest logs must be the ones given up (and reported for deletion): %v", trimmed)
	}
}

// M4: a client chooses the keys of the daily rollup, so the table bounds them itself.
func TestRollupKeysPerDayAreBounded(t *testing.T) {
	db, ctx := open(t)
	old := store.MaxRollupKeysPerDay
	store.MaxRollupKeysPerDay = 3
	defer func() { store.MaxRollupKeysPerDay = old }()
	now := time.Now()
	for i := 0; i < 8; i++ {
		s := ingest.SessionStart{ClientVersion: fmt.Sprintf("1.0.%d", i), OS: "Windows 11"}
		b := &ingest.Batch{SessionID: uuid.New().String(), Start: &s, Accepted: 1}
		if _, err := db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: "p", Now: now, Batch: b}); err != nil {
			t.Fatal(err)
		}
	}
	if n := scalar[int](t, db, ctx, `SELECT count(*) FROM session_daily`); n != 4 {
		t.Errorf("%d rollup rows, want the first 3 combinations plus one 'other'", n)
	}
	if n := scalar[int64](t, db, ctx, `SELECT sessions FROM session_daily WHERE client_version = 'other'`); n != 5 {
		t.Errorf("'other' counted %d sessions, want 5", n)
	}
	// An existing combination keeps counting under its own key.
	s := ingest.SessionStart{ClientVersion: "1.0.0", OS: "Windows 11"}
	if _, err := db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: "p", Now: now, Batch: &ingest.Batch{SessionID: uuid.New().String(), Start: &s, Accepted: 1}}); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int64](t, db, ctx, `SELECT sessions FROM session_daily WHERE client_version = '1.0.0'`); n != 2 {
		t.Errorf("1.0.0 counted %d", n)
	}
}

// (c) A retry racing its original must count the run once.
func TestConcurrentSessionStartsCountOnce(t *testing.T) {
	db, ctx := open(t)
	b := batch(t, start)
	now := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: "p", Now: now, Batch: b}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := scalar[int](t, db, ctx, `SELECT count(*) FROM client_session`); n != 1 {
		t.Errorf("%d session rows", n)
	}
	if n := scalar[int64](t, db, ctx, `SELECT sessions FROM session_daily`); n != 1 {
		t.Errorf("sessions counted %d times", n)
	}
}
