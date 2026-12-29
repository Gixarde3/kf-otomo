package formation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/matchmaker/internal/rules"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// quietLogger keeps a test's output to its own failures.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// testPool is the pool every fake-queue test's lane is in; poolsOf(…, testPool) names it.
const testPool = "pool-test"

func newLane() store.Lane {
	return store.Lane{PoolID: testPool, SettingsKey: "mode=standard"}
}

// poolsOf is matchmaking.rules naming each pool at matchSize, taking any party up to it, on
// otomo-udp, with no expansion and a max_wait no test reaches.
func poolsOf(matchSize int, pools ...string) func() *rules.Rules {
	return poolsWith("otomo-udp", matchSize, pools...)
}

// poolsWith is poolsOf on a transport of the test's choosing.
func poolsWith(transport string, matchSize int, pools ...string) func() *rules.Rules {
	r := &rules.Rules{Pools: map[string]rules.Pool{}}
	for _, id := range pools {
		r.Pools[id] = rules.Pool{MatchSize: matchSize, PartyMaxSize: matchSize, Transport: transport,
			Queue: rules.Queue{MaxWaitSeconds: 3600}}
	}
	if len(pools) > 0 {
		r.DefaultPool = pools[0]
	}
	return func() *rules.Rules { return r }
}

// newEntries returns n queued entries of size players, as a claim would hand them over.
func newEntries(n, players int) []store.Entry {
	entries := make([]store.Entry, 0, n)
	for range n {
		entries = append(entries, store.Entry{
			EntryID:   uuid.New().String(),
			TicketID:  "q_" + uuid.New().String()[:16],
			PartyID:   uuid.New().String(),
			PartySize: players,
		})
	}
	return entries
}

// claimResult is what the next ClaimForMatch answers: a claim, or the error that kept one
// from being made. An exhausted queue answers ErrNotEnoughEntries.
type claimResult struct {
	entries []store.Entry
	err     error
	// lane, when set, is the lane the claim names: the pool its anchor expanded into.
	lane *store.Lane
}

type fakeQueue struct {
	mu sync.Mutex

	results []claimResult
	// claims records the match id of every ClaimForMatch, so a test can tell how many
	// attempts reached the store.
	claims []string
	// released records every match id whose claim was handed back.
	released []string
	// checked records every match id handed back with a reservation check owed.
	checked []string
	// withdrawn records entry/match for every entry taken out of the queue for good.
	withdrawn    []string
	formations   []store.Formation
	formErr      error
	lanes        []store.Lane
	laneOfEntry  map[string]store.Lane
	laneErr      error
	expiredCount int
	// policies records the policy of every claim, so a test can see what the rules became.
	policies []store.Policy
	// expired is what FailExpiredAnchor answers once, and maxWaits what it was asked with.
	expired  *store.Entry
	maxWaits []time.Duration
}

func (q *fakeQueue) ClaimForMatch(ctx context.Context, lane store.Lane, policy store.Policy, matchID string, ttl time.Duration) (store.Claim, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.claims = append(q.claims, matchID)
	q.policies = append(q.policies, policy)
	if len(q.results) == 0 {
		return store.Claim{}, fmt.Errorf("%w: the fake lane is empty", store.ErrNotEnoughEntries)
	}
	r := q.results[0]
	q.results = q.results[1:]
	if r.err != nil {
		return store.Claim{}, r.err
	}
	if r.lane != nil {
		lane = *r.lane
	}
	return store.Claim{MatchID: matchID, Lane: lane, Entries: r.entries}, nil
}

func (q *fakeQueue) FailExpiredAnchor(ctx context.Context, lane store.Lane, maxWait time.Duration) (store.Entry, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.maxWaits = append(q.maxWaits, maxWait)
	if q.expired == nil {
		return store.Entry{}, false, nil
	}
	e := *q.expired
	q.expired = nil
	return e, true, nil
}

func (q *fakeQueue) ReleaseClaim(ctx context.Context, matchID string) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.released = append(q.released, matchID)
	return 1, nil
}

