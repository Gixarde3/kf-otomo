package pool

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"uuid"
)

// insertAllocation writes one party allocation for players, ended `endedAgo` ago, or live
// when endedAgo is zero.
func insertSubjectAllocation(t *testing.T, db *pgxpool.Pool, server string, players []string, leader string, endedAgo time.Duration, callbackPending bool) string {
	t.Helper()
	id := uuid.New().String()
	status, reason := "active", any(nil)
	var ended any
	if endedAgo > 0 {
		status, reason, ended = "ended", "ended", time.Now().Add(-endedAgo)
	}
	if _, err := db.Exec(t.Context(), `
		INSERT INTO allocation (allocation_id, party_id, server_id, player_ids, leader_id, status, end_reason,
		                        created_at, expires_at, ended_at, callback_pending)
		VALUES ($1, $2, $3, $4::uuid[], $5, $6, $7, now() - interval '1 hour', now() + interval '1 hour', $8, $9)`,
		id, uuid.New().String(), server, players, leader, status, reason, ended, callbackPending); err != nil {
		t.Fatalf("insert allocation: %v", err)
	}
	return id
}

func TestSubjectExportAndEraseLeaveLiveAllocationsAlone(t *testing.T) {
	p, db := newPool(t)
	mustRegister(t, p, serverAlpha)
	ctx := t.Context()
	player := uuid.MustParse(playerA)

	ended := insertSubjectAllocation(t, db, serverAlpha, []string{playerA, playerB}, playerA, time.Hour, false)
	live := insertSubjectAllocation(t, db, serverAlpha, []string{playerA}, playerA, 0, false)
	if _, err := db.Exec(ctx, `INSERT INTO room_event (room_id, allocation_id, type, player_id, at)
		VALUES ('r1', $1, 'joined', $2, now())`, ended, playerA); err != nil {
		t.Fatal(err)
	}

	exp, truncated, err := p.ExportSubject(ctx, player)
	if err != nil || len(truncated) != 0 {
		t.Fatalf("export = %v, %v", err, truncated)
	}
	if len(exp.Allocations) != 2 || len(exp.RoomEvents) != 1 {
		t.Fatalf("export = %+v", exp)
	}
	for _, a := range exp.Allocations {
		if len(a.Roles) != 2 || a.Roles[0] != "player" || a.Roles[1] != "leader" {
			t.Errorf("roles of %s = %v", a.AllocationID, a.Roles)
		}
	}

	actions, err := p.EraseSubject(ctx, player)
	if err != nil {
		t.Fatal(err)
	}
	if actions[0].Rows != 1 || actions[1].Rule != "kept" || actions[1].Rows != 1 || actions[2].Rows != 1 {
		t.Fatalf("actions = %+v", actions)
	}

	// The ended row still counts two players and has a leader, neither of them the player;
	// the other player is untouched.
	var ids []string
	var leader string
	if err := db.QueryRow(ctx, `SELECT player_ids::text[], leader_id::text FROM allocation WHERE allocation_id = $1`, ended).
		Scan(&ids, &leader); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] == playerA || ids[1] != playerB || leader == playerA || leader != ids[0] {
		t.Fatalf("ended allocation after erase: %v leader %s", ids, leader)
	}
	// The live allocation is unchanged.
	if err := db.QueryRow(ctx, `SELECT player_ids::text[] FROM allocation WHERE allocation_id = $1`, live).Scan(&ids); err != nil || ids[0] != playerA {
		t.Fatalf("live allocation was changed: %v %v", ids, err)
	}

	again, err := p.EraseSubject(ctx, player)
	if err != nil || again[0].Rows != 0 || again[2].Rows != 0 {
		t.Fatalf("second erase = %+v, %v", again, err)
	}
	exp, _, _ = p.ExportSubject(ctx, player)
	if len(exp.Allocations) != 1 || exp.Allocations[0].AllocationID != live || len(exp.RoomEvents) != 0 {
		t.Fatalf("export after erase = %+v", exp)
	}
}

func TestRetentionDeletesOnlyOldToldAllocations(t *testing.T) {
	p, db := newPool(t)
	mustRegister(t, p, serverAlpha)
	ctx := t.Context()
	old := insertSubjectAllocation(t, db, serverAlpha, []string{playerA}, playerA, 100*24*time.Hour, false)
	untold := insertSubjectAllocation(t, db, serverAlpha, []string{playerA}, playerA, 100*24*time.Hour, true)
	recent := insertSubjectAllocation(t, db, serverAlpha, []string{playerB}, playerB, time.Hour, false)
	live := insertSubjectAllocation(t, db, serverAlpha, []string{playerB}, playerB, 0, false)
	if _, err := db.Exec(ctx, `INSERT INTO room_event (room_id, allocation_id, type, player_id, at)
		VALUES ('r1', $1, 'joined', $2, now() - interval '100 days')`, old, playerA); err != nil {
		t.Fatal(err)
	}
	keep := 90 * 24 * time.Hour

	// Another copy holds the lock: this one skips and deletes nothing.
	conn, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, RetentionLockKey); err != nil {
		t.Fatal(err)
	}
	if _, _, ran, err := p.SweepRetention(ctx, keep, time.Now()); err != nil || ran {
		t.Fatalf("sweep under another copy's lock: ran %v, %v", ran, err)
	}
	_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, RetentionLockKey)
	conn.Release()

	a, e, ran, err := p.SweepRetention(ctx, keep, time.Now())
	if err != nil || !ran || a != 1 || e != 1 {
		t.Fatalf("sweep = %d allocations, %d events, ran %v, %v", a, e, ran, err)
	}
	for id, want := range map[string]bool{old: false, untold: true, recent: true, live: true} {
		var n int
		_ = db.QueryRow(ctx, `SELECT count(*) FROM allocation WHERE allocation_id = $1`, id).Scan(&n)
		if (n == 1) != want {
			t.Errorf("allocation %s present = %v, want %v", id, n == 1, want)
		}
	}
	if a, e, ran, _ := p.SweepRetention(ctx, 0, time.Now()); a != 0 || e != 0 || !ran {
		t.Fatalf("a zero retention deleted %d, %d", a, e)
	}
}
