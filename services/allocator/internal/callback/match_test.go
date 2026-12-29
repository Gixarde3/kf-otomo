package callback

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	callbackMatch = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"

	// matchmakerKey stands in for matchmaker_allocator.key, a different file from Session's.
	matchmakerKey = "bWF0Y2htYWtlci1hbGxvY2F0b3ItY2FsbGJhY2sta2V5" // gitleaks:allow (test fixture)
)

// insertEndedMatch writes an ended match allocation that is already in the outbox and due now:
// no party, no player ids, the size it reserved for.
func insertEndedMatch(t *testing.T, db *pgxpool.Pool, reason string) string {
	t.Helper()
	var id string
	err := db.QueryRow(t.Context(), `
		INSERT INTO allocation (
			allocation_id, match_id, player_count, server_id, status,
			expires_at, ended_at, end_reason, callback_pending
		)
		VALUES (
			gen_random_uuid(), $1::text::uuid, 4, $2, 'ended',
			now(), now(), $3, true
		)
		RETURNING allocation_id::text`, callbackMatch, callbackServer, reason).Scan(&id)
	if err != nil {
		t.Fatalf("insert ended match allocation: %v", err)
	}
	return id
}

// newMatchNotifier wires a drain at the fake Session and at a fake Matchmaker.
func newMatchNotifier(db *pgxpool.Pool, session, matchmaker *fakeSession) *Notifier {
	return newNotifier(db, session).WithMatchmaker(matchmaker.server.URL, matchmakerKey)
}

// A match end goes to the Matchmaker's ended route (03-matchmaker §7.5) with the Matchmaker's own
// key and {match_id, allocation_id, reason}, and never to Session, which has no party to end.
func TestDrainSendsAMatchEndToTheMatchmaker(t *testing.T) {
	db := openDB(t)
	session := newFakeSession(t, http.StatusNoContent)
	matchmaker := newFakeSession(t, http.StatusNoContent)
	id := insertEndedMatch(t, db, "server_dead")

	sent, failed, err := newMatchNotifier(db, session, matchmaker).Drain(t.Context())
	if err != nil || sent != 1 || failed != 0 {
		t.Fatalf("Drain = (sent %d, failed %d, %v), want (1, 0, nil)", sent, failed, err)
	}
	if n := session.count(); n != 0 {
		t.Fatalf("Session saw %d requests for a match end", n)
	}
	reqs := matchmaker.all()
	if len(reqs) != 1 {
		t.Fatalf("the Matchmaker saw %d requests, want 1", len(reqs))
	}
	got := reqs[0]
	if got.method != http.MethodPost || got.path != "/internal/matchmaker/matches/"+callbackMatch+"/ended" {
		t.Errorf("request = %s %s, want POST to the match's ended route", got.method, got.path)
	}
	if got.authorization != "Bearer "+matchmakerKey {
		t.Errorf("Authorization = %q, want the Matchmaker's key", got.authorization)
	}
	if got.contentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got.contentType)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(got.body), &body); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, got.body)
	}
	if len(body) != 3 || body["match_id"] != callbackMatch || body["allocation_id"] != id || body["reason"] != "server_dead" {
		t.Errorf("body = %v, want exactly {match_id, allocation_id, reason}", body)
	}
	if row := getOutbox(t, db, id); row.pending || row.nextAtSet {
		t.Errorf("outbox = %+v, want cleared after a 2xx", row)
	}
}

// One drain over a mixed backlog sends each end to its owner. Before match ends were in the
// outbox, a row with no party could not even be read by the claim.
func TestDrainSendsEachEndToItsOwner(t *testing.T) {
	db := openDB(t)
	session := newFakeSession(t, http.StatusNoContent)
	matchmaker := newFakeSession(t, http.StatusNoContent)
	partyEnd := insertEnded(t, db, "ended")
	matchEnd := insertEndedMatch(t, db, "expired")

	sent, failed, err := newMatchNotifier(db, session, matchmaker).Drain(t.Context())
	if err != nil || sent != 2 || failed != 0 {
		t.Fatalf("Drain = (sent %d, failed %d, %v), want (2, 0, nil)", sent, failed, err)
	}
	if reqs := session.all(); len(reqs) != 1 || reqs[0].path != "/internal/session/allocations/"+partyEnd+"/ended" {
		t.Errorf("Session saw %+v, want the party end only", reqs)
	}
	if reqs := matchmaker.all(); len(reqs) != 1 || reqs[0].path != "/internal/matchmaker/matches/"+callbackMatch+"/ended" {
		t.Errorf("the Matchmaker saw %+v, want the match end only", reqs)
	}
	if getOutbox(t, db, matchEnd).pending || getOutbox(t, db, partyEnd).pending {
		t.Error("a delivered end is still pending")
	}
}

