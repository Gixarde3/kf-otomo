package store_test

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// laneOf names the lane party() enqueues into: settings mode=standard.
func laneOf(pool string) store.Lane {
	return store.Lane{PoolID: pool, SettingsKey: "mode=standard"}
}

// sizeOf is a pool of match_size n that takes any party up to n and never expands.
func sizeOf(n int) store.Policy {
	return store.Policy{MatchSize: n, PartyMaxSize: n}
}

// enqueueParties queues one party per size and returns the entries in enqueue order,
// which is the order formation must take them in.
func enqueueParties(t *testing.T, q *store.Queue, ctx context.Context, sizes ...int) (string, []store.Entry) {
	t.Helper()
	pool := "pool-" + newID()
	entries := make([]store.Entry, 0, len(sizes))
	for i, size := range sizes {
		if i > 0 {
			// Distinct millisecond scores: the FIFO order is (enqueued_at, entry_id) and the
			// timer behind now() is coarse enough that two fast enqueues can tie.
			time.Sleep(2 * time.Millisecond)
		}
		e, _, err := q.Enqueue(ctx, store.EnqueueRequest{
			PartyID:   newID(),
			PoolID:    pool,
			Settings:  map[string]string{"mode": "standard"},
			PartySize: size,
		})
		if err != nil {
			t.Fatalf("enqueue party %d: %v", i, err)
		}
		entries = append(entries, e)
	}
	return pool, entries
}

// groupsOf builds the match groups a formation would write for entries, naming players
// the way a roster source would.
func groupsOf(entries []store.Entry, playersPerParty int) []store.MatchGroup {
	groups := make([]store.MatchGroup, 0, len(entries))
	for _, e := range entries {
		players := make([]string, playersPerParty)
		for i := range players {
			players[i] = newID()
		}
		groups = append(groups, store.MatchGroup{
			PartyID:   e.PartyID,
			EntryID:   e.EntryID,
			PartySize: e.PartySize,
			PlayerIDs: players,
		})
	}
	return groups
}

type entryRow struct {
	status    string
	matchID   *string
	claimID   *string
	expiresAt *time.Time
}

func readEntry(t *testing.T, db *store.DB, entryID string) entryRow {
	t.Helper()
	var r entryRow
	if err := db.Pool.QueryRow(context.Background(), `
		SELECT status, match_id::text, claim_match_id::text, claim_expires_at
		FROM queue_entry WHERE entry_id = $1::uuid`, entryID).
		Scan(&r.status, &r.matchID, &r.claimID, &r.expiresAt); err != nil {
		t.Fatalf("read entry %s: %v", entryID, err)
	}
	return r
}