func (q *fakeQueue) WithdrawClaimed(ctx context.Context, entryID, matchID string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.withdrawn = append(q.withdrawn, entryID+"/"+matchID)
	return nil
}

// ReleaseClaimForCheck hands the claim back as ReleaseClaim does, so a test of the parties sees
// one list, and records the match as owed a reservation check.
func (q *fakeQueue) ReleaseClaimForCheck(ctx context.Context, matchID string) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.released = append(q.released, matchID)
	q.checked = append(q.checked, matchID)
	return 1, nil
}

func (q *fakeQueue) ReleaseExpiredClaims(ctx context.Context) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.expiredCount, nil
}

func (q *fakeQueue) QueuedLanes(ctx context.Context, limit int) ([]store.Lane, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.lanes, nil
}

func (q *fakeQueue) LaneOfEntry(ctx context.Context, entryID string) (store.Lane, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.laneErr != nil {
		return store.Lane{}, q.laneErr
	}
	lane, ok := q.laneOfEntry[entryID]
	if !ok {
		return store.Lane{}, fmt.Errorf("entry %s: %w", entryID, store.ErrNotFound)
	}
	return lane, nil
}

func (q *fakeQueue) FormMatch(ctx context.Context, f store.Formation) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.formErr != nil {
		return q.formErr
	}
	q.formations = append(q.formations, f)
	return nil
}

func (q *fakeQueue) snapshot() (claims, released []string, formations []store.Formation) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.claims...), append([]string(nil), q.released...), append([]store.Formation(nil), q.formations...)
}

type fakePlacement struct {
	result store.Placement
	err    error
	calls  int
	last   ReserveRequest
	// released records every allocation id handed back, so a test can tell a reservation that
	// outlived its failed match from one that did not.
	released []string
}

func (p *fakePlacement) Reserve(ctx context.Context, req ReserveRequest) (store.Placement, error) {
	p.calls++
	p.last = req
	if p.err != nil {
		return store.Placement{}, p.err
	}
	return p.result, nil
}

func (p *fakePlacement) Release(ctx context.Context, allocationID string) {
	p.released = append(p.released, allocationID)
}

type fakeRoster struct {
	playersPerParty int
	err             error
}

func (r fakeRoster) Players(ctx context.Context, partyID string) ([]string, error) {
	if r.err != nil {
		return nil, r.err
	}
	players := make([]string, r.playersPerParty)
	for i := range players {
		players[i] = uuid.New().String()
	}
	return players, nil
}

