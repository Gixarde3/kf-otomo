package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/player"
	"github.com/otomo-live/otomo/services/matchmaker/internal/rules"
	"github.com/otomo-live/otomo/services/matchmaker/internal/session"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/internal/testdb"
)

// playerDescriptor is the Allocator's object as formation stores it: the thing a client needs to
// connect, and the only thing the matched read may say about the match.
const playerDescriptor = `{"transport":"otomo-udp","region":"default","host":"10.0.0.5",` +
	`"ports":{"master":7777,"game":7778,"name":7779},"proxied":true}`

// fakeRoster answers with the roster a test registered for a party id and ErrPartyNotFound for
// every other, which is how Session answers. It is a map rather than a call log: these tests are
// about what the route does with membership, not about how it asks.
type fakeRoster map[string]session.Roster

func (f fakeRoster) Roster(_ context.Context, partyID string) (session.Roster, error) {
	if got, ok := f[partyID]; ok {
		return got, nil
	}
	return session.Roster{}, &session.PartyNotFoundError{PartyID: partyID}
}

// newPlayerQueue returns the real queue on the test Postgres and Valkey. The queue is the thing
// these routes are tested against: a fake would prove the handler calls something, not that the
// ticket it answers is the one the queue holds.
func newPlayerQueue(t *testing.T) *store.Queue {
	t.Helper()
	db, _ := testdb.Open(t)
	vk, prefix := testdb.Valkey(t)
	return &store.Queue{DB: db, Index: store.NewIndex(vk, prefix)}
}

// partyOf returns a roster for a party of one leader and a second member.
func partyOf(leader string) session.Roster {
	return session.Roster{
		PartyID:  uuid.New().String(),
		LeaderID: leader,
		Players:  []string{leader, uuid.New().String()},
		Size:     2,
		Revision: 3,
	}
}

// call runs a player route with an optional verified identity and returns the status, the
// decoded body and the raw body. A subject of "" sends no identity, which is what a request that
// somehow reached a handler without the guard looks like.
func playerCall(t *testing.T, h http.Handler, method, target, body, subject string) (int, map[string]any, string) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rdr)
	req.Header.Set("Content-Type", "application/json")
	ctx := req.Context()
	if subject != "" {
		ctx = player.WithIdentity(ctx, &player.Identity{Subject: subject})
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req.WithContext(ctx))

	raw := rec.Body.String()
	var out map[string]any
	if raw != "" {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: the body is not JSON: %v (%s)", method, target, err, raw)
		}
	}
	return rec.Code, out, raw
}

func matchURL(partyID string) string { return PlayerMatchPath + "?party_id=" + partyID }

// laneBody is a POST body for a lane no other test uses. A pool named per test keeps one test's
// queued entries out of another's claim: the queue is durable and the test database is shared, so
// a fixed pool name would let a leftover row be claimed instead of the party under test.
func laneBody() string {
	pool := "pool-" + uuid.New().String()
	addTestPool(pool, rules.Pool{MatchSize: 8, PartyMaxSize: 4, Transport: "otomo-udp",
		Lobby: map[string][]string{"mode": {"standard", "practice"}}, Queue: rules.Queue{MaxWaitSeconds: 180}})
	return `{"pool_id":"` + pool + `","settings":{"mode":"standard"}}`
}

// testRules holds every pool laneBody has named, so the matchmaking.rules a handler reads name the
// pool its test queued in.
var testRules = struct {
	sync.Mutex
	pools map[string]rules.Pool
}{pools: map[string]rules.Pool{}}

func addTestPool(id string, p rules.Pool) {
	testRules.Lock()
	defer testRules.Unlock()
	testRules.pools[id] = p
}

// testPools is PlayerDeps.Rules for these tests: a snapshot of every pool named so far.
func testPools() *rules.Rules {
	testRules.Lock()
	defer testRules.Unlock()
	r := &rules.Rules{DefaultPool: "default", Pools: map[string]rules.Pool{}}
	for id, p := range testRules.pools {
		r.Pools[id] = p
	}
	return r
}

func errorCode(body map[string]any) string {
	if e, ok := body["error"].(map[string]any); ok {
		code, _ := e["code"].(string)
		return code
	}
	return ""
}

