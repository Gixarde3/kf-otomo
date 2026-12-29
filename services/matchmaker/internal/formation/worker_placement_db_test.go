package formation

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// These tests run formation against the real Postgres and a fake Allocator over HTTP: the claim,
// the reservation and the match write are the production path, and only the Allocator's own
// database is absent. They skip without MATCHMAKER_TEST_DATABASE_URL.
//
// The descriptor a room server produces, as the Allocator answers it: a host, a port triple and
// proxied false. The match row has to be able to hand exactly this to a client.
const dbTestDescriptor = `{"transport":"photon","region":"eu-1","host":"rooms.eu.example",` +
	`"ports":{"master":5055,"game":5056,"name":5058},"proxied":false}`

// fakeAllocator is the Allocator's two match routes, answered from a script: what it reserved,
// what it was asked to release, and the bodies it was sent.
type fakeAllocator struct {
	t *testing.T

	mu            sync.Mutex
	allocationID  string
	reserveStatus int    // status to answer instead of 201, 0 for success
	reserveBody   string // body for reserveStatus, when it is not the default
	posted        []map[string]any
	released      []string
}

func newFakeAllocator(t *testing.T, allocationID string) (*fakeAllocator, *httptest.Server) {
	t.Helper()
	alloc := &fakeAllocator{t: t, allocationID: allocationID}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Errorf("%s %s arrived with no service key", r.Method, r.URL.Path)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/matches":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("reserve body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			matchID, _ := body["match_id"].(string)
			alloc.mu.Lock()
			alloc.posted = append(alloc.posted, body)
			status, raw := alloc.reserveStatus, alloc.reserveBody
			alloc.mu.Unlock()
			if status != 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(raw))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"allocation_id":"` + alloc.allocationID + `","match_id":"` + matchID + `",` +
				`"server_id":"room-eu-1","status":"reserved","player_count":4,` +
				`"descriptor":` + dbTestDescriptor + `,"expires_at":"2026-11-03T12:01:00Z"}`))

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/internal/allocations/"):
			alloc.mu.Lock()
			alloc.released = append(alloc.released, strings.TrimPrefix(r.URL.Path, "/internal/allocations/"))
			alloc.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return alloc, srv
}

func (a *fakeAllocator) snapshot() (posted []map[string]any, released []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]map[string]any(nil), a.posted...), append([]string(nil), a.released...)
}

// placedWorker is the production shape with the real Placer over the fake Allocator's URL.
func placedWorker(t *testing.T, db *store.DB, url string, timeout time.Duration, pool string) *Worker {
	t.Helper()
	return &Worker{
		Queue: db,
		Placement: Placer{
			Allocator: allocation.New(url, "dGVzdC1rZXktZm9yLXRoZS1hbGxvY2F0b3ItY2xpZW50", timeout),
			Region:    "default",
			Logger:    quietLogger(),
		},
		Roster:  sizedRoster{perParty: 2},
		Rules:   poolsWith("photon", 4, pool),
		Metrics: NewMetrics(),
		Logger:  quietLogger(),
	}
}

// The ticket's headline: a reservation is made, and the match is written active in one transaction
// with the allocation, the transport and region of the descriptor, and the descriptor itself in a
// form a player-facing API can hand to a client unchanged.
func TestAttemptWritesAnActiveMatchWithTheReservationsDescriptor(t *testing.T) {
	q, _, ctx := newFormationQueue(t)
	pool := "pool-" + uuid.New().String()
	lane := store.Lane{PoolID: pool, SettingsKey: "mode=standard"}

	allocated := uuid.New().String()
	alloc, srv := newFakeAllocator(t, allocated)

	enqueueParty(t, q, ctx, pool, 2)
	enqueueParty(t, q, ctx, pool, 2)

	at := placedWorker(t, q.DB, srv.URL, time.Second, pool).Attempt(ctx, lane)
	if at.Outcome != OutcomeFormed {
		t.Fatalf("outcome = %s (%s), want formed", at.Outcome, at.Reason)
	}

	posted, released := alloc.snapshot()
	if len(posted) != 1 {
		t.Fatalf("reservations = %d, want one for the whole match", len(posted))
	}
	if posted[0]["match_id"] != at.MatchID {
		t.Fatalf("reserved for match %v, want %s", posted[0]["match_id"], at.MatchID)
	}
	if posted[0]["player_count"] != float64(4) || posted[0]["transport"] != "photon" {
		t.Fatalf("reservation body = %v, want four players on photon", posted[0])
	}
	if len(released) != 0 {
		t.Fatalf("released = %v, want nothing released for a written match", released)
	}

	var (
		status      string
		allocation  string
		transport   string
		region      string
		host        string
		master      int
		proxied     bool
		descriptor  string
		reservedSet bool
	)
	if err := q.DB.Pool.QueryRow(ctx, `
		SELECT status, allocation_id::text, transport, region,
		       descriptor->>'host', (descriptor#>>'{ports,master}')::int, (descriptor->>'proxied')::bool,
		       descriptor::text, reserved_at IS NOT NULL
		FROM match WHERE match_id = $1::uuid`, at.MatchID).
		Scan(&status, &allocation, &transport, &region, &host, &master, &proxied, &descriptor, &reservedSet); err != nil {
		t.Fatalf("read the match: %v", err)
	}
	if status != store.MatchActive {
		t.Fatalf("status = %q, want active", status)
	}
	if allocation != allocated {
		t.Fatalf("allocation = %q, want %q", allocation, allocated)
	}
	if transport != "photon" || region != "eu-1" {
		t.Fatalf("transport/region = %q/%q, want the descriptor's photon/eu-1", transport, region)
	}
	if host != "rooms.eu.example" || master != 5055 || proxied {
		t.Fatalf("descriptor = %s, want the room server's host, port triple and proxied false", descriptor)
	}
	if !reservedSet {
		t.Fatal("an active match must record when it was reserved")
	}
	// The row carries the object, not a re-encoding of it: a later API hands this to a client.
	if !strings.Contains(descriptor, `"name": 5058`) && !strings.Contains(descriptor, `"name":5058`) {
		t.Fatalf("descriptor = %s, want the whole port triple", descriptor)
	}

	if n := countRows(t, q.DB, `SELECT count(*) FROM queue_entry WHERE pool_id = $1 AND status = 'matched'`, pool); n != 2 {
		t.Fatalf("matched entries = %d, want 2", n)
	}
}

// The negative the ticket asks for: with the Allocator unreachable, formation writes no match at
// all — certainly not an active one — and the parties go back to the queue rather than waiting for
// the claim to expire.
func TestAttemptLeavesNoActiveMatchWhenTheAllocatorIsUnreachable(t *testing.T) {
	q, _, ctx := newFormationQueue(t)
	pool := "pool-" + uuid.New().String()
	lane := store.Lane{PoolID: pool, SettingsKey: "mode=standard"}

	alloc, srv := newFakeAllocator(t, uuid.New().String())
	url := srv.URL
	srv.Close() // nothing is listening: a transport error, not a refusal

	first := enqueueParty(t, q, ctx, pool, 2)
	second := enqueueParty(t, q, ctx, pool, 2)

	worker := placedWorker(t, q.DB, url, 200*time.Millisecond, pool)

	at := worker.Attempt(ctx, lane)
	if at.Outcome != OutcomePlacementFailed {
		t.Fatalf("outcome = %s (%s), want placement_failed", at.Outcome, at.Reason)
	}
	if n := countRows(t, q.DB, `SELECT count(*) FROM match WHERE pool_id = $1`, pool); n != 0 {
		t.Fatalf("matches = %d, want none: an unreachable allocator is not a match", n)
	}
	if n := countRows(t, q.DB, `SELECT count(*) FROM match WHERE pool_id = $1 AND status = 'active'`, pool); n != 0 {
		t.Fatalf("active matches = %d, want none", n)
	}
	for _, e := range []store.Entry{first, second} {
		if got := readStatus(t, q.DB, e.EntryID); got != store.StatusQueued {
			t.Fatalf("entry %s = %q, want it back in the queue", e.EntryID, got)
		}
	}
	if posted, released := alloc.snapshot(); len(posted) != 0 || len(released) != 0 {
		t.Fatalf("allocator saw %d reservations and %d releases from an unreachable server", len(posted), len(released))
	}
}

// expiringPlacement reserves for real, then gives the claim up behind the worker's back: the
// entries look exactly as they do when a claim expires and another formation takes them, so the
// match write fails with ErrClaimLost.
type expiringPlacement struct {
	Placer
	DB *store.DB
}

func (p expiringPlacement) Reserve(ctx context.Context, req ReserveRequest) (store.Placement, error) {
	placement, err := p.Placer.Reserve(ctx, req)
	if err != nil {
		return store.Placement{}, err
	}
	if _, err := p.DB.Pool.Exec(ctx, `
		UPDATE queue_entry SET status = 'queued', claim_match_id = NULL, claim_expires_at = NULL
		WHERE claim_match_id = $1::uuid`, req.MatchID); err != nil {
		return store.Placement{}, err
	}
	return placement, nil
}

// A reservation whose match was not written is handed back over HTTP: the server goes to the pool
// now rather than when the reservation expires, and no match row is left behind.
func TestAttemptReleasesTheReservationWhenTheClaimIsLost(t *testing.T) {
	q, _, ctx := newFormationQueue(t)
	pool := "pool-" + uuid.New().String()
	lane := store.Lane{PoolID: pool, SettingsKey: "mode=standard"}

	allocated := uuid.New().String()
	alloc, srv := newFakeAllocator(t, allocated)

	enqueueParty(t, q, ctx, pool, 2)
	enqueueParty(t, q, ctx, pool, 2)

	worker := placedWorker(t, q.DB, srv.URL, time.Second, pool)
	worker.Placement = expiringPlacement{Placer: worker.Placement.(Placer), DB: q.DB}

	at := worker.Attempt(ctx, lane)
	if at.Outcome != OutcomeClaimLost {
		t.Fatalf("outcome = %s (%s), want claim_lost", at.Outcome, at.Reason)
	}

	posted, released := alloc.snapshot()
	if len(posted) != 1 {
		t.Fatalf("reservations = %d, want 1", len(posted))
	}
	if len(released) != 1 || released[0] != allocated {
		t.Fatalf("released = %v, want [%s] — the hold must not outlive its match", released, allocated)
	}
	if n := countRows(t, q.DB, `SELECT count(*) FROM match WHERE pool_id = $1`, pool); n != 0 {
		t.Fatalf("matches = %d, want none: the write was rolled back", n)
	}
}

// A pool with no room is not a formation failure to hide: no match, no hold, and the parties back
// in the queue for the lane's next attempt — which is what a no_capacity retry is for.
func TestAttemptLeavesNoMatchWhenTheAllocatorHasNoCapacity(t *testing.T) {
	q, _, ctx := newFormationQueue(t)
	pool := "pool-" + uuid.New().String()
	lane := store.Lane{PoolID: pool, SettingsKey: "mode=standard"}

	allocated := uuid.New().String()
	alloc, srv := newFakeAllocator(t, allocated)
	alloc.reserveStatus = http.StatusServiceUnavailable
	alloc.reserveBody = `{"error":{"code":"no_capacity","message":"no free game server of that transport has enough capacity"}}`

	first := enqueueParty(t, q, ctx, pool, 2)
	second := enqueueParty(t, q, ctx, pool, 2)

	at := placedWorker(t, q.DB, srv.URL, time.Second, pool).Attempt(ctx, lane)
	if at.Outcome != OutcomePlacementFailed {
		t.Fatalf("outcome = %s (%s), want placement_failed", at.Outcome, at.Reason)
	}
	if !strings.Contains(at.Reason, "no server with capacity") {
		t.Fatalf("reason = %q, want the Allocator's no_capacity", at.Reason)
	}
	if n := countRows(t, q.DB, `SELECT count(*) FROM match WHERE pool_id = $1`, pool); n != 0 {
		t.Fatalf("matches = %d, want none", n)
	}
	for _, e := range []store.Entry{first, second} {
		if got := readStatus(t, q.DB, e.EntryID); got != store.StatusQueued {
			t.Fatalf("entry %s = %q, want queued", e.EntryID, got)
		}
	}
	posted, released := alloc.snapshot()
	if len(posted) != 2 {
		t.Fatalf("reservations = %d, want the attempt and its one retry", len(posted))
	}
	if len(released) != 0 {
		t.Fatalf("released = %v, want nothing: a refusal reserved nothing", released)
	}
}
