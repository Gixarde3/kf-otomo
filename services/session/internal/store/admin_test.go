package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/events"
)

var staff = Entry{ActorID: "staff-7", ActorName: "Grace Hopper"}

// auditFor returns the audit rows whose target is target, newest first.
func auditFor(t *testing.T, db *DB, target string) []AuditRecord {
	t.Helper()
	all, _, err := db.ListAudit(t.Context(), AuditQuery{}, 200)
	if err != nil {
		t.Fatal(err)
	}
	var out []AuditRecord
	for _, e := range all {
		if e.Target == target {
			out = append(out, e)
		}
	}
	return out
}

// TestForceDisbandDuringAMatchIsAuditedAndTheCallbackFindsNothing is SE-7's criterion in
// the store, and doc 14 §2 note 2: staff may disband an in_game party, the audit row
// commits with the delete, every member is told, and the Allocator's later callback
// finds no party.
func TestForceDisbandDuringAMatchIsAuditedAndTheCallbackFindsNothing(t *testing.T) {
	db := testDB(t)
	leader, member, alloc, p := inGameLobby(t, db)

	actor := staff
	actor.Details = map[string]any{"reason": "griefing report 812"}
	gone, notices, err := db.ForceDisband(t.Context(), p.ID, len(p.Members), actor)
	if err != nil || gone.Party.ID != p.ID {
		t.Fatalf("ForceDisband = %+v, %v", gone, err)
	}
	if gone.AuditID < 1 || gone.At.IsZero() {
		t.Errorf("no audit row in the result: %+v", gone)
	}
	told := noticesOf(notices, events.TypePartyDisbanded)
	if !told[leader] || !told[member] {
		t.Errorf("party.disbanded went to %v, want both", told)
	}
	if _, err := db.GetParty(t.Context(), leader); !errors.Is(err, ErrNotInParty) {
		t.Errorf("leader after the disband = %v, want ErrNotInParty", err)
	}

	rows := auditFor(t, db, p.ID)
	if len(rows) != 1 || rows[0].Action != ActionDisbandForced || rows[0].ActorID != "staff-7" || rows[0].ActorName != "Grace Hopper" {
		t.Fatalf("audit rows = %+v", rows)
	}
	var details map[string]any
	if err := json.Unmarshal(rows[0].Details, &details); err != nil {
		t.Fatal(err)
	}
	if details["state"] != StateInGame || details["allocation_id"] != alloc || details["reason"] != "griefing report 812" {
		t.Errorf("details = %v", details)
	}

	if _, _, done, err := db.ReturnFromGame(t.Context(), p.ID, alloc, "ended"); err != nil || done {
		t.Errorf("callback after the disband = %v %v, want nothing done", done, err)
	}
	if _, _, err := db.ForceDisband(t.Context(), p.ID, len(p.Members), staff); !errors.Is(err, ErrPartyNotFound) {
		t.Errorf("second disband = %v, want ErrPartyNotFound", err)
	}
}

// TestADisbandWhoseAuditFailsDeletesNothing: the audit row and the delete are one
// transaction (SES-A5).
func TestADisbandWhoseAuditFailsDeletesNothing(t *testing.T) {
	db := testDB(t)
	leader := player(t, db)
	p, _, err := db.CreateParty(t.Context(), leader, 4, seedSettings)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.ForceDisband(t.Context(), p.ID, len(p.Members), Entry{ActorID: "staff-7"}); err == nil {
		t.Fatal("a disband with no actor name was accepted")
	}
	if _, err := db.GetParty(t.Context(), leader); err != nil {
		t.Errorf("the party is gone after a failed audit: %v", err)
	}
	if rows := auditFor(t, db, p.ID); len(rows) != 0 {
		t.Errorf("audit rows = %+v, want none", rows)
	}
}

func TestListAuditPagesNewestFirst(t *testing.T) {
	db := testDB(t)
	var targets []string
	for range 3 {
		leader := player(t, db)
		p, _, err := db.CreateParty(t.Context(), leader, 4, seedSettings)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := db.ForceDisband(t.Context(), p.ID, len(p.Members), staff); err != nil {
			t.Fatal(err)
		}
		targets = append(targets, p.ID)
	}
	actor := "Grace Hopper"
	first, next, err := db.ListAudit(t.Context(), AuditQuery{Actor: &actor}, 2)
	if err != nil || len(first) != 2 || next == nil {
		t.Fatalf("first page = %d rows, next %v, %v", len(first), next, err)
	}
	if first[0].Target != targets[2] || first[1].Target != targets[1] || first[0].ID <= first[1].ID {
		t.Errorf("first page is not newest first: %+v", first)
	}
	second, _, err := db.ListAudit(t.Context(), AuditQuery{Actor: &actor, Before: next}, 2)
	if err != nil || len(second) == 0 || second[0].Target != targets[0] {
		t.Errorf("second page starts with %+v, %v; want the oldest disband", second, err)
	}
}

// playerNames runs ListPlayers and returns "name#disc" for each row.
func playerNames(t *testing.T, db *DB, q string, after *PlayerCursor, limit int) []string {
	t.Helper()
	rows, err := db.ListPlayers(t.Context(), q, after, limit)
	if err != nil {
		t.Fatalf("ListPlayers(%q): %v", q, err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, fmt.Sprintf("%s#%d", r.DisplayName, r.Discriminator))
	}
	return out
}

// addProfile creates a profile with a name no other test uses, and removes it after the test.
func addProfile(t *testing.T, db *DB, name string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, _, err := db.InitProfile(t.Context(), id, func() string { return name }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(), "delete from player_profile where player_id = $1", id.String())
	})
	return id
}