func countMatches(t *testing.T, db *store.DB, pool string) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM match WHERE pool_id = $1`, pool).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func countOf(t *testing.T, db *store.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The whole of the ticket in one test: the oldest parties are taken, the match row, the
// groups, the players and the entries' new state are one fact, and the party left over is
// untouched.
func TestFormationFormsTheOldestPartiesAndMarksThoseEntries(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 2, 2, 2)
	lane := laneOf(pool)
	policy := sizeOf(4)

	matchID := newID()
	claim, err := q.DB.ClaimForMatch(ctx, lane, policy, matchID, 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(claim.Entries) != 2 {
		t.Fatalf("claimed %d parties, want 2", len(claim.Entries))
	}
	for i, want := range entries[:2] {
		if claim.Entries[i].EntryID != want.EntryID {
			t.Fatalf("claim[%d] = %s, want the oldest %s", i, claim.Entries[i].EntryID, want.EntryID)
		}
	}
	// While the claim holds them the entries are not candidates for another formation: one
	// party of two is left in the lane, which cannot fill a match of four.
	if _, err := q.DB.ClaimForMatch(ctx, lane, policy, newID(), 30*time.Second); !errors.Is(err, store.ErrNotEnoughEntries) {
		t.Fatalf("second claim while the first holds two entries: err = %v, want ErrNotEnoughEntries", err)
	}

	groups := groupsOf(claim.Entries, 2)
	if err := q.DB.FormMatch(ctx, store.Formation{
		MatchID:   matchID,
		Lane:      lane,
		Groups:    groups,
		Placement: store.Placement{Transport: "otomo-udp", Region: "default"},
	}); err != nil {
		t.Fatalf("form match: %v", err)
	}

	var (
		status      string
		playerCount int
		allocation  *string
		transport   string
		region      string
	)
	if err := q.DB.Pool.QueryRow(ctx, `
		SELECT status, player_count, allocation_id::text, transport, region FROM match WHERE match_id = $1::uuid`,
		matchID).Scan(&status, &playerCount, &allocation, &transport, &region); err != nil {
		t.Fatalf("read the formed match: %v", err)
	}
	if status != store.MatchReserving || playerCount != 4 || allocation != nil || transport != "otomo-udp" || region != "default" {
		t.Fatalf("match = %s/%d allocation=%v transport=%s region=%s", status, playerCount, allocation, transport, region)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM match_group WHERE match_id = $1::uuid`, matchID); n != 2 {
		t.Fatalf("match_group rows = %d, want 2", n)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM match_player WHERE match_id = $1::uuid`, matchID); n != 4 {
		t.Fatalf("match_player rows = %d, want 4 (two players in each of two parties)", n)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM match_player WHERE match_id = $1::uuid AND party_id::text = ANY($2::text[])`,
		matchID, []string{claim.Entries[0].PartyID}); n != 2 {
		t.Fatalf("players of the first party = %d, want 2", n)
	}

	for _, e := range entries[:2] {
		row := readEntry(t, q.DB, e.EntryID)
		if row.status != store.StatusMatched || row.matchID == nil || *row.matchID != matchID || row.claimID != nil || row.expiresAt != nil {
			t.Fatalf("consumed entry %s = %+v, want matched for %s with no claim left", e.EntryID, row, matchID)
		}
	}
	if row := readEntry(t, q.DB, entries[2].EntryID); row.status != store.StatusQueued || row.matchID != nil {
		t.Fatalf("the party that did not fit = %+v, want it still queued", row)
	}
}

// A lane that cannot fill a match is left exactly as it was: nothing claimed, nothing
// written, every entry queued for the next attempt.
func TestFormationWithFewerPartiesThanThePolicyFormsNothing(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 2)
	lane := laneOf(pool)
	policy := sizeOf(4)
	matchID := newID()

	_, err := q.DB.ClaimForMatch(ctx, lane, policy, matchID, 30*time.Second)
	if !errors.Is(err, store.ErrNotEnoughEntries) {
		t.Fatalf("claim of a lane with one party: err = %v, want ErrNotEnoughEntries", err)
	}
	if row := readEntry(t, q.DB, entries[0].EntryID); row.status != store.StatusQueued || row.claimID != nil || row.expiresAt != nil {
		t.Fatalf("entry after a short lane = %+v, want it queued and unclaimed", row)
	}
	if n := countMatches(t, q.DB, pool); n != 0 {
		t.Fatalf("matches in a lane that could not fill one = %d, want 0", n)
	}
}

// An entry another formation has claimed is invisible to this one, even when the lane
// would otherwise be able to form a match.
func TestAClaimedEntryIsNotOfferedToASecondFormation(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 2, 2, 2)
	lane := laneOf(pool)
	policy := sizeOf(4)

	first := newID()
	claim, err := q.DB.ClaimForMatch(ctx, lane, policy, first, 30*time.Second)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if len(claim.Entries) != 2 {
		t.Fatalf("first claim took %d parties, want 2", len(claim.Entries))
	}
	for _, e := range claim.Entries {
		row := readEntry(t, q.DB, e.EntryID)
		if row.status != store.StatusClaimed || row.claimID == nil || *row.claimID != first {
			t.Fatalf("entry %s after the first claim = %+v", e.EntryID, row)
		}
		if row.expiresAt == nil || !row.expiresAt.After(time.Now()) {
			t.Fatalf("entry %s was claimed without a future expiry: %v", e.EntryID, row.expiresAt)
		}
	}

	if _, err := q.DB.ClaimForMatch(ctx, lane, policy, newID(), 30*time.Second); !errors.Is(err, store.ErrNotEnoughEntries) {
		t.Fatalf("second claim: err = %v, want ErrNotEnoughEntries (the first claim holds two of three parties)", err)
	}
	if row := readEntry(t, q.DB, entries[2].EntryID); row.status != store.StatusQueued {
		t.Fatalf("the third entry = %+v, want it still queued", row)
	}
}