// The happy path in full: the claim hands back two parties, both are named, the placement
// answers with a reserved server, and the match is written with the groups and players the
// policy's parties hold and the allocation it was given. Nothing is released: this match exists.
func TestAttemptFormsAMatchWhenTheLaneHasEnoughParties(t *testing.T) {
	lane := newLane()
	entries := newEntries(2, 2)
	q := &fakeQueue{results: []claimResult{{entries: entries}}}
	allocated := uuid.New().String()
	descriptor := json.RawMessage(`{"transport":"otomo-udp","region":"eu-1","endpoint":{"address":"proxy","port":27000},"proxied":true}`)
	placement := &fakePlacement{result: store.Placement{
		AllocationID: allocated, Transport: "otomo-udp", Region: "eu-1", Descriptor: descriptor,
	}}
	metrics := NewMetrics()
	w := &Worker{
		Queue:     q,
		Placement: placement,
		Roster:    fakeRoster{playersPerParty: 2},
		Rules:     poolsOf(4, testPool),
		Metrics:   metrics,
		Logger:    quietLogger(),
	}

	at := w.Attempt(context.Background(), lane)
	if at.Outcome != OutcomeFormed {
		t.Fatalf("outcome = %s (%s), want formed", at.Outcome, at.Reason)
	}
	if at.Parties != 2 || at.Players != 4 {
		t.Fatalf("attempt = %d parties / %d players, want 2 / 4", at.Parties, at.Players)
	}
	if at.MatchID == "" {
		t.Fatal("a formed match must report its id")
	}

	_, released, formations := q.snapshot()
	if len(released) != 0 {
		t.Fatalf("a formed match released its claim: %v", released)
	}
	if len(formations) != 1 {
		t.Fatalf("formations = %d, want 1", len(formations))
	}
	f := formations[0]
	if f.MatchID != at.MatchID || f.Lane != lane {
		t.Fatalf("formation = %+v, want match %s in lane %v", f, at.MatchID, lane)
	}
	if len(f.Groups) != 2 {
		t.Fatalf("groups = %d, want 2", len(f.Groups))
	}
	for i, g := range f.Groups {
		if g.EntryID != entries[i].EntryID || g.PartyID != entries[i].PartyID || g.PartySize != 2 {
			t.Fatalf("group %d = %+v, want the claimed entry %+v", i, g, entries[i])
		}
		if len(g.PlayerIDs) != 2 {
			t.Fatalf("group %d names %d players, want 2", i, len(g.PlayerIDs))
		}
	}
	if f.Placement.Region != "eu-1" || f.Placement.Transport != "otomo-udp" {
		t.Fatalf("placement = %+v, want what the placer answered", f.Placement)
	}
	if f.Placement.AllocationID != allocated || string(f.Placement.Descriptor) != string(descriptor) {
		t.Fatalf("placement = %+v, want the allocation %s and its descriptor", f.Placement, allocated)
	}
	if len(placement.released) != 0 {
		t.Fatalf("a formed match released %v", placement.released)
	}
	if placement.last.MatchID != at.MatchID || len(placement.last.Parties) != 2 {
		t.Fatalf("the placer was asked for %+v, want the same match and its two parties", placement.last)
	}
	if got := testutil.ToFloat64(metrics.attempts.WithLabelValues(OutcomeFormed)); got != 1 {
		t.Fatalf("matchmaker_formation_attempts_total{result=formed} = %v, want 1", got)
	}
}

