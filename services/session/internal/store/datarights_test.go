package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"uuid"
)

func TestAgeDefaultsToUnknownAndKeepsConsentForAMinor(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	id := uuid.NewV7()
	t.Cleanup(func() { _, _ = db.Pool.Exec(cleanupCtx(), `DELETE FROM player_age WHERE player_id = $1`, id) })

	a, err := db.GetAge(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if a.State != AgeUnknown || a.ConsentGranted || a.Restricted() || a.UpdatedAt != nil {
		t.Fatalf("a player with no row = %+v, want unknown, no consent, unrestricted", a)
	}

	a, err = db.SetAge(ctx, id, AgeChange{State: AgeMinor, SetBy: SetByPlayer})
	if err != nil {
		t.Fatal(err)
	}
	if !a.Restricted() || a.SetBy != SetByPlayer {
		t.Fatalf("minor without consent = %+v, want restricted", a)
	}

	a, err = db.SetAge(ctx, id, AgeChange{State: AgeMinor, SetBy: SetByGameServer, Consent: &ConsentChange{Granted: true, By: ConsentGuardian}})
	if err != nil {
		t.Fatal(err)
	}
	if a.Restricted() || a.ConsentBy != ConsentGuardian || a.ConsentAt == nil {
		t.Fatalf("minor with consent = %+v, want unrestricted, by guardian, with a time", a)
	}

	// A later write that says nothing about consent keeps it while the player stays a minor.
	a, err = db.SetAge(ctx, id, AgeChange{State: AgeMinor, SetBy: SetByStaff})
	if err != nil {
		t.Fatal(err)
	}
	if !a.ConsentGranted {
		t.Fatalf("consent was dropped by a write that did not mention it: %+v", a)
	}

	// Becoming an adult clears it; it means nothing any more.
	a, err = db.SetAge(ctx, id, AgeChange{State: AgeVerifiedAdult, SetBy: SetByStaff})
	if err != nil {
		t.Fatal(err)
	}
	if a.ConsentGranted || a.ConsentBy != "" || a.ConsentAt != nil {
		t.Fatalf("adult kept a minor's consent: %+v", a)
	}

	if _, err := db.SetAge(ctx, id, AgeChange{State: AgeVerifiedAdult, SetBy: SetByStaff, Consent: &ConsentChange{Granted: true, By: ConsentStaff}}); !errors.Is(err, ErrInvalidAge) {
		t.Fatalf("consent for an adult: err = %v, want ErrInvalidAge", err)
	}
	if _, err := db.SetAge(ctx, id, AgeChange{State: "child", SetBy: SetByStaff}); !errors.Is(err, ErrInvalidAge) {
		t.Fatalf("unknown state: err = %v, want ErrInvalidAge", err)
	}
	if n, err := db.EraseAge(ctx, id); err != nil || n != 1 {
		t.Fatalf("EraseAge = %d, %v; want 1 row", n, err)
	}
}

func TestSetAgeAuditedWritesTheAuditRow(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	id := uuid.NewV7()
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(), `DELETE FROM player_age WHERE player_id = $1`, id)
		_, _ = db.Pool.Exec(cleanupCtx(), `DELETE FROM audit_log WHERE target = $1`, id.String())
	})
	if _, err := db.SetAgeAudited(ctx, id, AgeChange{State: AgeMinor, SetBy: SetByStaff},
		Entry{ActorID: "staff-1", ActorName: "Op", Action: "player.age_set", Target: id.String()}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE target = $1 AND action = 'player.age_set'`, id.String()).Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit rows = %d, %v; want 1", n, err)
	}
}

func clearRequests(t *testing.T, db *DB) {
	t.Helper()
	if _, err := db.Pool.Exec(t.Context(), `DELETE FROM data_request`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Pool.Exec(cleanupCtx(), `DELETE FROM data_request`) })
}

func TestDataRequestLifecycle(t *testing.T) {
	db := testDB(t)
	clearRequests(t, db)
	ctx := t.Context()
	player := uuid.NewV7()
	now := time.Now()

	req, created, err := db.CreateDataRequest(ctx, NewDataRequest{
		PlayerID: player, Kind: KindExport, Origin: OriginPlayer, RequestedBy: player.String(),
		NotBefore: now, Steps: []string{"auth", "session"},
	})
	if err != nil || !created {
		t.Fatalf("create = %v, created %v", err, created)
	}
	if req.State != RequestQueued || len(req.Steps) != 2 || req.Steps[0].Service != "auth" || req.Steps[1].State != StepPending {
		t.Fatalf("new request = %+v", req)
	}

	// A second ask while the first is open is the same request.
	again, created, err := db.CreateDataRequest(ctx, NewDataRequest{
		PlayerID: player, Kind: KindExport, Origin: OriginStaff, RequestedBy: "staff-1", NotBefore: now, Steps: []string{"auth"},
		Audit: &Entry{ActorID: "staff-1", ActorName: "Op", Action: "player.data_export_requested"},
	})
	if err != nil || created || again.ID != req.ID {
		t.Fatalf("second ask = %v (created %v), id %s, want the first %s", err, created, again.ID, req.ID)
	}

	// Another player cannot read or cancel it.
	stranger := uuid.NewV7()
	if _, err := db.CancelDataRequest(ctx, req.ID, &stranger, nil); !errors.Is(err, ErrDataRequestNotFound) {
		t.Fatalf("stranger cancel: %v, want not found", err)
	}

	claimed, err := db.ClaimDataRequest(ctx, now.Add(time.Second), time.Minute)
	if err != nil || claimed == nil || claimed.ID != req.ID || claimed.State != RequestRunning || claimed.Attempts != 1 {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	// While the lease holds, nobody else gets it.
	if other, err := db.ClaimDataRequest(ctx, now.Add(2*time.Second), time.Minute); err != nil || other != nil {
		t.Fatalf("second claim under the lease = %+v, %v; want none", other, err)
	}
	// Once the lease runs out (a crashed worker), it is claimed again.
	resumed, err := db.ClaimDataRequest(ctx, now.Add(2*time.Minute), time.Minute)
	if err != nil || resumed == nil || resumed.ID != req.ID || resumed.Attempts != 2 {
		t.Fatalf("claim after the lease = %+v, %v", resumed, err)
	}
	// A request that has started cannot be cancelled.
	if _, err := db.CancelDataRequest(ctx, req.ID, &player, nil); !errors.Is(err, ErrDataRequestState) {
		t.Fatalf("cancel of a running request: %v, want ErrDataRequestState", err)
	}

	section := json.RawMessage(`{"service":"auth","data":{"account":[{"id":"x"}]}}`)
	if st, err := db.FinishStep(ctx, req.ID, "auth", StepDone, section, "", 3); err != nil || st != StepDone {
		t.Fatalf("finish step = %q, %v", st, err)
	}
	// Two failures under a limit of 2 fail the step.
	if st, _ := db.FinishStep(ctx, req.ID, "session", StepFailed, nil, "boom", 2); st != StepPending {
		t.Fatalf("first failure left the step %q, want pending", st)
	}
	if st, _ := db.FinishStep(ctx, req.ID, "session", StepFailed, nil, "boom", 2); st != StepFailed {
		t.Fatalf("second failure left the step %q, want failed", st)
	}
	if err := db.FinishDataRequest(ctx, req.ID, RequestFailed, nil, nil, "session: boom"); err != nil {
		t.Fatal(err)
	}
	failed, _ := db.GetDataRequest(ctx, req.ID)
	if failed.State != RequestFailed || failed.FinishedAt == nil || failed.LastError == "" {
		t.Fatalf("failed request = %+v", failed)
	}

	// A retry re-queues the failed step and keeps the finished one, with its section.
	retried, err := db.RetryDataRequest(ctx, req.ID, Entry{ActorID: "staff-1", ActorName: "Op", Action: "player.data_request_retried"})
	if err != nil || retried.State != RequestQueued {
		t.Fatalf("retry = %+v, %v", retried, err)
	}
	if retried.Steps[0].State != StepDone || string(retried.Steps[0].Outcome) == "" || retried.Steps[1].State != StepPending {
		t.Fatalf("steps after retry = %+v", retried.Steps)
	}
	if _, err := db.RetryDataRequest(ctx, req.ID, Entry{ActorID: "s", ActorName: "Op", Action: "x"}); !errors.Is(err, ErrDataRequestState) {
		t.Fatalf("retry of a queued request: %v", err)
	}

	again2, err := db.ClaimDataRequest(ctx, time.Now().Add(time.Second), time.Minute)
	if err != nil || again2 == nil {
		t.Fatalf("claim after retry = %v, %v", again2, err)
	}
	if _, err := db.FinishStep(ctx, req.ID, "session", StepDone, json.RawMessage(`{"service":"session"}`), "", 2); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour)
	if err := db.FinishDataRequest(ctx, req.ID, RequestDone, []byte(`{"schema_version":1}`), &expires, ""); err != nil {
		t.Fatal(err)
	}
	done, _ := db.GetDataRequest(ctx, req.ID)
	if done.State != RequestDone || !done.HasBundle {
		t.Fatalf("done request = %+v", done)
	}
	// The audit keeps how much each service exported, not what.
	for _, s := range done.Steps {
		var o map[string]any
		_ = json.Unmarshal(s.Outcome, &o)
		if _, ok := o["exported_bytes"]; !ok || len(o) != 1 {
			t.Fatalf("step %s outcome after the export finished = %s, want only exported_bytes", s.Service, s.Outcome)
		}
	}

	if b, err := db.DataRequestBundle(ctx, req.ID, &player, time.Now()); err != nil || string(b) != `{"schema_version": 1}` {
		t.Fatalf("bundle = %s, %v", b, err)
	}
	if _, err := db.DataRequestBundle(ctx, req.ID, &stranger, time.Now()); !errors.Is(err, ErrDataRequestNotFound) {
		t.Fatalf("stranger's bundle read: %v", err)
	}
	if _, err := db.DataRequestBundle(ctx, req.ID, nil, expires.Add(time.Second)); !errors.Is(err, ErrNoBundle) {
		t.Fatalf("expired bundle: %v", err)
	}

	// A finished request frees the slot: a new export may be asked for.
	if _, created, err := db.CreateDataRequest(ctx, NewDataRequest{PlayerID: player, Kind: KindExport, Origin: OriginPlayer,
		RequestedBy: player.String(), NotBefore: now, Steps: []string{"auth"}}); err != nil || !created {
		t.Fatalf("a new export after the first finished: %v, created %v", err, created)
	}

	list, err := db.ListDataRequests(ctx, DataRequestQuery{PlayerID: &player}, 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %d, %v", len(list), err)
	}
	page, err := db.ListDataRequests(ctx, DataRequestQuery{PlayerID: &player, Before: &list[0].CreatedAt, BeforeID: &list[0].ID}, 10)
	if err != nil || len(page) != 1 || page[0].ID != list[1].ID {
		t.Fatalf("second page = %+v, %v", page, err)
	}
}

func TestCancelBeforeTheCoolDownEnds(t *testing.T) {
	db := testDB(t)
	clearRequests(t, db)
	ctx := t.Context()
	player := uuid.NewV7()
	req, _, err := db.CreateDataRequest(ctx, NewDataRequest{PlayerID: player, Kind: KindErase, Origin: OriginPlayer,
		RequestedBy: player.String(), NotBefore: time.Now().Add(72 * time.Hour), Steps: []string{"session", "auth"}})
	if err != nil {
		t.Fatal(err)
	}
	// Not due: no worker takes it.
	if got, err := db.ClaimDataRequest(ctx, time.Now(), time.Minute); err != nil || got != nil {
		t.Fatalf("claim inside the cool-down = %+v, %v", got, err)
	}
	got, err := db.CancelDataRequest(ctx, req.ID, &player, nil)
	if err != nil || got.State != RequestCancelled {
		t.Fatalf("cancel = %+v, %v", got, err)
	}
	if got, err := db.ClaimDataRequest(ctx, time.Now().Add(100*time.Hour), time.Minute); err != nil || got != nil {
		t.Fatalf("a cancelled request was claimed: %+v, %v", got, err)
	}
}

func TestEraseSubjectRemovesThePlayerAndIsIdempotent(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	gone := newPlayer(t, db, "Leaving")
	friend := newPlayer(t, db, "Staying")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	lo, hi := gone, friend
	if hi.String() < lo.String() {
		lo, hi = hi, lo
	}
	exec(`INSERT INTO friendship (player_lo, player_hi, state, requested_by) VALUES ($1, $2, 'accepted', $3)`, lo, hi, gone)
	exec(`INSERT INTO block (blocker, blocked) VALUES ($1, $2)`, friend, gone)
	exec(`INSERT INTO player_follow (follower_id, followee_id) VALUES ($1, $2)`, gone, friend)
	exec(`INSERT INTO player_rank (player_id, rule_type, points, tier) VALUES ($1, 'ranked', 10, 'bronze')`, gone)
	exec(`INSERT INTO player_display (player_id, slot, item_id) VALUES ($1, 'banner', 'b1')`, gone)
	exec(`INSERT INTO experiment_exposure (experiment, player_id, day, variant) VALUES ('tips', $1, '2026-12-02', 'on')`, gone)
	if _, err := db.SetAge(ctx, gone, AgeChange{State: AgeMinor, SetBy: SetByPlayer}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(), `DELETE FROM block WHERE blocker = $1 OR blocked = $1`, gone)
		_, _ = db.Pool.Exec(cleanupCtx(), `DELETE FROM friendship WHERE player_lo = $1 OR player_hi = $1`, gone)
	})

	sections, truncated, err := db.ExportSubject(ctx, gone)
	if err != nil || len(truncated) != 0 {
		t.Fatalf("export = %v, truncated %v", err, truncated)
	}
	if len(sections["profile"]) != 1 || len(sections["friendships"]) != 1 || len(sections["following"]) != 1 ||
		len(sections["ranks"]) != 1 || len(sections["age"]) != 1 || len(sections["display"]) != 1 ||
		len(sections["experiment_exposures"]) != 1 {
		t.Fatalf("export sections = %+v", sections)
	}
	if got := sections["friendships"][0]["other_player_id"]; got != friend.String() {
		t.Fatalf("friendship names %v, want the other player %s", got, friend)
	}
	// The block the friend made of this player is the friend's data, not this player's.
	if len(sections["blocks_made"]) != 0 {
		t.Fatalf("blocks_made = %+v, want none", sections["blocks_made"])
	}
	if _, err := json.Marshal(sections); err != nil {
		t.Fatalf("export does not encode: %v", err)
	}

	actions, _, err := db.EraseSubject(ctx, gone)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]int64{}
	for _, a := range actions {
		rows[a.Table] = a.Rows
	}
	for table, want := range map[string]int64{"player_profile": 1, "friendship": 1, "block": 1, "player_follow": 1, "player_rank": 1, "player_display": 1, "player_age": 1, "experiment_exposure": 1} {
		if rows[table] != want {
			t.Errorf("erase %s = %d rows, want %d", table, rows[table], want)
		}
	}
	if _, err := db.GetProfile(ctx, gone); !errors.Is(err, ErrProfileNotFound) {
		t.Fatalf("profile after erase: %v", err)
	}
	if _, err := db.GetProfile(ctx, friend); err != nil {
		t.Fatalf("the friend was touched: %v", err)
	}

	again, _, err := db.EraseSubject(ctx, gone)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range again {
		if a.Rule == "deleted" && a.Rows != 0 {
			t.Errorf("second erase deleted %d from %s, want 0", a.Rows, a.Table)
		}
	}
	empty, _, err := db.ExportSubject(ctx, gone)
	if err != nil {
		t.Fatal(err)
	}
	for name, rows := range empty {
		if rows == nil {
			t.Errorf("section %s is nil, want an empty list", name)
		}
	}
}

func TestRetentionSweepSkipsWhileAnotherCopyHoldsTheLock(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	player := uuid.NewV7()
	old := time.Now().Add(-400 * 24 * time.Hour)
	if _, err := db.Pool.Exec(ctx, `INSERT INTO player_rank_award (award_key, player_id, rule_type, delta, created_at)
		VALUES ('retention-test', $1, 'ranked', 1, $2)`, player, old); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(), `DELETE FROM player_rank_award WHERE player_id = $1`, player)
	})
	r := Retention{RankAwards: 180 * 24 * time.Hour}

	// Another copy holds the lock in an open transaction.
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, RetentionLockKey); err != nil {
		t.Fatal(err)
	}
	if _, ran, err := db.SweepRetention(ctx, r, time.Now()); err != nil || ran {
		t.Fatalf("sweep under another copy's lock: ran %v, %v; want skipped", ran, err)
	}
	_ = tx.Rollback(ctx)

	removed, ran, err := db.SweepRetention(ctx, r, time.Now())
	if err != nil || !ran || removed["player_rank_award"] < 1 {
		t.Fatalf("sweep = %v, ran %v, %v", removed, ran, err)
	}
	var n int
	_ = db.Pool.QueryRow(ctx, `SELECT count(*) FROM player_rank_award WHERE player_id = $1`, player).Scan(&n)
	if n != 0 {
		t.Fatalf("%d old awards left", n)
	}
	// Zero keeps: nothing is removed but expired export bundles, which always go.
	if removed, _, _ := db.SweepRetention(ctx, Retention{}, time.Now()); len(removed) != 1 || removed["player_rank_award"] != 0 {
		t.Fatalf("a zero retention removed %v", removed)
	}
}

// TestRetentionSweepsOldExposures: exposures older than the period go; newer ones stay.
func TestRetentionSweepsOldExposures(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	player := uuid.NewV7()
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(), `DELETE FROM experiment_exposure WHERE player_id = $1`, player)
	})
	now := time.Now()
	for i, at := range []time.Time{now.Add(-400 * 24 * time.Hour), now.Add(-time.Hour)} {
		if _, err := db.Pool.Exec(ctx, `INSERT INTO experiment_exposure (experiment, player_id, day, variant, first_seen_at)
			VALUES ($1, $2, $3::date, 'on', $3)`, fmt.Sprintf("retention_%d", i), player, at); err != nil {
			t.Fatal(err)
		}
	}
	if _, ran, err := db.SweepRetention(ctx, Retention{Exposures: 365 * 24 * time.Hour}, now); err != nil || !ran {
		t.Fatalf("sweep: ran %v, %v", ran, err)
	}
	var left []string
	rows, _ := db.Pool.Query(ctx, `SELECT experiment FROM experiment_exposure WHERE player_id = $1`, player)
	for rows.Next() {
		var e string
		_ = rows.Scan(&e)
		left = append(left, e)
	}
	rows.Close()
	if len(left) != 1 || left[0] != "retention_1" {
		t.Errorf("left %v, want only the recent exposure", left)
	}
}