// TestPlayerEnqueueThenRepeatReturnsTheSameTicket: queuing is idempotent per party. The repeat is
// a 200 rather than a 201 — it wrote nothing — and it answers the first call's ticket, so a client
// that retried because it lost the answer does not end up with two entries.
func TestPlayerEnqueueThenRepeatReturnsTheSameTicket(t *testing.T) {
	q := newPlayerQueue(t)
	leader := uuid.New().String()
	roster := partyOf(leader)
	h := Enqueue(PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools})
	body := laneBody()

	status, first, _ := playerCall(t, h, http.MethodPost, matchURL(roster.PartyID), body, leader)
	if status != http.StatusCreated {
		t.Fatalf("enqueue: status %d (%v), want 201", status, first)
	}
	if first["ticket_id"] == nil || !strings.HasPrefix(first["ticket_id"].(string), "q_") {
		t.Fatalf("enqueue answered ticker %v, want q_...", first["ticket_id"])
	}
	if first["state"] != StateQueued || first["party_size"] != float64(2) {
		t.Fatalf("enqueue = %v, want queued for a party of two read from the roster", first)
	}
	if first["position"] != float64(1) || first["settings_key"] != "mode=standard" {
		t.Fatalf("enqueue = %v, want position 1 on mode=standard", first)
	}

	status, again, _ := playerCall(t, h, http.MethodPost, matchURL(roster.PartyID), body, leader)
	if status != http.StatusOK {
		t.Fatalf("repeat: status %d (%v), want 200", status, again)
	}
	if again["ticket_id"] != first["ticket_id"] {
		t.Fatalf("repeat answered ticket %v, want %v", again["ticket_id"], first["ticket_id"])
	}
	if again["created"] != false {
		t.Fatalf("repeat = %v, want created=false", again)
	}
}

// TestEnqueueTakesThePartySizeFromSession: the size is read from the roster, so a client cannot
// queue a party of one and arrive in a match of four. A body that tries to set it is refused as
// an unknown field, which is the same answer any other invented field gets.
func TestEnqueueTakesThePartySizeFromSession(t *testing.T) {
	leader := uuid.New().String()
	roster := partyOf(leader)
	h := Enqueue(PlayerDeps{Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools})

	status, body, _ := playerCall(t, h, http.MethodPost, matchURL(roster.PartyID), `{"party_size":4}`, leader)
	if status != http.StatusBadRequest || errorCode(body) != "invalid_body" {
		t.Fatalf("status %d code %q, want 400 invalid_body", status, errorCode(body))
	}
}

// TestAnotherPlayerCannotCancelTheParty: the roster says who the party's leader is, and the
// token says who is calling. A stranger is 403 and the entry stays queued — the party is not
// theirs to withdraw.
func TestAnotherPlayerCannotCancelTheParty(t *testing.T) {
	q := newPlayerQueue(t)
	leader := uuid.New().String()
	roster := partyOf(leader)
	rosters := fakeRoster{roster.PartyID: roster}
	enqueue := Enqueue(PlayerDeps{Queue: q, Roster: rosters, Rules: testPools})
	cancel := CancelMatch(PlayerDeps{Queue: q, Roster: rosters, Rules: testPools})

	status, queued, _ := playerCall(t, enqueue, http.MethodPost, matchURL(roster.PartyID), laneBody(), leader)
	if status != http.StatusCreated {
		t.Fatalf("enqueue: status %d (%v)", status, queued)
	}

	status, body, _ := playerCall(t, cancel, http.MethodDelete, matchURL(roster.PartyID), "", roster.Players[1])
	if status != http.StatusForbidden || errorCode(body) != "forbidden" {
		t.Fatalf("a member who is not the leader: status %d code %q, want 403 forbidden", status, errorCode(body))
	}

	// A player in no party at all gets the same refusal, and learns nothing about the party.
	stranger := uuid.New().String()
	status, body, _ = playerCall(t, cancel, http.MethodDelete, matchURL(roster.PartyID), "", stranger)
	if status != http.StatusForbidden || errorCode(body) != "forbidden" {
		t.Fatalf("a stranger: status %d code %q, want 403 forbidden", status, errorCode(body))
	}

	state, err := q.DB.PartyState(context.Background(), roster.PartyID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Idle() || state.Entry.TicketID != queued["ticket_id"] {
		t.Fatalf("state = %+v, want the party still queued on its ticket", state)
	}
}

// TestCancelIsIdempotentOnTheWire: the first cancel withdraws the entry, the second answers the
// same ticket with cancelled=false, and the party's read is idle.
func TestCancelIsIdempotentOnTheWire(t *testing.T) {
	q := newPlayerQueue(t)
	leader := uuid.New().String()
	roster := partyOf(leader)
	deps := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools}

	if status, body, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), laneBody(), leader); status != http.StatusCreated {
		t.Fatalf("enqueue: status %d (%v)", status, body)
	}
	status, first, _ := playerCall(t, CancelMatch(deps), http.MethodDelete, matchURL(roster.PartyID), "", leader)
	if status != http.StatusOK || first["cancelled"] != true || first["state"] != StateIdle {
		t.Fatalf("cancel = %d %v, want 200 with cancelled=true", status, first)
	}
	status, again, _ := playerCall(t, CancelMatch(deps), http.MethodDelete, matchURL(roster.PartyID), "", leader)
	if status != http.StatusOK || again["cancelled"] != false {
		t.Fatalf("second cancel = %d %v, want 200 with cancelled=false", status, again)
	}
	if again["ticket_id"] != first["ticket_id"] {
		t.Fatalf("second cancel answered %v, want %v", again["ticket_id"], first["ticket_id"])
	}

	status, idle, _ := playerCall(t, MatchState(deps), http.MethodGet, matchURL(roster.PartyID), "", leader)
	if status != http.StatusOK || idle["state"] != StateIdle {
		t.Fatalf("read after cancel = %d %v, want idle", status, idle)
	}
}