// A lane that cannot fill a match touches nothing: no claim to release, no match, and the
// attempt says why.
func TestAttemptWritesNothingWhenTheLaneIsShortOfParties(t *testing.T) {
	q := &fakeQueue{results: []claimResult{{err: fmt.Errorf("%w: 1 of 2 parties", store.ErrNotEnoughEntries)}}}
	w := &Worker{
		Queue:     q,
		Placement: &fakePlacement{},
		Roster:    fakeRoster{playersPerParty: 1},
		Rules:     poolsOf(4, testPool),
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	at := w.Attempt(context.Background(), newLane())
	if at.Outcome != OutcomeNotEnough {
		t.Fatalf("outcome = %s, want not_enough", at.Outcome)
	}
	if at.Reason == "" {
		t.Fatal("the attempt must carry the reason it did not form")
	}
	claims, released, formations := q.snapshot()
	if len(claims) != 1 || len(released) != 0 || len(formations) != 0 {
		t.Fatalf("claims=%d released=%d formations=%d; want 1 claim attempt and nothing else", len(claims), len(released), len(formations))
	}
}

// No server means no match: the parties go back to the queue rather than waiting for the
// claim to expire, and the outcome says so.
func TestAttemptReturnsTheClaimWhenPlacementRefuses(t *testing.T) {
	lane := newLane()
	q := &fakeQueue{results: []claimResult{{entries: newEntries(2, 1)}}}
	w := &Worker{
		Queue:     q,
		Placement: &fakePlacement{err: errors.New("no capacity")},
		Roster:    fakeRoster{playersPerParty: 1},
		Rules:     poolsOf(4, testPool),
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	at := w.Attempt(context.Background(), lane)
	if at.Outcome != OutcomePlacementFailed {
		t.Fatalf("outcome = %s (%s), want placement_failed", at.Outcome, at.Reason)
	}
	_, released, formations := q.snapshot()
	if len(released) != 1 || released[0] != at.MatchID {
		t.Fatalf("released = %v, want the claim %s", released, at.MatchID)
	}
	if len(formations) != 0 {
		t.Fatalf("formations = %d, want 0", len(formations))
	}
}

// The entries were taken by someone else before the match was written: the store rolled
// the write back, and the attempt says the claim was lost rather than that a match formed.
func TestAttemptReportsAClaimThatWasLost(t *testing.T) {
	q := &fakeQueue{
		results: []claimResult{{entries: newEntries(2, 1)}},
		formErr: fmt.Errorf("%w: 1 of 2 entries", store.ErrClaimLost),
	}
	w := &Worker{
		Queue:     q,
		Placement: &fakePlacement{result: store.Placement{Transport: "otomo-udp", Region: "default"}},
		Roster:    fakeRoster{playersPerParty: 1},
		Rules:     poolsOf(4, testPool),
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	at := w.Attempt(context.Background(), newLane())
	if at.Outcome != OutcomeClaimLost {
		t.Fatalf("outcome = %s (%s), want claim_lost", at.Outcome, at.Reason)
	}
}

// A reservation whose match was never written is handed back: the claim was lost, so nobody is
// going to play on the server, and holding it until it expires would be a server the pool cannot
// give to the next lane. The claim goes back too, in that order.
func TestAttemptReleasesTheReservationWhenTheMatchIsNotWritten(t *testing.T) {
	q := &fakeQueue{
		results: []claimResult{{entries: newEntries(2, 1)}},
		formErr: fmt.Errorf("%w: 1 of 2 entries", store.ErrClaimLost),
	}
	allocated := uuid.New().String()
	placement := &fakePlacement{result: store.Placement{
		AllocationID: allocated, Transport: "otomo-udp", Region: "default",
		Descriptor: json.RawMessage(`{"transport":"otomo-udp","proxied":true}`),
	}}
	w := &Worker{
		Queue:     q,
		Placement: placement,
		Roster:    fakeRoster{playersPerParty: 1},
		Rules:     poolsOf(4, testPool),
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	at := w.Attempt(context.Background(), newLane())
	if at.Outcome != OutcomeClaimLost {
		t.Fatalf("outcome = %s (%s), want claim_lost", at.Outcome, at.Reason)
	}
	if len(placement.released) != 1 || placement.released[0] != allocated {
		t.Fatalf("released = %v, want [%s]", placement.released, allocated)
	}
	_, released, formations := q.snapshot()
	if len(released) != 1 || released[0] != at.MatchID {
		t.Fatalf("released claims = %v, want the claim %s back in the queue", released, at.MatchID)
	}
	if len(formations) != 0 {
		t.Fatalf("formations = %d, want none: the match is not written", len(formations))
	}
}

// The store refusing the write for any other reason is the same case: no match, so no hold.
func TestAttemptReleasesTheReservationWhenTheWriteFails(t *testing.T) {
	q := &fakeQueue{
		results: []claimResult{{entries: newEntries(2, 1)}},
		formErr: errors.New("write the match: connection reset"),
	}
	allocated := uuid.New().String()
	placement := &fakePlacement{result: store.Placement{
		AllocationID: allocated, Transport: "otomo-udp", Region: "default",
		Descriptor: json.RawMessage(`{"transport":"otomo-udp","proxied":true}`),
	}}
	w := &Worker{
		Queue:     q,
		Placement: placement,
		Roster:    fakeRoster{playersPerParty: 1},
		Rules:     poolsOf(4, testPool),
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	at := w.Attempt(context.Background(), newLane())
	if at.Outcome != OutcomeError {
		t.Fatalf("outcome = %s (%s), want error", at.Outcome, at.Reason)
	}
	if len(placement.released) != 1 || placement.released[0] != allocated {
		t.Fatalf("released = %v, want [%s]", placement.released, allocated)
	}
}

// A placement that never reserved anything releases nothing: there is no id to hand back, and
// asking the Allocator to end "the allocation with no id" would be a 400 in a log line.
func TestAttemptReleasesNothingWhenThePlacementRefused(t *testing.T) {
	q := &fakeQueue{results: []claimResult{{entries: newEntries(2, 1)}}}
	placement := &fakePlacement{err: errors.New("no capacity")}
	w := &Worker{
		Queue:     q,
		Placement: placement,
		Roster:    fakeRoster{playersPerParty: 1},
		Rules:     poolsOf(4, testPool),
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	if at := w.Attempt(context.Background(), newLane()); at.Outcome != OutcomePlacementFailed {
		t.Fatalf("outcome = %s (%s), want placement_failed", at.Outcome, at.Reason)
	}
	if len(placement.released) != 0 {
		t.Fatalf("released = %v, want nothing to release", placement.released)
	}
}

// A roster that cannot be read is not a match either: the claim goes back and the next
// attempt retries, rather than writing a match with half a party in it.
func TestAttemptReturnsTheClaimWhenTheRosterFails(t *testing.T) {
	q := &fakeQueue{results: []claimResult{{entries: newEntries(2, 1)}}}
	w := &Worker{
		Queue:     q,
		Placement: &fakePlacement{result: store.Placement{Transport: "otomo-udp", Region: "default"}},
		Roster:    fakeRoster{err: errors.New("session unreachable")},
		Rules:     poolsOf(4, testPool),
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	at := w.Attempt(context.Background(), newLane())
	if at.Outcome != OutcomeError {
		t.Fatalf("outcome = %s (%s), want error", at.Outcome, at.Reason)
	}
	_, released, formations := q.snapshot()
	if len(released) != 1 || len(formations) != 0 {
		t.Fatalf("released = %v, formations = %d; want the claim returned and no match", released, len(formations))
	}
}

// One pass over a lane forms as many matches as the lane supplies, and stops at the first
// attempt that could not: a lane of four parties under a two-party policy is two matches.
func TestOnceFormsOneLaneUntilItCannot(t *testing.T) {
	lane := newLane()
	q := &fakeQueue{
		lanes: []store.Lane{lane},
		results: []claimResult{
			{entries: newEntries(2, 2)},
			{entries: newEntries(2, 2)},
			{err: store.ErrNotEnoughEntries},
		},
	}
	w := &Worker{
		Queue:     q,
		Placement: &fakePlacement{result: store.Placement{Transport: "otomo-udp", Region: "default"}},
		Roster:    fakeRoster{playersPerParty: 2},
		Rules:     poolsOf(4, testPool),
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	attempts := w.Once(context.Background())
	if len(attempts) != 3 {
		t.Fatalf("attempts = %d, want 3 (formed, formed, not_enough)", len(attempts))
	}
	want := []string{OutcomeFormed, OutcomeFormed, OutcomeNotEnough}
	for i, a := range attempts {
		if a.Outcome != want[i] {
			t.Fatalf("attempt %d = %s, want %s", i, a.Outcome, want[i])
		}
	}
	if _, _, formations := q.snapshot(); len(formations) != 2 {
		t.Fatalf("formations = %d, want 2", len(formations))
	}
}

// fakeWakes delivers the entry ids a burst of enqueues would publish, then holds the
// subscription open until the context ends.
type fakeWakes struct {
	ids []string
}

func (f *fakeWakes) WatchWakes(ctx context.Context, onWake func(string) error) error {
	for _, id := range f.ids {
		if err := onWake(id); err != nil {
			return err
		}
	}
	<-ctx.Done()
	return nil
}

// brokenThenWakes is a subscription that breaks the first time it is opened, as one does when
// Valkey restarts or fails over, and delivers ids from the second.
type brokenThenWakes struct {
	mu    sync.Mutex
	opens int
	ids   []string
}

func (f *brokenThenWakes) WatchWakes(ctx context.Context, onWake func(string) error) error {
	f.mu.Lock()
	f.opens++
	first := f.opens == 1
	f.mu.Unlock()
	if first {
		return errors.New("connection reset by peer")
	}
	for _, id := range f.ids {
		if err := onWake(id); err != nil {
			return err
		}
	}
	<-ctx.Done()
	return nil
}

// A wake subscription that breaks is opened again, so wakes keep forming matches promptly
// after a Valkey restart or failover instead of only on the interval.
func TestRunResubscribesAWakeSubscriptionThatBroke(t *testing.T) {
	old := wakeResubscribe
	wakeResubscribe = 10 * time.Millisecond
	t.Cleanup(func() { wakeResubscribe = old })

	lane := newLane()
	entry := newEntries(1, 1)[0]
	q := &fakeQueue{
		laneOfEntry: map[string]store.Lane{entry.EntryID: lane},
		results:     []claimResult{{entries: newEntries(2, 1)}},
	}
	wakes := &brokenThenWakes{ids: []string{entry.EntryID}}
	w := &Worker{
		Queue:     q,
		Placement: &fakePlacement{result: store.Placement{Transport: "otomo-udp", Region: "default"}},
		Roster:    fakeRoster{playersPerParty: 1},
		Rules:     poolsOf(4, testPool),
		Wakes:     wakes,
		// Long enough that no interval sweep can be what forms this match: only the wake can.
		Debounce: time.Hour,
		Metrics:  NewMetrics(),
		Logger:   quietLogger(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, formations := q.snapshot(); len(formations) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, _, formations := q.snapshot(); len(formations) == 0 {
		t.Fatal("no match formed: the broken wake subscription was not opened again")
	}
	wakes.mu.Lock()
	defer wakes.mu.Unlock()
	if wakes.opens < 2 {
		t.Errorf("subscription opened %d time(s), want 2", wakes.opens)
	}
}

// The wake channel is what makes formation prompt: with an interval far longer than the
// test, only the published entry id can produce a match.
func TestRunFormsALaneTheWakeChannelNames(t *testing.T) {
	lane := newLane()
	entry := newEntries(1, 1)[0]
	q := &fakeQueue{
		laneOfEntry: map[string]store.Lane{entry.EntryID: lane},
		results:     []claimResult{{entries: newEntries(2, 1)}},
	}
	w := &Worker{
		Queue:     q,
		Placement: &fakePlacement{result: store.Placement{Transport: "otomo-udp", Region: "default"}},
		Roster:    fakeRoster{playersPerParty: 1},
		Rules:     poolsOf(4, testPool),
		Wakes:     &fakeWakes{ids: []string{entry.EntryID}},
		// Long enough that no interval sweep can be what forms this match: only the wake can.
		Debounce: time.Hour,
		Metrics:  NewMetrics(),
		Logger:   quietLogger(),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, formations := q.snapshot(); len(formations) == 1 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the lane named by the wake channel was never formed")
}

// A wake can name an entry that finished between the publish and the read — matched,
// cancelled, ended. There is no lane to form for it, and the attempt does not happen.
func TestRunIgnoresAWakeForAnEntryThatIsGone(t *testing.T) {
	q := &fakeQueue{laneErr: fmt.Errorf("entry: %w", store.ErrNotFound)}
	w := &Worker{
		Queue:     q,
		Placement: &fakePlacement{},
		Roster:    fakeRoster{playersPerParty: 1},
		Rules:     poolsOf(4, testPool),
		Wakes:     &fakeWakes{ids: []string{uuid.New().String()}},
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	ctx, cancel := context.WithCancel(context.Background())
	go w.Run(ctx)
	time.Sleep(100 * time.Millisecond)
	cancel()

	claims, _, formations := q.snapshot()
	if len(claims) != 0 || len(formations) != 0 {
		t.Fatalf("claims=%d formations=%d for an entry that no longer exists; want none", len(claims), len(formations))
	}
}

// The fallback placement reserves nothing and says so honestly: a match with the pool's
// transport and the lane's region, no allocation and no descriptor.
func TestUnplacedDescribesTheLaneWithoutReserving(t *testing.T) {
	placement, err := Unplaced{Region: "eu-1"}.
		Reserve(context.Background(), ReserveRequest{MatchID: uuid.New().String(), Transport: "photon"})
	if err != nil {
		t.Fatalf("Unplaced.Reserve: %v", err)
	}
	if placement.AllocationID != "" || placement.Transport != "photon" || placement.Region != "eu-1" || len(placement.Descriptor) != 0 {
		t.Fatalf("placement = %+v, want a descriptor with no allocation", placement)
	}
	def, err := Unplaced{}.Reserve(context.Background(), ReserveRequest{})
	if err != nil {
		t.Fatalf("Unplaced{}.Reserve: %v", err)
	}
	if def.Transport != "otomo-udp" || def.Region != "default" {
		t.Fatalf("default placement = %+v, want otomo-udp in the default region", def)
	}
	// Releasing nothing is not an error and sends nothing: Unplaced holds no reservation.
	Unplaced{}.Release(context.Background(), "")
	Unplaced{}.Release(context.Background(), uuid.New().String())
}

// The shipped roster names nobody, and says so rather than inventing ids: match_player is
// a snapshot a claim is built from.
func TestNoRosterNamesNobody(t *testing.T) {
	players, err := NoRoster{}.Players(context.Background(), uuid.New().String())
	if err != nil || len(players) != 0 {
		t.Fatalf("NoRoster.Players = %v, %v; want no players and no error", players, err)
	}
}

// partyRoster is Session as formation sees it, keyed by party id: the players one party holds, or
// the error that kept them from being read. It records its calls and is safe for the concurrent
// reads readRosters makes, which is what *session.Client is too.
type partyRoster struct {
	mu      sync.Mutex
	players map[string][]string
	errs    map[string]error
	calls   []string
}

func (r *partyRoster) Players(ctx context.Context, partyID string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, partyID)
	if err := r.errs[partyID]; err != nil {
		return nil, err
	}
	return r.players[partyID], nil
}

// The players the rosters name are the players the match records, party by party and in the order
// Session named them. Nothing is synthesised to reach the slot count: this match is 4v4 and its
// two parties hold four players between them, which is the only reason four are written.
func TestAttemptRecordsThePlayersTheRosterNames(t *testing.T) {
	lane := newLane()
	entries := newEntries(2, 2)
	q := &fakeQueue{results: []claimResult{{entries: entries}}}
	placement := &fakePlacement{result: store.Placement{
		AllocationID: uuid.New().String(), Transport: "otomo-udp", Region: "eu-1",
		Descriptor: json.RawMessage(`{"region":"eu-1"}`),
	}}
	first := []string{uuid.New().String(), uuid.New().String()}
	second := []string{uuid.New().String(), uuid.New().String()}
	roster := &partyRoster{players: map[string][]string{
		entries[0].PartyID: first,
		entries[1].PartyID: second,
	}}
	w := &Worker{
		Queue:     q,
		Placement: placement,
		Roster:    roster,
		Rules:     poolsOf(4, testPool),
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	at := w.Attempt(context.Background(), lane)
	if at.Outcome != OutcomeFormed {
		t.Fatalf("outcome = %s (%s), want formed", at.Outcome, at.Reason)
	}
	if at.Players != 4 {
		t.Fatalf("attempt reports %d players, want the 4 the rosters named", at.Players)
	}

	_, released, formations := q.snapshot()
	if len(released) != 0 {
		t.Fatalf("a formed match released its claim: %v", released)
	}
	if len(formations) != 1 {
		t.Fatalf("formations = %d, want 1", len(formations))
	}
	want := [][]string{first, second}
	for i, g := range formations[0].Groups {
		if len(g.PlayerIDs) != len(want[i]) {
			t.Fatalf("group %d names %v, want %v", i, g.PlayerIDs, want[i])
		}
		for j := range want[i] {
			if g.PlayerIDs[j] != want[i][j] {
				t.Fatalf("group %d names %v, want %v in Session's order", i, g.PlayerIDs, want[i])
			}
		}
	}
	// The Allocator is asked for the same match the store is about to write, players included.
	for i, p := range placement.last.Parties {
		if len(p.PlayerIDs) != len(want[i]) {
			t.Fatalf("reservation party %d names %v, want %v", i, p.PlayerIDs, want[i])
		}
	}
}

// A roster that names fewer players than the party queued is a contradiction, not a small party:
// the attempt fails, the claim goes back to the queue and nothing is written or reserved.
func TestAttemptRefusesARosterThatDisagreesWithThePartySize(t *testing.T) {
	lane := newLane()
	entries := newEntries(2, 2)
	q := &fakeQueue{results: []claimResult{{entries: entries}}}
	placement := &fakePlacement{result: store.Placement{AllocationID: uuid.New().String()}}
	roster := &partyRoster{players: map[string][]string{
		entries[0].PartyID: {uuid.New().String(), uuid.New().String()},
		entries[1].PartyID: {uuid.New().String()},
	}}
	w := &Worker{
		Queue:     q,
		Placement: placement,
		Roster:    roster,
		Rules:     poolsOf(4, testPool),
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	at := w.Attempt(context.Background(), lane)
	if at.Outcome != OutcomeError {
		t.Fatalf("outcome = %s, want error", at.Outcome)
	}
	if !strings.Contains(at.Reason, ErrRosterMismatch.Error()) {
		t.Fatalf("reason = %q, want it to name the roster mismatch", at.Reason)
	}
	_, released, formations := q.snapshot()
	if len(released) != 1 || released[0] != at.MatchID {
		t.Fatalf("released = %v, want the claim for match %s", released, at.MatchID)
	}
	if len(formations) != 0 {
		t.Fatalf("a refused roster still wrote %d matches", len(formations))
	}
	if placement.calls != 0 {
		t.Fatalf("a refused roster reserved %d servers, want none", placement.calls)
	}
}

// One player in two parties of the same match would make the union shorter than the match: the
// second party is refused rather than recorded with that player missing.
func TestAttemptRefusesAPlayerNamedByTwoParties(t *testing.T) {
	lane := newLane()
	entries := newEntries(2, 2)
	shared := uuid.New().String()
	q := &fakeQueue{results: []claimResult{{entries: entries}}}
	placement := &fakePlacement{result: store.Placement{AllocationID: uuid.New().String()}}
	roster := &partyRoster{players: map[string][]string{
		entries[0].PartyID: {shared, uuid.New().String()},
		entries[1].PartyID: {shared, uuid.New().String()},
	}}
	w := &Worker{
		Queue:     q,
		Placement: placement,
		Roster:    roster,
		Rules:     poolsOf(4, testPool),
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	at := w.Attempt(context.Background(), lane)
	if at.Outcome != OutcomeError || !strings.Contains(at.Reason, ErrRosterMismatch.Error()) {
		t.Fatalf("outcome = %s (%s), want a roster mismatch", at.Outcome, at.Reason)
	}
	if _, released, formations := q.snapshot(); len(released) != 1 || len(formations) != 0 {
		t.Fatalf("released = %v, formations = %d; want the claim returned and no match", released, len(formations))
	}
	if placement.calls != 0 {
		t.Fatalf("a refused roster reserved %d servers, want none", placement.calls)
	}
}

// There is no default roster behind the worker: one built without a source fails the attempt and
// returns the claim instead of writing a match nobody is in.
func TestAttemptWithoutARosterSourceWritesNothing(t *testing.T) {
	lane := newLane()
	entries := newEntries(2, 2)
	q := &fakeQueue{results: []claimResult{{entries: entries}}}
	placement := &fakePlacement{result: store.Placement{AllocationID: uuid.New().String()}}
	w := &Worker{
		Queue:     q,
		Placement: placement,
		Rules:     poolsOf(4, testPool),
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}

	at := w.Attempt(context.Background(), lane)
	if at.Outcome != OutcomeError {
		t.Fatalf("outcome = %s, want error", at.Outcome)
	}
	if !strings.Contains(at.Reason, "no roster source") {
		t.Fatalf("reason = %q, want it to say the worker has no roster source", at.Reason)
	}
	if _, released, formations := q.snapshot(); len(released) != 1 || len(formations) != 0 {
		t.Fatalf("released = %v, formations = %d; want the claim returned and no match", released, len(formations))
	}
	if placement.calls != 0 {
		t.Fatalf("a worker with no roster reserved %d servers, want none", placement.calls)
	}
}