func TestListPlayersSearchesByPrefixIDAndTag(t *testing.T) {
	db := testDB(t)
	stem := "zq" + strings.ReplaceAll(uuid.New().String(), "-", "")[:10]
	a := addProfile(t, db, stem+"Alpha")
	addProfile(t, db, stem+"Beta")
	addProfile(t, db, strings.ToUpper(stem)+"Gamma")

	got := playerNames(t, db, stem, nil, 10)
	if len(got) != 3 {
		t.Fatalf("prefix, any case = %v", got)
	}
	if got := playerNames(t, db, "%", nil, 1); len(got) == 1 && !strings.HasPrefix(got[0], "%") {
		t.Errorf("a percent sign matched as a wildcard: %v", got)
	}
	rows, err := db.ListPlayers(t.Context(), a.String(), nil, 10)
	if err != nil || len(rows) != 1 || rows[0].PlayerID != a {
		t.Fatalf("by id = %v, %v", rows, err)
	}
	tag := fmt.Sprintf("%s#%d", rows[0].DisplayName, rows[0].Discriminator)
	if got := playerNames(t, db, strings.ToLower(tag), nil, 10); len(got) != 1 || got[0] != tag {
		t.Errorf("by tag = %v, want %s", got, tag)
	}
}

func TestListPlayersPagesByNameWithoutGaps(t *testing.T) {
	db := testDB(t)
	stem := "yq" + strings.ReplaceAll(uuid.New().String(), "-", "")[:10]
	for _, suffix := range []string{"a", "b", "c", "d", "e"} {
		addProfile(t, db, stem+suffix)
	}

	var seen []string
	var after *PlayerCursor
	for range 4 {
		rows, err := db.ListPlayers(t.Context(), stem, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			seen = append(seen, r.DisplayName)
		}
		c := CursorOf(rows[len(rows)-1])
		after = &c
	}
	if len(seen) != 5 || seen[0] != stem+"a" || seen[4] != stem+"e" {
		t.Errorf("paged %v", seen)
	}
}

func TestListPlayersShowsTheParty(t *testing.T) {
	db := testDB(t)
	_, _, _, p := inGameLobby(t, db)
	rows, err := db.ListPlayers(t.Context(), p.LeaderID, nil, 1)
	if err != nil || len(rows) != 1 || rows[0].PartyID != p.ID {
		t.Fatalf("rows = %+v, %v; want party %s", rows, err, p.ID)
	}
}

// A staff screen shows a party, someone joins, and the operator confirms: the disband
// refuses rather than remove a player the operator never saw, and leaves everything as
// it was.
func TestForceDisbandRefusesAStaleMemberCount(t *testing.T) {
	db := testDB(t)
	_, _, _, p := inGameLobby(t, db)

	_, notices, err := db.ForceDisband(t.Context(), p.ID, len(p.Members)+1, staff)
	var stale *StalePartyError
	if !errors.As(err, &stale) || stale.Members != len(p.Members) {
		t.Fatalf("ForceDisband = %v, want a StalePartyError naming %d", err, len(p.Members))
	}
	if len(notices) != 0 {
		t.Errorf("a refused disband told %d players", len(notices))
	}
	var count int
	if err := db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM party WHERE party_id = $1`, p.ID).Scan(&count); err != nil || count != 1 {
		t.Errorf("the party is gone: %d, %v", count, err)
	}
	if err := db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_log WHERE target = $1`, p.ID).Scan(&count); err != nil || count != 0 {
		t.Errorf("a refused disband wrote %d audit rows, %v", count, err)
	}
}

// The audit id in the answer is the row the audit feed shows.
func TestForceDisbandAnswersTheAuditRow(t *testing.T) {
	db := testDB(t)
	_, _, _, p := inGameLobby(t, db)
	gone, _, err := db.ForceDisband(t.Context(), p.ID, len(p.Members), staff)
	if err != nil {
		t.Fatal(err)
	}
	var action, target string
	if err := db.Pool.QueryRow(t.Context(), `SELECT action, target FROM audit_log WHERE id = $1`, gone.AuditID).Scan(&action, &target); err != nil {
		t.Fatal(err)
	}
	if action != ActionDisbandForced || target != p.ID {
		t.Errorf("audit row %d = %s on %s", gone.AuditID, action, target)
	}
}

// A join that lands while the operator confirms must be seen. This holds the join open so
// the overlap is certain: without the party lock the disband counts the old members and
// removes a player the operator never saw.
func TestForceDisbandWaitsForAJoinInFlight(t *testing.T) {
	db := testDB(t)
	_, _, _, p := inGameLobby(t, db)
	joiner := player(t, db)

	join, err := db.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = join.Rollback(t.Context()) }()
	if _, err := join.Exec(t.Context(), `SELECT 1 FROM party WHERE party_id = $1 FOR UPDATE`, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := join.Exec(t.Context(), `INSERT INTO party_member (player_id, party_id) VALUES ($1, $2)`, joiner, p.ID); err != nil {
		t.Fatal(err)
	}

	disband := make(chan error, 1)
	go func() {
		_, _, err := db.ForceDisband(t.Context(), p.ID, len(p.Members), staff)
		disband <- err
	}()
	time.Sleep(200 * time.Millisecond)
	if err := join.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}

	var stale *StalePartyError
	if err := <-disband; !errors.As(err, &stale) || stale.Members != len(p.Members)+1 {
		t.Errorf("ForceDisband = %v, want a StalePartyError naming %d", err, len(p.Members)+1)
	}
}
