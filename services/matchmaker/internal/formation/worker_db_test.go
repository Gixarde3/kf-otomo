package formation

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/valkey-io/valkey-go"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/internal/testdb"
)

// These tests run the whole worker against the real Postgres and Valkey: an enqueue
// publishes the wake, the worker resolves it to its lane, claims, places and writes. They
// skip without MATCHMAKER_TEST_DATABASE_URL and MATCHMAKER_TEST_VALKEY_URL.

func newFormationQueue(t *testing.T) (*store.Queue, valkey.Client, context.Context) {
	t.Helper()
	db, ctx := testdb.Open(t)
	vk, prefix := testdb.Valkey(t)
	return &store.Queue{DB: db, Index: store.NewIndex(vk, prefix)}, vk, ctx
}

func enqueueParty(t *testing.T, q *store.Queue, ctx context.Context, pool string, size int) store.Entry {
	t.Helper()
	e, _, err := q.Enqueue(ctx, store.EnqueueRequest{
		PartyID:   uuid.New().String(),
		PoolID:    pool,
		Settings:  map[string]string{"mode": "standard"},
		PartySize: size,
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return e
}

// waitForPatternSubscriber blocks until the worker's psubscribe is in place. A published
// message is not replayed, so an enqueue that races the subscription would be a lost wake
// and a flaky test — the wake is what these tests are about.
func waitForPatternSubscriber(t *testing.T, vk valkey.Client, ctx context.Context) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		n, err := vk.Do(ctx, vk.B().Arbitrary("PUBSUB").Args("NUMPAT").Build()).AsInt64()
		if err != nil {
			t.Fatalf("PUBSUB NUMPAT: %v", err)
		}
		if n > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the worker never subscribed to a wake pattern")
}

func countRows(t *testing.T, db *store.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// waitFor polls until want rows is reached, and fails the test with what it saw instead.
func waitFor(t *testing.T, db *store.DB, query string, want int, args ...any) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var got int
	for time.Now().Before(deadline) {
		got = countRows(t, db, query, args...)
		if got == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s = %d, want %d", query, got, want)
}

// sizedRoster is a party of a fixed size as Session answers it: random ids, because this test
// does not own a party and formation is not what invents them. SessionRoster reads whatever
// Session says; what is asserted here is that the players read are the rows written.
type sizedRoster struct{ perParty int }

func (r sizedRoster) Players(ctx context.Context, partyID string) ([]string, error) {
	players := make([]string, r.perParty)
	for i := range players {
		players[i] = uuid.New().String()
	}
	return players, nil
}

// The ticket's headline: two waiting parties, one enqueue's wake, one match — written
// reserving, with its groups, and with exactly those entries marked matched.
func TestWorkerFormsAMatchWhenAnEnqueueWakesTheLane(t *testing.T) {
	q, vk, ctx := newFormationQueue(t)
	pool := "pool-" + uuid.New().String()

	w := &Worker{
		Queue:     q.DB,
		Placement: Unplaced{Region: "default"},
		Roster:    sizedRoster{perParty: 2},
		Rules:     poolsOf(4, pool),
		Wakes:     q.Index,
		// Long enough that no interval sweep can be what forms this match: only the wake can.
		Debounce: time.Hour,
		ClaimTTL: 30 * time.Second,
		Metrics:  NewMetrics(),
		Logger:   quietLogger(),
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go w.Run(runCtx)

	waitForPatternSubscriber(t, vk, ctx)
	first := enqueueParty(t, q, ctx, pool, 2)
	if row := readStatus(t, q.DB, first.EntryID); row != store.StatusQueued {
		t.Fatalf("entry before its lane could form = %q, want queued", row)
	}
	second := enqueueParty(t, q, ctx, pool, 2)

	waitFor(t, q.DB, `SELECT count(*) FROM match WHERE pool_id = $1`, 1, pool)

	var (
		matchID     string
		status      string
		playerCount int
		allocation  *string
	)
	if err := q.DB.Pool.QueryRow(ctx, `
		SELECT match_id::text, status, player_count, allocation_id::text FROM match WHERE pool_id = $1`, pool).
		Scan(&matchID, &status, &playerCount, &allocation); err != nil {
		t.Fatal(err)
	}
	if status != store.MatchReserving || playerCount != 4 || allocation != nil {
		t.Fatalf("match = %s/%d allocation=%v, want reserving with 4 players and no allocation", status, playerCount, allocation)
	}
	if n := countRows(t, q.DB, `SELECT count(*) FROM match_group WHERE match_id = $1::uuid`, matchID); n != 2 {
		t.Fatalf("match_group rows = %d, want 2", n)
	}
	// Both parties queued two players, so the rosters name four and four rows are written —
	// exactly the players read, not the slot count padded to eight.
	if n := countRows(t, q.DB, `SELECT count(*) FROM match_player WHERE match_id = $1::uuid`, matchID); n != 4 {
		t.Fatalf("match_player rows = %d, want the 4 players the rosters named", n)
	}
	for _, e := range []store.Entry{first, second} {
		if got := readStatus(t, q.DB, e.EntryID); got != store.StatusMatched {
			t.Fatalf("entry %s = %q, want matched", e.EntryID, got)
		}
		if got := readMatchID(t, q.DB, e.EntryID); got != matchID {
			t.Fatalf("entry %s points at match %q, want %q", e.EntryID, got, matchID)
		}
	}
}

// A lane that cannot fill a match is woken, tried, and left alone: the party is still
// queued and no match exists.
func TestWorkerLeavesALaneShortOfPartiesQueued(t *testing.T) {
	q, vk, ctx := newFormationQueue(t)
	pool := "pool-" + uuid.New().String()

	w := &Worker{
		Queue:     q.DB,
		Placement: Unplaced{Region: "default"},
		Roster:    sizedRoster{perParty: 2},
		Rules:     poolsOf(4, pool),
		Wakes:     q.Index,
		Debounce:  time.Hour,
		ClaimTTL:  30 * time.Second,
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go w.Run(runCtx)

	waitForPatternSubscriber(t, vk, ctx)
	e := enqueueParty(t, q, ctx, pool, 2)
	time.Sleep(500 * time.Millisecond)

	if n := countRows(t, q.DB, `SELECT count(*) FROM match WHERE pool_id = $1`, pool); n != 0 {
		t.Fatalf("matches in a lane with one of two parties = %d, want 0", n)
	}
	if got := readStatus(t, q.DB, e.EntryID); got != store.StatusQueued {
		t.Fatalf("entry = %q, want queued", got)
	}
}

// Two workers on one queue do not double-book: the claims serialise them, so each match
// takes a fresh pair and no party lands in two.
func TestTwoWorkersFormEachMatchOnce(t *testing.T) {
	q, vk, ctx := newFormationQueue(t)
	pool := "pool-" + uuid.New().String()

	newWorker := func() *Worker {
		return &Worker{
			Queue:     q.DB,
			Placement: Unplaced{Region: "default"},
			Roster:    sizedRoster{perParty: 2},
			Rules:     poolsOf(4, pool),
			Wakes:     q.Index,
			Debounce:  time.Hour,
			ClaimTTL:  30 * time.Second,
			Metrics:   NewMetrics(),
			Logger:    quietLogger(),
		}
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	for range 2 {
		go newWorker().Run(runCtx)
	}

	waitForPatternSubscriber(t, vk, ctx)
	// Four parties of two under a 4v4, two-party policy is exactly two matches.
	var entries []store.Entry
	for range 4 {
		entries = append(entries, enqueueParty(t, q, ctx, pool, 2))
		time.Sleep(2 * time.Millisecond)
	}

	waitFor(t, q.DB, `SELECT count(*) FROM queue_entry WHERE pool_id = $1 AND status = 'matched'`, 4, pool)
	time.Sleep(200 * time.Millisecond) // nothing further may form

	if n := countRows(t, q.DB, `SELECT count(*) FROM match WHERE pool_id = $1`, pool); n != 2 {
		t.Fatalf("matches = %d, want 2", n)
	}
	if n := countRows(t, q.DB, `SELECT count(*) FROM match_group g JOIN match m ON m.match_id = g.match_id
		WHERE m.pool_id = $1`, pool); n != 4 {
		t.Fatalf("match_group rows = %d, want 4 (two parties in each of two matches)", n)
	}
	// A party counted into two matches would show up here, as an entry claimed by one match
	// and referenced by another's group.
	if n := countRows(t, q.DB, `
		SELECT count(*) FROM match_group g
		JOIN queue_entry e ON e.entry_id = g.queue_entry_id
		WHERE e.match_id IS DISTINCT FROM g.match_id`); n != 0 {
		t.Fatalf("%d match groups point at an entry their match does not hold", n)
	}
	for _, e := range entries {
		if got := readStatus(t, q.DB, e.EntryID); got != store.StatusMatched {
			t.Fatalf("entry %s = %q, want matched", e.EntryID, got)
		}
	}
}

func readStatus(t *testing.T, db *store.DB, entryID string) string {
	t.Helper()
	var status string
	if err := db.Pool.QueryRow(context.Background(),
		`SELECT status FROM queue_entry WHERE entry_id = $1::uuid`, entryID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func readMatchID(t *testing.T, db *store.DB, entryID string) string {
	t.Helper()
	var id *string
	if err := db.Pool.QueryRow(context.Background(),
		`SELECT match_id::text FROM queue_entry WHERE entry_id = $1::uuid`, entryID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id == nil {
		return ""
	}
	return *id
}
