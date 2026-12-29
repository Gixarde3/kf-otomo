package store_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// guardClasses has a cheap class and an expensive one, which is the pair the `classes` guard
// exists to keep apart.
const guardClasses = `{"match.default":[{"currency":"coin","amount":100}],"big.prize":[{"currency":"coin","amount":5000}]}`

// guardKinds declares one kind per guard, plus an unguarded one, so a test names the guard it
// exercises by the kind it mints.
const guardKinds = `{
  "plain":      {},
  "cheap.only": {"classes": ["match.default"]},
  "limited":    {"mint_limit": {"count": 2, "window": "24h"}},
  "single":     {"mint_limit": {"count": 1, "window": "24h"}},
  "waits":      {"delay": {"min": "1h", "max": "48h"}},
  "capped":     {"max_open": 1},
  "rush":       {"early_claim": {"cost": [{"currency": "coin", "amount": 40}], "per": "1h"}},
  "rush.once":  {"early_claim": {"cost": [{"currency": "coin", "amount": 70}]}}
}`

// fakePlayers answers the identity question from a table, and counts how often it was asked.
type fakePlayers struct {
	known map[uuid.UUID]bool
	err   error
	calls atomic.Int64
}

func (p *fakePlayers) CheckPlayer(_ context.Context, id uuid.UUID) error {
	p.calls.Add(1)
	if p.err != nil {
		return p.err
	}
	if !p.known[id] {
		return entitlement.ErrPlayerNotFound
	}
	return nil
}

// guardFixture is a fixture over the guard kinds, with a movable clock.
type guardFixture struct {
	fixture
	now     time.Time
	players *fakePlayers
}

func newGuardFixture(t *testing.T) *guardFixture {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	set, err := rules.LoadEnvWithEntitlements(testCurrencies, "", guardClasses, "", guardKinds)
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	g := &guardFixture{now: time.Now().UTC().Truncate(time.Second), players: &fakePlayers{known: map[uuid.UUID]bool{}}}
	l := store.NewLedger(db, func() *rules.Set { return set }, nil)
	ent := store.NewEntitlements(db, func() *rules.Set { return set }, l).
		WithClock(func() time.Time { return g.now })
	g.fixture = fixture{db: db, ctx: ctx, rules: set, ledger: l, ent: ent}
	return g
}

// player returns a fresh id that identity knows.
func (g *guardFixture) player() uuid.UUID {
	id := uuid.New()
	g.players.known[id] = true
	return id
}

func (g *guardFixture) req(player uuid.UUID, kind, class string, after time.Duration) entitlement.CreateRequest {
	return entitlement.CreateRequest{PlayerID: player, Kind: kind, Rule: class, Source: "test", AvailableAt: g.now.Add(after)}
}

func TestClassesGuardRefusesAClassTheKindDoesNotPay(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()

	if _, err := g.create(t, g.req(player, "cheap.only", "big.prize", 0)); !errors.Is(err, entitlement.ErrClassNotAllowed) {
		t.Fatalf("expensive class on a cheap kind: err = %v, want ErrClassNotAllowed", err)
	}
	if got := g.rowCount(t); got != 0 {
		t.Fatalf("%d rows after a refused mint, want 0", got)
	}
	if _, err := g.create(t, g.req(player, "cheap.only", "match.default", 0)); err != nil {
		t.Fatalf("the listed class: %v", err)
	}
	// Absent `classes` is any declared class, as before; an undeclared one is still class_unknown.
	if _, err := g.create(t, g.req(player, "plain", "big.prize", 0)); err != nil {
		t.Fatalf("a kind with no classes list must allow any declared class: %v", err)
	}
	if _, err := g.create(t, g.req(player, "cheap.only", "no.such.class", 0)); !errors.Is(err, entitlement.ErrClassUnknown) {
		t.Fatalf("undeclared class: err = %v, want ErrClassUnknown", err)
	}
}

func TestDelayGuardBoundsAvailableAt(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()

	for name, after := range map[string]time.Duration{
		"available now (zero wait)": 0,
		"in the past":               -time.Hour,
		"just under the minimum":    time.Hour - time.Second,
		"just over the maximum":     48*time.Hour + time.Second,
		"far in the future":         24 * 365 * time.Hour,
	} {
		if _, err := g.create(t, g.req(player, "waits", "match.default", after)); !errors.Is(err, entitlement.ErrOutOfRange) {
			t.Errorf("%s: err = %v, want ErrOutOfRange", name, err)
		}
	}
	// A request that sends no available_at means "now", which a kind with a minimum delay refuses.
	zero := g.req(player, "waits", "match.default", 0)
	zero.AvailableAt = time.Time{}
	if _, err := g.create(t, zero); !errors.Is(err, entitlement.ErrOutOfRange) {
		t.Errorf("no available_at: err = %v, want ErrOutOfRange", err)
	}
	if got := g.rowCount(t); got != 0 {
		t.Fatalf("%d rows after refused mints, want 0", got)
	}
	for _, after := range []time.Duration{time.Hour, 24 * time.Hour, 48 * time.Hour} {
		if _, err := g.create(t, g.req(player, "waits", "match.default", after)); err != nil {
			t.Errorf("wait %s is inside the bounds: %v", after, err)
		}
	}
	// A kind with no delay still accepts the past, which is what existing callers rely on.
	if _, err := g.create(t, g.req(player, "plain", "match.default", -time.Hour)); err != nil {
		t.Errorf("an unguarded kind refused a past available_at: %v", err)
	}
}

