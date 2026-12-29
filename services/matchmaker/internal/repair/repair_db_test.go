package repair

// The repair pass against Postgres and an Allocator spoken to over HTTP. The unit tests above prove
// each decision; these prove the decisions converge the rows: a formation that died after its
// reservation leaves no server held once the sweep and one pass have run, and an active match
// whose server went away is ended, with its parties free to queue again.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/metrics"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/internal/testdb"
)

// fakeAllocatorServer is the Allocator's three match routes in memory: reserve, read and release.
type fakeAllocatorServer struct {
	mu    sync.Mutex
	held  map[string]*heldRow // by match id
	byID  map[string]*heldRow // by allocation id
	calls []string
}

type heldRow struct {
	allocationID string
	matchID      string
	status       string
	endReason    string
}

func newFakeAllocatorServer(t *testing.T) (*fakeAllocatorServer, *httptest.Server) {
	t.Helper()
	f := &fakeAllocatorServer{held: map[string]*heldRow{}, byID: map[string]*heldRow{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeAllocatorServer) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/internal/matches":
		var body struct {
			MatchID string `json:"match_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		row := &heldRow{allocationID: uuid.New().String(), matchID: body.MatchID, status: "reserved"}
		f.held[body.MatchID], f.byID[row.allocationID] = row, row
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"allocation_id":"`+row.allocationID+`","match_id":"`+body.MatchID+`","server_id":"gs-01",`+
			`"status":"reserved","player_count":2,"descriptor":{"transport":"otomo-udp","region":"eu-1"},"expires_at":"2030-01-01T00:00:00Z"}`)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/internal/matches/"):
		row, ok := f.held[strings.TrimPrefix(r.URL.Path, "/internal/matches/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"no such match"}}`)
			return
		}
		reason := "null"
		if row.endReason != "" {
			reason = `"` + row.endReason + `"`
		}
		_, _ = io.WriteString(w, `{"allocation_id":"`+row.allocationID+`","match_id":"`+row.matchID+`","status":"`+row.status+`","end_reason":`+reason+`}`)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/internal/allocations/"):
		if row, ok := f.byID[strings.TrimPrefix(r.URL.Path, "/internal/allocations/")]; ok && row.status == "reserved" {
			row.status, row.endReason = "ended", "released"
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// live counts the allocations still holding a server.
func (f *fakeAllocatorServer) live() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, row := range f.held {
		if row.status == "reserved" || row.status == "active" {
			n++
		}
	}
	return n
}

// ownRows is the store as one test's pass sees it: the reservation checks and active matches of
// that test's match only. The database is shared with every other package's tests, which leave
// checks and matches of their own, and the pass takes them a batch at a time, oldest first: a
// test's own row could fall outside the batch, and another test's rows are not this one's to
// settle.
type ownRows struct {
	*store.DB
	matchID string
}

func (o ownRows) DueReservationChecks(ctx context.Context, limit int) ([]store.ReservationCheck, error) {
	all, err := o.DB.DueReservationChecks(ctx, 100000)
	var mine []store.ReservationCheck
	for _, c := range all {
		if c.MatchID == o.matchID {
			mine = append(mine, c)
		}
	}
	return mine, err
}

func (o ownRows) ActiveMatchesToCheck(ctx context.Context, minAge time.Duration, limit int) ([]store.ActiveMatch, error) {
	all, err := o.DB.ActiveMatchesToCheck(ctx, minAge, 100000)
	var mine []store.ActiveMatch
	for _, m := range all {
		if m.MatchID == o.matchID {
			mine = append(mine, m)
		}
	}
	return mine, err
}

// enqueue queues one party of size in pool and returns its entry.
func enqueue(t *testing.T, db *store.DB, ctx context.Context, pool string, size int) store.Entry {
	t.Helper()
	time.Sleep(2 * time.Millisecond)
	e, _, err := db.Enqueue(ctx, store.EnqueueRequest{
		PartyID: uuid.New().String(), PoolID: pool, Settings: map[string]string{"mode": "duo"}, PartySize: size,
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return e
}

// A formation that reserved a server and died before writing its match: the claim expires, the
// sweep returns its parties and records the match, and one repair pass asks the Allocator and
// releases the reservation. Nothing is left holding a server, the parties are queued again, and
// the check is gone (03-matchmaker §9: "the crash test leaves no orphan").
func TestADeadFormationsReservationIsReleased(t *testing.T) {
	db, ctx := testdb.Open(t)
	fake, srv := newFakeAllocatorServer(t)
	client := allocation.New(srv.URL, "key", time.Second)
	pool := "pool-" + uuid.New().String()
	lane := store.Lane{PoolID: pool, SettingsKey: "mode=duo"}
	a, b := enqueue(t, db, ctx, pool, 1), enqueue(t, db, ctx, pool, 1)

	// The formation: claim, reserve, then die before FormMatch and before releasing anything.
	matchID := uuid.New().String()
	if _, err := db.ClaimForMatch(ctx, lane, store.Policy{MatchSize: 2, PartyMaxSize: 2}, matchID, 30*time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := client.Reserve(ctx, allocation.Request{MatchID: matchID, PlayerCount: 2}); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if fake.live() != 1 {
		t.Fatalf("live allocations after the reservation = %d, want 1", fake.live())
	}

	// The process is gone; its claim runs out and the next sweep finds it.
	if _, err := db.Pool.Exec(ctx, `UPDATE queue_entry SET claim_expires_at = now() - interval '1 second'
		WHERE claim_match_id = $1::uuid`, matchID); err != nil {
		t.Fatal(err)
	}
	if n, err := db.ReleaseExpiredClaims(ctx); err != nil || n < 2 {
		t.Fatalf("sweep = %d, %v; want both parties back", n, err)
	}

	m := metrics.New()
	w := &Worker{Store: ownRows{db, matchID}, Allocator: client, Metrics: m, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	w.Once(ctx)

	if fake.live() != 0 {
		t.Fatalf("live allocations after one repair pass = %d, want 0: the dead formation's server is still held", fake.live())
	}
	var checks int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM reservation_check WHERE match_id = $1::uuid`, matchID).Scan(&checks); err != nil {
		t.Fatal(err)
	}
	if checks != 0 {
		t.Fatalf("checks left for the match = %d, want 0", checks)
	}
	for _, e := range []store.Entry{a, b} {
		var status string
		if err := db.Pool.QueryRow(ctx, `SELECT status FROM queue_entry WHERE entry_id = $1::uuid`, e.EntryID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != store.StatusQueued {
			t.Fatalf("entry %s is %s, want queued for the next formation", e.EntryID, status)
		}
	}
	if got := repairs(t, m, metrics.RepairReservation, metrics.RepairReleased); got != 1 {
		t.Fatalf("repairs{reservation,released} = %v, want 1", got)
	}

	// A second pass has nothing left to do and asks nobody.
	before := len(fake.calls)
	w.Once(ctx)
	for _, call := range fake.calls[before:] {
		if strings.Contains(call, matchID) {
			t.Fatalf("a second pass asked about the settled match again: %s", call)
		}
	}
}

// An active match whose server went away and whose end callback never arrived: once it has run
// for MinAge the pass asks, ends it with the Allocator's reason, ends its entries, and tells its
// party. A party whose match ended may queue again.
func TestAnActiveMatchWhoseServerWentAwayIsEnded(t *testing.T) {
	db, ctx := testdb.Open(t)
	fake, srv := newFakeAllocatorServer(t)
	client := allocation.New(srv.URL, "key", time.Second)
	pool := "pool-" + uuid.New().String()
	lane := store.Lane{PoolID: pool, SettingsKey: "mode=duo"}
	entry := enqueue(t, db, ctx, pool, 1)

	matchID := uuid.New().String()
	claim, err := db.ClaimForMatch(ctx, lane, store.Policy{MatchSize: 1, PartyMaxSize: 1}, matchID, 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	res, err := client.Reserve(ctx, allocation.Request{MatchID: matchID, PlayerCount: 1})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := db.FormMatch(ctx, store.Formation{
		MatchID: matchID, Lane: claim.Lane,
		Groups: []store.MatchGroup{{PartyID: entry.PartyID, EntryID: entry.EntryID, PartySize: 1, PlayerIDs: []string{uuid.New().String()}}},
		Placement: store.Placement{AllocationID: res.AllocationID, Transport: "otomo-udp", Region: "eu-1",
			Descriptor: res.DescriptorJSON},
	}); err != nil {
		t.Fatalf("form: %v", err)
	}

	returns := &fakeReturns{}
	w := &Worker{Store: ownRows{db, matchID}, Allocator: client, Returns: returns, MinAge: time.Minute, Metrics: metrics.New(),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	// The server dies; the end is in the Allocator's outbox and never reaches this service.
	fake.mu.Lock()
	fake.held[matchID].status, fake.held[matchID].endReason = "ended", "server_dead"
	fake.mu.Unlock()

	// A match younger than MinAge is not asked about: its callback may still be on its way.
	w.Once(ctx)
	if status := matchStatus(t, db, ctx, matchID); status != "active" {
		t.Fatalf("a match formed a moment ago is %s after a pass, want left active", status)
	}

	if _, err := db.Pool.Exec(ctx, `UPDATE match SET reserved_at = now() - interval '5 minutes' WHERE match_id = $1::uuid`, matchID); err != nil {
		t.Fatal(err)
	}
	w.Once(ctx)

	if status := matchStatus(t, db, ctx, matchID); status != "ended" {
		t.Fatalf("match is %s after the pass, want ended", status)
	}
	var entryStatus, reason string
	if err := db.Pool.QueryRow(ctx, `SELECT status, end_reason FROM queue_entry WHERE entry_id = $1::uuid`, entry.EntryID).
		Scan(&entryStatus, &reason); err != nil {
		t.Fatal(err)
	}
	if entryStatus != "ended" || reason != "server_dead" {
		t.Fatalf("entry = %s/%s, want ended/server_dead", entryStatus, reason)
	}
	if len(returns.told) != 1 || returns.told[0] != [3]string{matchID, entry.PartyID, "server_dead"} {
		t.Fatalf("told %v, want the party once", returns.told)
	}
	if _, _, err := db.Enqueue(ctx, store.EnqueueRequest{
		PartyID: entry.PartyID, PoolID: pool, Settings: map[string]string{"mode": "duo"}, PartySize: 1,
	}); err != nil {
		t.Fatalf("the party cannot queue again after its match ended: %v", err)
	}
}

func matchStatus(t *testing.T, db *store.DB, ctx context.Context, matchID string) string {
	t.Helper()
	var status string
	if err := db.Pool.QueryRow(ctx, `SELECT status FROM match WHERE match_id = $1::uuid`, matchID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}