// A claim whose holder died returns the entry to the queue, and the next formation takes
// it: that is the only reason claim_expires_at exists.
func TestAnExpiredClaimIsOfferedAgain(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 1, 1)
	lane := laneOf(pool)
	policy := sizeOf(2)

	dead := newID()
	if _, err := q.DB.ClaimForMatch(ctx, lane, policy, dead, 30*time.Second); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	// The process that took the claim never came back: age the claim past its expiry.
	if _, err := q.DB.Pool.Exec(ctx, `
		UPDATE queue_entry SET claim_expires_at = now() - interval '1 second'
		WHERE claim_match_id = $1::uuid`, dead); err != nil {
		t.Fatal(err)
	}

	live := newID()
	claim, err := q.DB.ClaimForMatch(ctx, lane, policy, live, 30*time.Second)
	if err != nil {
		t.Fatalf("claim after the earlier one expired: %v", err)
	}
	if len(claim.Entries) != 2 {
		t.Fatalf("reclaimed %d parties, want the 2 whose claim expired", len(claim.Entries))
	}
	for _, e := range entries {
		row := readEntry(t, q.DB, e.EntryID)
		if row.status != store.StatusClaimed || row.claimID == nil || *row.claimID != live {
			t.Fatalf("entry %s after the expired claim was retaken = %+v, want claimed by %s", e.EntryID, row, live)
		}
	}
}

// The sweep form's release is the other half of the same rule: an expired claim anywhere
// goes back to the queue, whether or not its lane is being formed.
func TestReleaseExpiredClaimsReturnsTheEntryToTheQueue(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 1)
	dead := newID()
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), sizeOf(1), dead, 30*time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := q.DB.Pool.Exec(ctx, `
		UPDATE queue_entry SET claim_expires_at = now() - interval '1 second'
		WHERE claim_match_id = $1::uuid`, dead); err != nil {
		t.Fatal(err)
	}
	released, err := q.DB.ReleaseExpiredClaims(ctx)
	if err != nil || released < 1 {
		t.Fatalf("ReleaseExpiredClaims = %d, %v; want at least the one expired entry", released, err)
	}
	if row := readEntry(t, q.DB, entries[0].EntryID); row.status != store.StatusQueued || row.claimID != nil {
		t.Fatalf("entry after the sweep = %+v, want it queued and unclaimed", row)
	}
}

// A party that is already in a match is not a candidate at all: the entry that carries it
// is matched, not queued, and the party cannot queue again.
func TestAMatchedPartyIsNotMatchedAgain(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 1, 1)
	lane := laneOf(pool)
	policy := sizeOf(2)

	matchID := newID()
	claim, err := q.DB.ClaimForMatch(ctx, lane, policy, matchID, 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := q.DB.FormMatch(ctx, store.Formation{
		MatchID:   matchID,
		Lane:      lane,
		Groups:    groupsOf(claim.Entries, 1),
		Placement: store.Placement{Transport: "otomo-udp", Region: "default"},
	}); err != nil {
		t.Fatalf("form match: %v", err)
	}

	if _, err := q.DB.ClaimForMatch(ctx, lane, policy, newID(), 30*time.Second); !errors.Is(err, store.ErrNotEnoughEntries) {
		t.Fatalf("claim of a lane whose parties are matched: err = %v, want ErrNotEnoughEntries", err)
	}
	for _, e := range entries {
		row := readEntry(t, q.DB, e.EntryID)
		if row.status != store.StatusMatched || row.matchID == nil || *row.matchID != matchID {
			t.Fatalf("entry %s = %+v, want still matched for %s", e.EntryID, row, matchID)
		}
	}
	if _, _, err := q.Enqueue(ctx, store.EnqueueRequest{
		PartyID: entries[0].PartyID, PoolID: pool,
		Settings: map[string]string{"mode": "standard"}, PartySize: 1,
	}); !errors.Is(err, store.ErrAlreadyMatched) {
		t.Fatalf("re-queue of a matched party: err = %v, want ErrAlreadyMatched", err)
	}
	if n := countMatches(t, q.DB, pool); n != 1 {
		t.Fatalf("matches in the lane = %d, want the one already formed", n)
	}
}