// A retry is the same mint, so a window that has moved on must not turn it into a refusal.
func TestDelayGuardDoesNotRefuseAReplay(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()
	req := g.req(player, "waits", "match.default", time.Hour)
	req.Key = "retry-me"
	first := g.mustCreate(t, req)

	g.now = g.now.Add(30 * time.Minute) // the same absolute available_at is now 30m away
	again, err := g.create(t, req)
	if err != nil {
		t.Fatalf("replay after the window moved: %v", err)
	}
	if again.ID != first.ID || g.rowCount(t) != 1 {
		t.Fatalf("replay minted a second row: %s vs %s, %d rows", again.ID, first.ID, g.rowCount(t))
	}
}

func TestMintLimitCountsClaimedRowsAndReplaysOnce(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()

	a := g.req(player, "limited", "match.default", 0)
	a.Key = "a"
	first := g.mustCreate(t, a)
	if again := g.mustCreate(t, a); again.ID != first.ID {
		t.Fatal("a replayed key made a second row")
	}
	// The replay did not count: one more fits.
	b := g.req(player, "limited", "match.default", 0)
	b.Key = "b"
	g.mustCreate(t, b)

	c := g.req(player, "limited", "match.default", 0)
	c.Key = "c"
	if _, err := g.create(t, c); !errors.Is(err, entitlement.ErrMintLimited) {
		t.Fatalf("third mint in the window: err = %v, want ErrMintLimited", err)
	}

	// Claiming a row frees a max_open slot, but never a mint_limit one.
	if _, err := g.ent.Claim(g.ctx, first.ID, player); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := g.create(t, c); !errors.Is(err, entitlement.ErrMintLimited) {
		t.Fatalf("mint after a claim: err = %v, want ErrMintLimited (claimed rows count)", err)
	}
	// Another player has their own allowance.
	other := g.req(uuid.New(), "limited", "match.default", 0)
	g.mustCreate(t, other)

	// Time makes room: age the first row out of the window.
	if _, err := g.db.Pool.Exec(g.ctx, `UPDATE entitlement SET created_at = now() - interval '25 hours' WHERE id = $1::uuid`, first.ID.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := g.create(t, c); err != nil {
		t.Fatalf("mint after a row left the window: %v", err)
	}
}

// Two mints racing for the last slot: exactly one wins. The advisory lock is what makes the count
// honest, so this is run many times over at once rather than twice.
func TestMintLimitConcurrentMintsAtTheLimit(t *testing.T) {
	g := newGuardFixture(t)

	for round := 0; round < 5; round++ {
		player := uuid.New()
		const racers = 8
		var ok, limited, other atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < racers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				req := g.req(player, "single", "match.default", 0)
				req.Key = "race-" + string(rune('a'+i))
				<-start
				switch _, err := g.ent.Create(g.ctx, req); {
				case err == nil:
					ok.Add(1)
				case errors.Is(err, entitlement.ErrMintLimited):
					limited.Add(1)
				default:
					other.Add(1)
					t.Errorf("unexpected error: %v", err)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if ok.Load() != 1 || limited.Load() != racers-1 {
			t.Fatalf("round %d: %d succeeded, %d limited, %d other; want exactly 1 and %d", round, ok.Load(), limited.Load(), other.Load(), racers-1)
		}
	}
}

func TestMaxOpenKeepsItsOwnError(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()
	g.mustCreate(t, g.req(player, "capped", "match.default", 0))
	if _, err := g.create(t, g.req(player, "capped", "match.default", 0)); !errors.Is(err, entitlement.ErrCap) {
		t.Fatalf("second open row: err = %v, want ErrCap", err)
	}
}

func TestMintRequiresAPlayerIdentityKnows(t *testing.T) {
	g := newGuardFixture(t)
	g.ent.WithPlayers(g.players)

	stranger := uuid.New() // never registered with the fake identity
	if _, err := g.create(t, g.req(stranger, "plain", "match.default", 0)); !errors.Is(err, entitlement.ErrPlayerNotFound) {
		t.Fatalf("unknown player: err = %v, want ErrPlayerNotFound", err)
	}
	if got := g.rowCount(t); got != 0 {
		t.Fatalf("%d rows recorded for an unknown player, want 0", got)
	}

	known := g.player()
	if _, err := g.create(t, g.req(known, "plain", "match.default", 0)); err != nil {
		t.Fatalf("known player: %v", err)
	}

	// Identity unreachable is not "no": nothing is minted, and the error says it can be retried.
	g.players.err = errors.Join(entitlement.ErrPlayersUnavailable, errors.New("connection refused"))
	if _, err := g.create(t, g.req(known, "plain", "match.default", 0)); !errors.Is(err, entitlement.ErrPlayersUnavailable) {
		t.Fatalf("identity down: err = %v, want ErrPlayersUnavailable", err)
	}
	if got := g.rowCount(t); got != 1 {
		t.Fatalf("%d rows after a mint while identity was down, want the 1 from before", got)
	}

	// A typo never costs a call to identity.
	before := g.players.calls.Load()
	if _, err := g.create(t, g.req(known, "no.such.kind", "match.default", 0)); !errors.Is(err, entitlement.ErrKindUnknown) {
		t.Fatalf("unknown kind: err = %v", err)
	}
	if g.players.calls.Load() != before {
		t.Error("an undeclared kind still asked identity about the player")
	}
}