// TestCancelAfterMatchSaysMatched: a party whose match has just been written is told so — 409
// already_matched, the store's own error — rather than being cancelled out of a match it is in.
func TestCancelAfterMatchSaysMatched(t *testing.T) {
	q := newPlayerQueue(t)
	leader := uuid.New().String()
	roster := partyOf(leader)
	deps := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools}

	if status, body, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), laneBody(), leader); status != http.StatusCreated {
		t.Fatalf("enqueue: status %d (%v)", status, body)
	}
	formMatchFor(t, q, roster.PartyID)

	status, body, _ := playerCall(t, CancelMatch(deps), http.MethodDelete, matchURL(roster.PartyID), "", leader)
	if status != http.StatusConflict || errorCode(body) != "already_matched" {
		t.Fatalf("cancel after a match: status %d code %q, want 409 already_matched", status, errorCode(body))
	}
}

// TestMatchedReadReturnsTheFormationDescriptor is the contract a client depends on: the read says
// `in_match`, names the match, and hands back the Allocator's descriptor byte for byte — and says
// nothing about the other players in it.
func TestMatchedReadReturnsTheFormationDescriptor(t *testing.T) {
	q := newPlayerQueue(t)
	leader := uuid.New().String()
	roster := partyOf(leader)
	deps := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools}

	status, queued, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), laneBody(), leader)
	if status != http.StatusCreated {
		t.Fatalf("enqueue: status %d (%v)", status, queued)
	}
	matchID := formMatchFor(t, q, roster.PartyID)

	status, got, raw := playerCall(t, MatchState(deps), http.MethodGet, matchURL(roster.PartyID), "", roster.Players[1])
	if status != http.StatusOK {
		t.Fatalf("read: status %d (%v)", status, got)
	}
	if got["state"] != StateInMatch {
		t.Fatalf("state = %v, want %s", got["state"], StateInMatch)
	}
	match, ok := got["match"].(map[string]any)
	if !ok {
		t.Fatalf("read = %v, want a match object", got)
	}
	if match["match_id"] != matchID {
		t.Errorf("match_id = %v, want %s", match["match_id"], matchID)
	}
	if match["transport"] != "otomo-udp" || match["region"] != "default" {
		t.Errorf("match = %v, want the transport and region formation wrote", match)
	}
	// jsonb canonicalises the object's key order and spacing, so the descriptor is compared as
	// the object it is rather than as the bytes it was written from: a client parses it either
	// way, and the point is that no field was added, dropped or changed.
	var want map[string]any
	if err := json.Unmarshal([]byte(playerDescriptor), &want); err != nil {
		t.Fatal(err)
	}
	rawDescriptor, err := json.Marshal(match["descriptor"])
	if err != nil {
		t.Fatal(err)
	}
	var have map[string]any
	if err := json.Unmarshal(rawDescriptor, &have); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(have, want) {
		t.Errorf("descriptor = %s, want the object %s", rawDescriptor, playerDescriptor)
	}
	if strings.Contains(raw, "player_ids") || strings.Contains(raw, "players") {
		t.Errorf("the matched read names other players: %s", raw)
	}
	if got["ticket_id"] != nil {
		t.Errorf("the matched read still carries the queue ticket: %v", got["ticket_id"])
	}
}