// A match end is never given up. Session has a repair poll to fall back on; the Matchmaker has
// none for a match that is already active, so a dropped end would leave its parties matched for
// good. The retries back off to a minute apart instead.
func TestDrainNeverGivesUpOnAMatchEnd(t *testing.T) {
	db := openDB(t)
	session := newFakeSession(t, http.StatusNoContent)
	matchmaker := newFakeSession(t, http.StatusServiceUnavailable)
	id := insertEndedMatch(t, db, "ended")
	n := newMatchNotifier(db, session, matchmaker)

	const attempts = maxAttempts + 3
	for i := 1; i <= attempts; i++ {
		if _, err := db.Exec(t.Context(), `
			UPDATE allocation SET callback_next_at = now() - interval '1 second'
			WHERE allocation_id = $1::text::uuid`, id); err != nil {
			t.Fatal(err)
		}
		if sent, failed, err := n.Drain(t.Context()); err != nil || sent != 0 || failed != 1 {
			t.Fatalf("attempt %d: Drain = (sent %d, failed %d, %v), want (0, 1, nil)", i, sent, failed, err)
		}
	}
	row := getOutbox(t, db, id)
	if !row.pending || !row.nextAtFuture || row.attempts != attempts {
		t.Fatalf("outbox = %+v, want still pending, due later, %d attempts", row, attempts)
	}

	// Once the Matchmaker answers, the end is delivered and cleared.
	matchmaker.mu.Lock()
	matchmaker.status = http.StatusNoContent
	matchmaker.mu.Unlock()
	if _, err := db.Exec(t.Context(), `
		UPDATE allocation SET callback_next_at = now() - interval '1 second'
		WHERE allocation_id = $1::text::uuid`, id); err != nil {
		t.Fatal(err)
	}
	if sent, _, err := n.Drain(t.Context()); err != nil || sent != 1 {
		t.Fatalf("Drain after recovery = (sent %d, %v), want 1", sent, err)
	}
	if getOutbox(t, db, id).pending {
		t.Error("a delivered match end is still pending")
	}
}

// A drain built without the Matchmaker keeps a match end pending rather than sending it to
// Session or dropping it.
func TestDrainWithoutAMatchmakerKeepsTheMatchEnd(t *testing.T) {
	db := openDB(t)
	session := newFakeSession(t, http.StatusNoContent)
	id := insertEndedMatch(t, db, "ended")

	if sent, failed, err := newNotifier(db, session).Drain(t.Context()); err != nil || sent != 0 || failed != 1 {
		t.Fatalf("Drain = (sent %d, failed %d, %v), want (0, 1, nil)", sent, failed, err)
	}
	if n := session.count(); n != 0 {
		t.Fatalf("Session saw %d requests for a match end", n)
	}
	if !getOutbox(t, db, id).pending {
		t.Error("the match end left the outbox")
	}
}

// The schedule for a match end: Session's 1, 2, 4, 8 seconds, then doubling to a one-minute cap.
func TestMatchRetryBackoffIsCapped(t *testing.T) {
	for attempts, want := range map[int16]time.Duration{
		1: time.Second, 4: 8 * time.Second, 6: 32 * time.Second, 7: time.Minute, 40: time.Minute, 32767: time.Minute,
	} {
		if got := matchRetryBackoff(attempts); got != want {
			t.Errorf("matchRetryBackoff(%d) = %s, want %s", attempts, got, want)
		}
	}
}
