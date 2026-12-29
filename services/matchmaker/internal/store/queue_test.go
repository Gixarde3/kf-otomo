package store_test

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/valkey-io/valkey-go"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/internal/testdb"
)

func newID() string { return uuid.New().String() }

// party returns an enqueue request for a fresh party of size n in pool, on the lane
// mode=standard.
func party(pool string, n int) store.EnqueueRequest {
	return store.EnqueueRequest{PartyID: newID(), PoolID: pool, Settings: map[string]string{"mode": "standard"}, PartySize: n}
}

func newQueue(t *testing.T) (*store.Queue, string, context.Context) {
	t.Helper()
	db, ctx := testdb.Open(t)
	vk, prefix := testdb.Valkey(t)
	return &store.Queue{DB: db, Index: store.NewIndex(vk, prefix)}, prefix, ctx
}

func liveRows(t *testing.T, db *store.DB, partyID string) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM queue_entry
		WHERE party_id = $1 AND status IN ('queued','claimed','matched')`, partyID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEnqueueTwiceReturnsSameTicket(t *testing.T) {
	q, _, ctx := newQueue(t)
	req := party("pool-"+newID(), 2)

	first, created, err := q.Enqueue(ctx, req)
	if err != nil || !created {
		t.Fatalf("first enqueue: created=%v err=%v", created, err)
	}
	if !regexp.MustCompile(`^q_[0-9a-f]{16}$`).MatchString(first.TicketID) || first.Status != store.StatusQueued {
		t.Fatalf("first entry = %+v", first)
	}
	// The retry carries another pool and size: it still gets the first ticket and changes
	// nothing (R2, R3).
	retry := req
	retry.PoolID, retry.PartySize = "other-"+newID(), 4
	second, created, err := q.Enqueue(ctx, retry)
	if err != nil || created {
		t.Fatalf("second enqueue: created=%v err=%v", created, err)
	}
	if !reflect.DeepEqual(second, first) {
		t.Fatalf("second enqueue = %+v, want the first entry %+v", second, first)
	}
	if n := liveRows(t, q.DB, req.PartyID); n != 1 {
		t.Fatalf("live entries for the party = %d, want 1", n)
	}
}

func TestConcurrentEnqueueOfOnePartyReturnsOneTicket(t *testing.T) {
	q, _, ctx := newQueue(t)
	req := party("pool-"+newID(), 3)

	const callers = 16
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		tickets = map[string]int{}
		created int
		failed  []error
	)
	start := make(chan struct{})
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			e, c, err := q.Enqueue(ctx, req)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed = append(failed, err)
				return
			}
			tickets[e.TicketID]++
			if c {
				created++
			}
		}()
	}
	close(start)
	wg.Wait()

	if len(failed) > 0 {
		t.Fatalf("%d enqueues failed, first: %v", len(failed), failed[0])
	}
	if len(tickets) != 1 || created != 1 {
		t.Fatalf("tickets = %v, created = %d; want one ticket created once", tickets, created)
	}
	if n := liveRows(t, q.DB, req.PartyID); n != 1 {
		t.Fatalf("live entries for the party = %d, want 1", n)
	}
}

// R2 is the partial unique index, not the handler: a second live row for one party is
// refused by Postgres even when written straight to the table.
func TestSecondLiveEntryForAPartyIsRefusedByTheIndex(t *testing.T) {
	q, _, ctx := newQueue(t)
	req := party("pool-"+newID(), 1)
	if _, _, err := q.Enqueue(ctx, req); err != nil {
		t.Fatal(err)
	}
	_, err := q.DB.Pool.Exec(ctx, `INSERT INTO queue_entry (entry_id, ticket_id, party_id, pool_id, settings_key, party_size, status)
		VALUES ($1, $2, $3, 'p', 'mode=standard', 1, 'queued')`, newID(), "q_"+newID()[:16], req.PartyID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "queue_entry_live_party" {
		t.Fatalf("direct insert of a second live entry: err = %v, want a queue_entry_live_party violation", err)
	}
}

// A finished entry does not hold the party: once cancelled, the party queues again with a
// new entry and a new ticket, and the old row stays as history.
func TestEnqueueAfterCancelCreatesANewEntry(t *testing.T) {
	q, _, ctx := newQueue(t)
	req := party("pool-"+newID(), 2)
	first, _, err := q.Enqueue(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.DB.Pool.Exec(ctx, `UPDATE queue_entry SET status = 'cancelled', ended_at = now(), end_reason = 'cancelled'
		WHERE entry_id = $1 AND status = 'queued'`, first.EntryID); err != nil {
		t.Fatal(err)
	}
	second, created, err := q.Enqueue(ctx, req)
	if err != nil || !created || second.TicketID == first.TicketID {
		t.Fatalf("re-queue after cancel: created=%v ticket %s (first %s) err=%v", created, second.TicketID, first.TicketID, err)
	}
}

func TestEnqueueOfAMatchedPartyIsAlreadyMatched(t *testing.T) {
	q, _, ctx := newQueue(t)
	req := party("pool-"+newID(), 2)
	first, _, err := q.Enqueue(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.DB.Pool.Exec(ctx, `UPDATE queue_entry SET status = 'matched', match_id = $2 WHERE entry_id = $1`,
		first.EntryID, newID()); err != nil {
		t.Fatal(err)
	}
	if _, created, err := q.Enqueue(ctx, req); !errors.Is(err, store.ErrAlreadyMatched) || created {
		t.Fatalf("enqueue of a matched party: created=%v err=%v, want ErrAlreadyMatched", created, err)
	}
}

func TestEnqueueRefusesAnInvalidRequest(t *testing.T) {
	q, _, ctx := newQueue(t)
	for name, mutate := range map[string]func(*store.EnqueueRequest){
		"empty pool":         func(r *store.EnqueueRequest) { r.PoolID = "" },
		"pool over 64 bytes": func(r *store.EnqueueRequest) { r.PoolID = string(make([]byte, 65)) },
		"party of zero":      func(r *store.EnqueueRequest) { r.PartySize = 0 },
		"party of 65":        func(r *store.EnqueueRequest) { r.PartySize = 65 },
		"ampersand in value": func(r *store.EnqueueRequest) { r.Settings = map[string]string{"mode": "a&b"} },
		"equals in key":      func(r *store.EnqueueRequest) { r.Settings = map[string]string{"a=b": "c"} },
		"empty value":        func(r *store.EnqueueRequest) { r.Settings = map[string]string{"mode": ""} },
	} {
		t.Run(name, func(t *testing.T) {
			req := party("pool-"+newID(), 2)
			mutate(&req)
			if _, _, err := q.Enqueue(ctx, req); !errors.Is(err, store.ErrInvalidEntry) {
				t.Fatalf("err = %v, want ErrInvalidEntry", err)
			}
			if n := liveRows(t, q.DB, req.PartyID); n != 0 {
				t.Fatalf("a refused request wrote %d rows", n)
			}
		})
	}
}

func TestSettingsKeyIsSortedPairsJoinedByAmpersand(t *testing.T) {
	a, err := store.SettingsKey(map[string]string{"region": "region_1", "mode": "practice"})
	if err != nil {
		t.Fatal(err)
	}
	if a != "mode=practice&region=region_1" {
		t.Fatalf("settings_key = %q", a)
	}
	if empty, err := store.SettingsKey(nil); err != nil || empty != "" {
		t.Fatalf("no settings: %q, %v", empty, err)
	}
}

func lanes(t *testing.T, idx *store.Index, ls ...store.Lane) map[store.Lane][]string {
	t.Helper()
	out := map[store.Lane][]string{}
	for _, l := range ls {
		ids, err := idx.Order(context.Background(), l)
		if err != nil {
			t.Fatal(err)
		}
		out[l] = ids
	}
	return out
}

func lanesEqual(a, b map[store.Lane][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !slices.Equal(v, b[k]) {
			return false
		}
	}
	return true
}

func TestRestartRebuildsIndexFromPostgres(t *testing.T) {
	q, prefix, ctx := newQueue(t)
	pool := "pool-" + newID()
	standard := store.Lane{PoolID: pool, SettingsKey: "mode=standard"}
	practice := store.Lane{PoolID: pool, SettingsKey: "mode=practice"}
	var ids []string
	for i := range 9 {
		req := party(pool, 1+i%4)
		if i%3 == 0 {
			req.Settings = map[string]string{"mode": "practice"}
		}
		e, _, err := q.Enqueue(ctx, req)
		if err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
		ids = append(ids, e.EntryID)
		time.Sleep(2 * time.Millisecond) // distinct millisecond scores, so the order is FIFO
	}
	before := lanes(t, q.Index, standard, practice)
	if len(before[standard]) != 6 || len(before[practice]) != 3 {
		t.Fatalf("index before the restart = %v", before)
	}
	for _, l := range []store.Lane{standard, practice} {
		var want []string
		for _, id := range ids {
			if slices.Contains(before[l], id) {
				want = append(want, id)
			}
		}
		if !slices.Equal(before[l], want) {
			t.Fatalf("lane %v is not in enqueue order: %v, want %v", l, before[l], want)
		}
	}

	// Valkey restarts with nothing: every key the index wrote is gone.
	vk, _ := testdb.Valkey(t)
	testdb.DeleteKeys(t, vk, prefix)
	if empty := lanes(t, q.Index, standard, practice); len(empty[standard])+len(empty[practice]) != 0 {
		t.Fatalf("index still holds %v after the flush", empty)
	}

	// The matchmaker restarts: a new index on the same prefix, rebuilt before ready.
	restarted := &store.Queue{DB: q.DB, Index: store.NewIndex(vk, prefix)}
	if _, err := restarted.RebuildIndex(ctx); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if after := lanes(t, restarted.Index, standard, practice); !lanesEqual(after, before) {
		t.Fatalf("index after the restart = %v, want %v", after, before)
	}
}

func TestRebuildIndexesOnlyQueuedEntriesAndDropsEmptyLanes(t *testing.T) {
	q, prefix, ctx := newQueue(t)
	pool := "pool-" + newID()
	lane := store.Lane{PoolID: pool, SettingsKey: "mode=standard"}
	kept, _, err := q.Enqueue(ctx, party(pool, 1))
	if err != nil {
		t.Fatal(err)
	}
	claimed, _, err := q.Enqueue(ctx, party(pool, 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.DB.Pool.Exec(ctx, `UPDATE queue_entry SET status = 'claimed', claim_match_id = $2,
		claim_expires_at = now() + interval '30 seconds' WHERE entry_id = $1`, claimed.EntryID, newID()); err != nil {
		t.Fatal(err)
	}
	vk, _ := testdb.Valkey(t)
	ghost := store.Lane{PoolID: "ghost-" + newID(), SettingsKey: ""}
	if err := vk.Do(ctx, vk.B().Zadd().Key(q.Index.QueueKey(ghost)).ScoreMember().ScoreMember(1, newID()).Build()).Error(); err != nil {
		t.Fatal(err)
	}

	restarted := &store.Queue{DB: q.DB, Index: store.NewIndex(vk, prefix)}
	if _, err := restarted.RebuildIndex(ctx); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	got := lanes(t, restarted.Index, lane, ghost)
	if !slices.Equal(got[lane], []string{kept.EntryID}) {
		t.Fatalf("lane after rebuild = %v, want only the queued entry %s", got[lane], kept.EntryID)
	}
	if len(got[ghost]) != 0 {
		t.Fatalf("a lane with no queued entry is still indexed: %v", got[ghost])
	}
}

func TestRetriedEnqueueRepairsAMissingIndexEntry(t *testing.T) {
	q, _, ctx := newQueue(t)
	req := party("pool-"+newID(), 2)
	e, _, err := q.Enqueue(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	vk, _ := testdb.Valkey(t)
	if err := vk.Do(ctx, vk.B().Zrem().Key(q.Index.QueueKey(e.Lane())).Member(e.EntryID).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if _, created, err := q.Enqueue(ctx, req); err != nil || created {
		t.Fatalf("retry: created=%v err=%v", created, err)
	}
	if ids := lanes(t, q.Index, e.Lane())[e.Lane()]; !slices.Equal(ids, []string{e.EntryID}) {
		t.Fatalf("index = %v, want the entry back", ids)
	}
}

func TestEnqueuePokesTheLaneWakeChannel(t *testing.T) {
	q, _, ctx := newQueue(t)
	req := party("pool-"+newID(), 1)
	lane := store.Lane{PoolID: req.PoolID, SettingsKey: "mode=standard"}

	sub, _ := testdb.Valkey(t)
	got := make(chan string, 16)
	subCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	go func() {
		_ = sub.Receive(subCtx, sub.B().Subscribe().Channel(q.Index.WakeChannel(lane)).Build(), func(m valkey.PubSubMessage) {
			got <- m.Message
		})
	}()
	// Receive has no "subscribed" callback, so the enqueue is repeated (it is idempotent and
	// pokes every time) until the subscription is registered and a message arrives.
	deadline := time.After(4 * time.Second)
	for {
		e, _, err := q.Enqueue(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case msg := <-got:
			if msg != e.EntryID {
				t.Fatalf("wake message = %q, want the entry id %s", msg, e.EntryID)
			}
			return
		case <-time.After(100 * time.Millisecond):
		case <-deadline:
			t.Fatal("no wakeup on the lane channel")
		}
	}
}

// The schema goes up, all the way down and up again. It does so in a database of its own: taking
// the shared test database down to version 0 drops the tables under the other packages' tests,
// which run in parallel with this one.
func TestMigrationsGoUpAndDownCleanly(t *testing.T) {
	url := testdb.Scratch(t)
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	func() {
		g := testdb.Goose()
		for _, step := range []struct {
			name string
			run  func() error
		}{
			{"up", func() error { return g.Up(db, ".") }},
			{"down to 0", func() error { return g.DownTo(db, ".", 0) }},
			{"up again", func() error { return g.Up(db, ".") }},
		} {
			if err := step.run(); err != nil {
				t.Fatalf("%s: %v", step.name, err)
			}
		}
		var tables int
		if err := db.QueryRow(`SELECT count(*) FROM pg_tables WHERE schemaname = 'public'
			AND tablename IN ('queue_entry','match','match_group','match_player',
			                  'match_record','match_record_player','reservation_check')`).Scan(&tables); err != nil {
			t.Fatal(err)
		}
		if tables != 7 {
			t.Fatalf("tables after up = %d, want 7", tables)
		}
	}()
}