// TestPlayerReadIsIdleWithoutAnEntry: a party that is not queued and not matched reads idle, with
// a 200. Every player is idle most of the time; a 404 here would make a poller interpret errors.
func TestPlayerReadIsIdleWithoutAnEntry(t *testing.T) {
	leader := uuid.New().String()
	roster := partyOf(leader)
	h := MatchState(PlayerDeps{Queue: newPlayerQueue(t), Roster: fakeRoster{roster.PartyID: roster}})

	status, body, _ := playerCall(t, h, http.MethodGet, matchURL(roster.PartyID), "", leader)
	if status != http.StatusOK || body["state"] != StateIdle {
		t.Fatalf("idle read = %d %v, want 200 idle", status, body)
	}
}

// TestPlayerRoutesRefuseAMalformedOrUnknownParty: the party id must be a UUID, and a party
// Session does not hold is 404 rather than "you are not a member" — there is nothing to be a
// member of.
func TestPlayerRoutesRefuseAMalformedOrUnknownParty(t *testing.T) {
	leader := uuid.New().String()
	h := MatchState(PlayerDeps{Roster: fakeRoster{}})

	if status, body, _ := playerCall(t, h, http.MethodGet, PlayerMatchPath, "", leader); status != http.StatusBadRequest || errorCode(body) != "invalid_request" {
		t.Fatalf("no party id: status %d code %q, want 400 invalid_request", status, errorCode(body))
	}
	if status, body, _ := playerCall(t, h, http.MethodGet, PlayerMatchPath+"?party_id=nope", "", leader); status != http.StatusBadRequest || errorCode(body) != "invalid_request" {
		t.Fatalf("a party id that is not a UUID: status %d code %q, want 400 invalid_request", status, errorCode(body))
	}
	unknown := uuid.New().String()
	if status, body, _ := playerCall(t, h, http.MethodGet, matchURL(unknown), "", leader); status != http.StatusNotFound || errorCode(body) != "not_found" {
		t.Fatalf("an unknown party: status %d code %q, want 404 not_found", status, errorCode(body))
	}
}

// TestPlayerRouteWithoutAnIdentityIs401: a handler that reached the router without the guard
// refuses rather than treating "no caller" as "no restriction". The guard is what answers a real
// request, and this is the fail-closed half of it.
func TestPlayerRouteWithoutAnIdentityIs401(t *testing.T) {
	leader := uuid.New().String()
	roster := partyOf(leader)
	h := Enqueue(PlayerDeps{Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools})

	status, body, _ := playerCall(t, h, http.MethodPost, matchURL(roster.PartyID), laneBody(), "")
	if status != http.StatusUnauthorized || errorCode(body) != player.ReasonMissingToken {
		t.Fatalf("status %d code %q, want 401 missing_token", status, errorCode(body))
	}
}

// formMatchFor claims the party's live entry and writes an active match for it with the
// Allocator's descriptor, the way formation does — one claim, then one transaction. It returns the
// match id. Seeding the match this way is what lets these tests be about the read rather than
// about the formation worker, which has its own tests.
func formMatchFor(t *testing.T, q *store.Queue, partyID string, players ...string) string {
	t.Helper()
	ctx := context.Background()
	entry, err := q.DB.LiveEntry(ctx, partyID)
	if err != nil {
		t.Fatalf("read the live entry: %v", err)
	}
	if len(players) == 0 {
		players = []string{uuid.New().String(), uuid.New().String()}
	}
	matchID := uuid.New().String()
	claim, err := q.DB.ClaimForMatch(ctx, entry.Lane(), store.Policy{MatchSize: entry.PartySize, PartyMaxSize: entry.PartySize}, matchID, 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := q.DB.FormMatch(ctx, store.Formation{
		MatchID: matchID,
		Lane:    claim.Lane,
		Groups: []store.MatchGroup{{
			PartyID:   partyID,
			EntryID:   entry.EntryID,
			PartySize: entry.PartySize,
			PlayerIDs: players,
		}},
		Placement: store.Placement{
			AllocationID: uuid.New().String(),
			Transport:    "otomo-udp",
			Region:       "default",
			Descriptor:   json.RawMessage(playerDescriptor),
		},
	}); err != nil {
		t.Fatalf("form match: %v", err)
	}
	return matchID
}