// The write refuses to land on entries it no longer holds. Nothing of the match may
// survive the refusal — a match row without its entries is the state the one transaction
// exists to prevent.
func TestFormMatchRollsBackWhenTheClaimWasLost(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, _ := enqueueParties(t, q, ctx, 1, 1)
	lane := laneOf(pool)
	policy := sizeOf(2)

	lost := newID()
	claim, err := q.DB.ClaimForMatch(ctx, lane, policy, lost, 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	// The claim expires and another formation takes the same parties.
	if _, err := q.DB.ReleaseClaim(ctx, lost); err != nil {
		t.Fatal(err)
	}
	takenBy := newID()
	if _, err := q.DB.ClaimForMatch(ctx, lane, policy, takenBy, 30*time.Second); err != nil {
		t.Fatalf("second claim: %v", err)
	}

	err = q.DB.FormMatch(ctx, store.Formation{
		MatchID:   lost,
		Lane:      lane,
		Groups:    groupsOf(claim.Entries, 1),
		Placement: store.Placement{Transport: "otomo-udp", Region: "default"},
	})
	if !errors.Is(err, store.ErrClaimLost) {
		t.Fatalf("form match on a lost claim: err = %v, want ErrClaimLost", err)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM match WHERE match_id = $1::uuid`, lost); n != 0 {
		t.Fatalf("match rows after a lost claim = %d, want 0 (the transaction must roll back)", n)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM match_group WHERE match_id = $1::uuid`, lost); n != 0 {
		t.Fatalf("match_group rows after a lost claim = %d, want 0", n)
	}
	for _, e := range claim.Entries {
		if row := readEntry(t, q.DB, e.EntryID); row.claimID == nil || *row.claimID != takenBy {
			t.Fatalf("entry %s after the lost claim = %+v, want it still held by %s", e.EntryID, row, takenBy)
		}
	}
}

// A party too large for the policy's slots is stepped over rather than stalling the lane:
// the match is filled from the parties behind it, and the large party stays queued for a
// lane whose policy can hold it.
func TestFormationStepsOverAPartyTooLargeForTheSlots(t *testing.T) {
	q, _, ctx := newQueue(t)
	// A party of five cannot fit a match of two at all, so the lane fills from the parties
	// behind it instead of stalling on the one at the head (R14's skip).
	pool, entries := enqueueParties(t, q, ctx, 5, 1, 1)
	lane := laneOf(pool)
	policy := sizeOf(2)
	claim, err := q.DB.ClaimForMatch(ctx, lane, policy, newID(), 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(claim.Entries) != 2 {
		t.Fatalf("claimed %d parties, want 2", len(claim.Entries))
	}
	sort.Slice(claim.Entries, func(i, j int) bool { return claim.Entries[i].EntryID < claim.Entries[j].EntryID })
	if claim.Entries[0].EntryID == entries[0].EntryID || claim.Entries[1].EntryID == entries[0].EntryID {
		t.Fatalf("the party of five was claimed into a match of four slots: %+v", claim.Entries)
	}
	if row := readEntry(t, q.DB, entries[0].EntryID); row.status != store.StatusQueued {
		t.Fatalf("the party of five = %+v, want it still queued", row)
	}
}

// A formation that could only fail halfway is refused before the first write.
func TestFormMatchRefusesAnIncompleteFormation(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, _ := enqueueParties(t, q, ctx, 1, 1)
	lane := laneOf(pool)
	matchID := newID()
	claim, err := q.DB.ClaimForMatch(ctx, lane, sizeOf(2), matchID, 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	for name, mutate := range map[string]func(*store.Formation){
		"no match id":   func(f *store.Formation) { f.MatchID = "not-a-uuid" },
		"no transport":  func(f *store.Formation) { f.Placement.Transport = "" },
		"no parties":    func(f *store.Formation) { f.Groups = nil },
		"bad party id":  func(f *store.Formation) { f.Groups[0].PartyID = "nope" },
		"bad player id": func(f *store.Formation) { f.Groups[0].PlayerIDs = []string{"nope"} },
	} {
		t.Run(name, func(t *testing.T) {
			f := store.Formation{
				MatchID:   matchID,
				Lane:      lane,
				Groups:    groupsOf(claim.Entries, 1),
				Placement: store.Placement{Transport: "otomo-udp", Region: "default"},
			}
			mutate(&f)
			if err := q.DB.FormMatch(ctx, f); !errors.Is(err, store.ErrInvalidFormation) {
				t.Fatalf("err = %v, want ErrInvalidFormation", err)
			}
		})
	}
	if n := countMatches(t, q.DB, pool); n != 0 {
		t.Fatalf("matches after refused formations = %d, want 0", n)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM queue_entry WHERE pool_id = $1 AND status = 'claimed'`, pool); n != 2 {
		t.Fatalf("claimed entries = %d, want the 2 the claim still holds", n)
	}
}

// Two formations racing for one lane cannot take the same parties. Each claim is a
// transaction holding its rows with FOR UPDATE SKIP LOCKED, so the second sees what is
// left and never re-reads what the first took.
func TestTwoWorkersNeverFormTheSameEntriesTwice(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, _ := enqueueParties(t, q, ctx, 1, 1, 1, 1, 1, 1)
	lane := laneOf(pool)
	policy := sizeOf(2)

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		formed []string
		failed []error
	)
	start := make(chan struct{})
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			matchID := newID()
			claim, err := q.DB.ClaimForMatch(ctx, lane, policy, matchID, 30*time.Second)
			if errors.Is(err, store.ErrNotEnoughEntries) {
				return
			}
			if err != nil {
				mu.Lock()
				failed = append(failed, err)
				mu.Unlock()
				return
			}
			if err := q.DB.FormMatch(ctx, store.Formation{
				MatchID:   matchID,
				Lane:      lane,
				Groups:    groupsOf(claim.Entries, 1),
				Placement: store.Placement{Transport: "otomo-udp", Region: "default"},
			}); err != nil {
				mu.Lock()
				failed = append(failed, err)
				mu.Unlock()
				return
			}
			mu.Lock()
			formed = append(formed, matchID)
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()

	if len(failed) > 0 {
		t.Fatalf("%d formations failed, first: %v", len(failed), failed[0])
	}
	if len(formed) != 2 {
		t.Fatalf("matches formed = %d, want 2 (two workers, one match each)", len(formed))
	}
	if n := countMatches(t, q.DB, pool); n != 2 {
		t.Fatalf("match rows = %d, want 2", n)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM queue_entry WHERE pool_id = $1 AND status = 'matched'`, pool); n != 4 {
		t.Fatalf("matched entries = %d, want 4", n)
	}
	// A party in two matches would show as a matched entry counted twice or a group
	// without a queue entry of its own; the schema's keys make both impossible, and this
	// reads the total the other way round to prove it happened.
	if n := countOf(t, q.DB, `SELECT count(DISTINCT match_id) FROM match_group WHERE match_id::text = ANY($1::text[])`,
		formed); n != 2 {
		t.Fatalf("distinct matches in match_group = %d, want 2", n)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM match_group WHERE match_id::text = ANY($1::text[])`, formed); n != 4 {
		t.Fatalf("match_group rows across both matches = %d, want 4", n)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM queue_entry WHERE pool_id = $1 AND status = 'queued'`, pool); n != 2 {
		t.Fatalf("entries left queued = %d, want the 2 the workers did not reach", n)
	}
}
