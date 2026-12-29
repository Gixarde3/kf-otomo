package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/gift"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

const (
	giftClasses      = `{"match.default":[{"currency":"coin","amount":100}],"gift.small":[{"currency":"coin","amount":50}],"crate.basic":[{"currency":"coin","amount":10}]}`
	giftEntitlements = `{"gift":{"player_claim":true,"classes":["gift.small"]},"crate":{"classes":["crate.basic"]}}`
)

// giftFixture is a gift store over a truncated database, with a clock the test moves.
type giftFixture struct {
	fixture
	gifts *store.Gifts
	clock *testClock
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newGiftFixture(t *testing.T) giftFixture {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	r, err := rules.LoadEnvWithEntitlements(testCurrencies, "", giftClasses, testCeilings, giftEntitlements)
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	set := func() *rules.Set { return r }
	clock := &testClock{now: time.Now().UTC().Truncate(time.Second)}
	l := store.NewLedger(db, set, nil)
	ent := store.NewEntitlements(db, set, l).WithClock(clock.Now)
	g := store.NewGifts(db, set, ent, l).WithClock(clock.Now)
	return giftFixture{fixture: fixture{db: db, ctx: ctx, rules: r, ledger: l, ent: ent}, gifts: g, clock: clock}
}

func (f giftFixture) campaign(t *testing.T, req gift.CampaignRequest) gift.Campaign {
	t.Helper()
	if req.Title == "" {
		req.Title = "Sorry for the wait"
	}
	if req.Kind == "" {
		req.Kind = "gift"
	}
	if req.Class == "" {
		req.Class = "gift.small"
	}
	if req.Audience == "" {
		req.Audience = gift.AudienceAll
	}
	if req.EndsAt.IsZero() {
		req.EndsAt = f.clock.Now().Add(72 * time.Hour)
	}
	if req.Reason == "" {
		req.Reason = "maintenance ran long"
	}
	if req.Key == "" {
		req.Key = "c-" + uuid.New().String()
	}
	if req.Actor == "" {
		req.Actor = "ops@example"
	}
	c, replayed, err := f.gifts.CreateCampaign(f.ctx, req)
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	if replayed {
		t.Fatalf("a new key answered replayed")
	}
	return c
}

func (f giftFixture) box(t *testing.T, player uuid.UUID) []gift.Gift {
	t.Helper()
	gifts, problems, err := f.gifts.Box(f.ctx, player)
	if err != nil {
		t.Fatalf("box: %v", err)
	}
	if len(problems) > 0 {
		t.Fatalf("delivery problems: %v", problems[0].Err)
	}
	return gifts
}

// TestCampaignToEveryoneDeliversOncePerPlayer: a campaign for everyone reaches each player the
// first time they read their box, once, however many reads race, and the gift says what the
// campaign said and pays what the class pays.
func TestCampaignToEveryoneDeliversOncePerPlayer(t *testing.T) {
	f := newGiftFixture(t)
	c := f.campaign(t, gift.CampaignRequest{Title: "Maintenance thank-you", Message: "Thanks for waiting!"})
	if c.Status != gift.StatusOpen || c.Delivered != 0 {
		t.Fatalf("new campaign = %s, delivered %d; want open, 0", c.Status, c.Delivered)
	}

	player := uuid.New()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := f.gifts.Box(f.ctx, player); err != nil {
				t.Errorf("concurrent box: %v", err)
			}
		}()
	}
	wg.Wait()

	gifts := f.box(t, player)
	if len(gifts) != 1 {
		t.Fatalf("box holds %d gifts, want 1", len(gifts))
	}
	g := gifts[0]
	if g.Title != "Maintenance thank-you" || g.Message != "Thanks for waiting!" || g.Class != "gift.small" {
		t.Errorf("gift = %+v", g)
	}
	if len(g.Contents) != 1 || g.Contents[0].Currency != "coin" || g.Contents[0].Amount != 50 {
		t.Errorf("contents = %+v, want 50 coin", g.Contents)
	}
	if g.ExpiresAt == nil || !g.ExpiresAt.Equal(c.EndsAt) {
		t.Errorf("expires_at = %v, want the campaign's end %v", g.ExpiresAt, c.EndsAt)
	}
	if g.CampaignID == nil || *g.CampaignID != c.ID {
		t.Errorf("campaign_id = %v, want %s", g.CampaignID, c.ID)
	}

	other := uuid.New()
	if n := len(f.box(t, other)); n != 1 {
		t.Errorf("a second player's box holds %d, want 1", n)
	}
	read, err := f.gifts.Campaign(f.ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if read.Delivered != 2 || read.Opened != 0 {
		t.Errorf("counts = delivered %d opened %d, want 2 and 0", read.Delivered, read.Opened)
	}
}

// TestOpenPaysOnceAndReplaysTheContents: opening pays the class once; a second open answers the same
// payment with applied = false and moves nothing.
func TestOpenPaysOnceAndReplaysTheContents(t *testing.T) {
	f := newGiftFixture(t)
	c := f.campaign(t, gift.CampaignRequest{})
	player := uuid.New()
	g := f.box(t, player)[0]

	first, err := f.gifts.Open(f.ctx, g.ID, player)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if !first.Applied || first.Gift.OpenedAt == nil {
		t.Fatalf("first open = applied %v opened %v, want true and set", first.Applied, first.Gift.OpenedAt)
	}
	if got := f.wallet(t, player); got != 50 {
		t.Fatalf("wallet = %d, want 50", got)
	}
	again, err := f.gifts.Open(f.ctx, g.ID, player)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	if again.Applied {
		t.Errorf("second open applied again")
	}
	if len(again.Balances) != len(first.Balances) || again.Balances[0].Balance != 50 {
		t.Errorf("replayed balances = %+v, want the first open's %+v", again.Balances, first.Balances)
	}
	if got := f.wallet(t, player); got != 50 {
		t.Errorf("wallet after a second open = %d, want 50", got)
	}
	if n := len(f.box(t, player)); n != 0 {
		t.Errorf("an opened gift is still in the box (%d)", n)
	}
	read, _ := f.gifts.Campaign(f.ctx, c.ID)
	if read.Opened != 1 {
		t.Errorf("opened = %d, want 1", read.Opened)
	}
}

// TestOpenIsTheOwnersAndTheKindsOnly: another player's gift, and a row of a kind the player does not
// open, are both "not found" to the player.
func TestOpenIsTheOwnersAndTheKindsOnly(t *testing.T) {
	f := newGiftFixture(t)
	f.campaign(t, gift.CampaignRequest{})
	owner, thief := uuid.New(), uuid.New()
	g := f.box(t, owner)[0]
	if _, err := f.gifts.Open(f.ctx, g.ID, thief); !errors.Is(err, entitlement.ErrNotFound) {
		t.Errorf("another player's open = %v, want not found", err)
	}
	crate := f.mustCreate(t, entitlement.CreateRequest{PlayerID: owner, Kind: "crate", Rule: "crate.basic"})
	if _, err := f.gifts.Open(f.ctx, crate.ID, owner); !errors.Is(err, entitlement.ErrNotFound) {
		t.Errorf("opening a server-claimed kind = %v, want not found", err)
	}
	for _, listed := range f.box(t, owner) {
		if listed.ID == crate.ID {
			t.Errorf("the box lists a row the player cannot open")
		}
	}
	if got := f.wallet(t, owner); got != 0 {
		t.Errorf("wallet = %d, want 0", got)
	}
}

// TestNamedAudienceReachesOnlyItsPlayers: a campaign for a list reaches the listed players and no one
// else, and an unknown id refuses the whole campaign with the ids named.
func TestNamedAudienceReachesOnlyItsPlayers(t *testing.T) {
	f := newGiftFixture(t)
	named, stranger, ghost := uuid.New(), uuid.New(), uuid.New()
	f.gifts.WithPlayers(knownPlayers{named: true, stranger: true})

	_, _, err := f.gifts.CreateCampaign(f.ctx, gift.CampaignRequest{
		Title: "For you", Kind: "gift", Class: "gift.small", Audience: gift.AudiencePlayers,
		PlayerIDs: []uuid.UUID{named, ghost}, EndsAt: f.clock.Now().Add(time.Hour),
		Reason: "support ticket", Key: "k-ghost", Actor: "ops",
	})
	var unknown *gift.UnknownPlayersError
	if !errors.As(err, &unknown) || len(unknown.IDs) != 1 || unknown.IDs[0] != ghost {
		t.Fatalf("a list with an unknown id = %v, want unknown players [%s]", err, ghost)
	}
	if list, _ := f.gifts.Campaigns(f.ctx, true, 10); len(list) != 0 {
		t.Fatalf("a refused campaign was stored")
	}

	c := f.campaign(t, gift.CampaignRequest{Audience: gift.AudiencePlayers, PlayerIDs: []uuid.UUID{named}})
	if c.Recipients != 1 {
		t.Errorf("recipients = %d, want 1", c.Recipients)
	}
	if n := len(f.box(t, named)); n != 1 {
		t.Errorf("the named player's box holds %d, want 1", n)
	}
	if n := len(f.box(t, stranger)); n != 0 {
		t.Errorf("a player the campaign does not name received it (%d)", n)
	}
	ids, err := f.gifts.Recipients(f.ctx, c.ID, 0)
	if err != nil || len(ids) != 1 || ids[0] != named {
		t.Errorf("recipients = %v, %v", ids, err)
	}
}

type knownPlayers map[uuid.UUID]bool

func (k knownPlayers) CheckPlayer(_ context.Context, id uuid.UUID) error {
	if k[id] {
		return nil
	}
	return entitlement.ErrPlayerNotFound
}

// TestWindowDecidesDelivery: a scheduled campaign waits for its start, an ended one reaches nobody
// new, and a delivered gift leaves the box when it expires and can no longer be opened.
func TestWindowDecidesDelivery(t *testing.T) {
	f := newGiftFixture(t)
	now := f.clock.Now()
	scheduled := f.campaign(t, gift.CampaignRequest{StartsAt: now.Add(time.Hour), EndsAt: now.Add(3 * time.Hour)})
	if scheduled.Status != gift.StatusScheduled {
		t.Fatalf("status = %s, want scheduled", scheduled.Status)
	}
	early, late := uuid.New(), uuid.New()
	if n := len(f.box(t, early)); n != 0 {
		t.Fatalf("delivered before its start (%d)", n)
	}
	f.clock.Advance(90 * time.Minute)
	gifts := f.box(t, early)
	if len(gifts) != 1 {
		t.Fatalf("not delivered once open (%d)", len(gifts))
	}
	f.clock.Advance(2 * time.Hour) // past the end
	if n := len(f.box(t, early)); n != 0 {
		t.Errorf("an expired gift is still listed (%d)", n)
	}
	if _, err := f.gifts.Open(f.ctx, gifts[0].ID, early); !errors.Is(err, entitlement.ErrExpired) {
		t.Errorf("opening an expired gift = %v, want expired", err)
	}
	if n := len(f.box(t, late)); n != 0 {
		t.Errorf("an ended campaign reached a new player (%d)", n)
	}
	read, _ := f.gifts.Campaign(f.ctx, scheduled.ID)
	if read.Status != gift.StatusEnded {
		t.Errorf("status = %s, want ended", read.Status)
	}
}

// TestCancelWithdrawsUnopenedGifts: a cancelled campaign reaches no one else and takes back what was
// not opened; what was opened stays paid.
func TestCancelWithdrawsUnopenedGifts(t *testing.T) {
	f := newGiftFixture(t)
	c := f.campaign(t, gift.CampaignRequest{})
	opener, waiter, late := uuid.New(), uuid.New(), uuid.New()
	g := f.box(t, opener)[0]
	if _, err := f.gifts.Open(f.ctx, g.ID, opener); err != nil {
		t.Fatal(err)
	}
	waiting := f.box(t, waiter)[0]

	f.clock.Advance(time.Minute)
	cancelled, err := f.gifts.CancelCampaign(f.ctx, c.ID, "ops", "wrong class")
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if cancelled.Status != gift.StatusCancelled || cancelled.Opened != 1 || cancelled.Withdrawn != 1 || cancelled.Delivered != 2 {
		t.Errorf("after cancel = %s delivered %d opened %d withdrawn %d; want cancelled 2 1 1",
			cancelled.Status, cancelled.Delivered, cancelled.Opened, cancelled.Withdrawn)
	}
	if n := len(f.box(t, waiter)); n != 0 {
		t.Errorf("a withdrawn gift is still listed")
	}
	if _, err := f.gifts.Open(f.ctx, waiting.ID, waiter); !errors.Is(err, entitlement.ErrExpired) {
		t.Errorf("opening a withdrawn gift = %v, want expired", err)
	}
	if n := len(f.box(t, late)); n != 0 {
		t.Errorf("a cancelled campaign reached a new player")
	}
	if got := f.wallet(t, opener); got != 50 {
		t.Errorf("the opener's wallet = %d, want 50 kept", got)
	}
	if _, err := f.gifts.CancelCampaign(f.ctx, c.ID, "ops", "again"); !errors.Is(err, gift.ErrAlreadyCancelled) {
		t.Errorf("second cancel = %v, want already cancelled", err)
	}
	if open, _ := f.gifts.Campaigns(f.ctx, false, 10); len(open) != 0 {
		t.Errorf("a cancelled campaign is listed as current")
	}
}

// TestCampaignRefusals: a kind players cannot open, a class the kind does not pay, a reused key, and
// malformed requests are refused before anything is stored; a retried key answers its campaign.
func TestCampaignRefusals(t *testing.T) {
	f := newGiftFixture(t)
	base := gift.CampaignRequest{Title: "T", Kind: "gift", Class: "gift.small", Audience: gift.AudienceAll,
		EndsAt: f.clock.Now().Add(time.Hour), Reason: "r", Key: "k-1", Actor: "ops"}
	refused := func(name string, mutate func(*gift.CampaignRequest), want error) {
		t.Helper()
		req := base
		req.Key = "k-" + name
		mutate(&req)
		if _, _, err := f.gifts.CreateCampaign(f.ctx, req); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", name, err, want)
		}
	}
	refused("crate", func(r *gift.CampaignRequest) { r.Kind, r.Class = "crate", "crate.basic" }, gift.ErrKindNotGift)
	refused("class", func(r *gift.CampaignRequest) { r.Class = "match.default" }, entitlement.ErrClassNotAllowed)
	refused("unknown-kind", func(r *gift.CampaignRequest) { r.Kind = "nope" }, entitlement.ErrKindUnknown)
	refused("no-reason", func(r *gift.CampaignRequest) { r.Reason = " " }, gift.ErrInvalidRequest)
	refused("past", func(r *gift.CampaignRequest) { r.EndsAt = f.clock.Now().Add(-time.Minute) }, gift.ErrInvalidRequest)
	refused("too-long", func(r *gift.CampaignRequest) { r.EndsAt = f.clock.Now().Add(gift.MaxWindow + time.Hour) }, gift.ErrInvalidRequest)
	refused("all-with-ids", func(r *gift.CampaignRequest) { r.PlayerIDs = []uuid.UUID{uuid.New()} }, gift.ErrInvalidRequest)
	refused("dup", func(r *gift.CampaignRequest) {
		p := uuid.New()
		r.Audience, r.PlayerIDs = gift.AudiencePlayers, []uuid.UUID{p, p}
	}, gift.ErrInvalidRequest)
	refused("title-newline", func(r *gift.CampaignRequest) { r.Title = "a\nb" }, gift.ErrInvalidRequest)

	first, replayed, err := f.gifts.CreateCampaign(f.ctx, base)
	if err != nil || replayed {
		t.Fatalf("create = %v, replayed %v", err, replayed)
	}
	again, replayed, err := f.gifts.CreateCampaign(f.ctx, base)
	if err != nil || !replayed || again.ID != first.ID {
		t.Errorf("retry = %v, replayed %v, id %s want %s", err, replayed, again.ID, first.ID)
	}
	other := base
	other.Title = "Different"
	if _, _, err := f.gifts.CreateCampaign(f.ctx, other); !errors.Is(err, gift.ErrKeyReused) {
		t.Errorf("a different campaign under a used key = %v, want key reused", err)
	}
	if list, _ := f.gifts.Campaigns(f.ctx, true, 10); len(list) != 1 {
		t.Errorf("%d campaigns stored, want 1", len(list))
	}
}

// TestBoxDeliveryWaitsWhenTheKindIsGone: a release that drops the campaign's kind does not break the
// box; the campaign is reported and waits.
func TestBoxDeliveryWaitsWhenTheKindIsGone(t *testing.T) {
	f := newGiftFixture(t)
	f.campaign(t, gift.CampaignRequest{})
	bare, err := rules.LoadEnvWithEntitlements(testCurrencies, "", testClasses, testCeilings, testEntitlements)
	if err != nil {
		t.Fatal(err)
	}
	set := func() *rules.Set { return bare }
	ent := store.NewEntitlements(f.db, set, f.ledger).WithClock(f.clock.Now)
	g := store.NewGifts(f.db, set, ent, f.ledger).WithClock(f.clock.Now)
	gifts, problems, err := g.Box(f.ctx, uuid.New())
	if err != nil {
		t.Fatalf("box: %v", err)
	}
	if len(gifts) != 0 || len(problems) != 1 || !errors.Is(problems[0].Err, entitlement.ErrKindUnknown) {
		t.Errorf("gifts %d problems %v; want 0 and one kind_unknown", len(gifts), problems)
	}
}

// TestGiftOptionsListsGiftKinds: the campaign form's menu is the gift kinds and their classes.
func TestGiftOptionsListsGiftKinds(t *testing.T) {
	f := newGiftFixture(t)
	opts := f.gifts.Options()
	if len(opts) != 1 || opts[0].Kind != "gift" || len(opts[0].Classes) != 1 || opts[0].Classes[0].Class != "gift.small" {
		t.Fatalf("options = %+v", opts)
	}
	if c := opts[0].Classes[0].Contents; len(c) != 1 || c[0].Amount != 50 {
		t.Errorf("contents = %+v", c)
	}
}

// TestEraseRemovesTheRecipientRow: a player erased leaves no campaign that names them.
func TestEraseRemovesTheRecipientRow(t *testing.T) {
	f := newGiftFixture(t)
	player := uuid.New()
	f.campaign(t, gift.CampaignRequest{Audience: gift.AudiencePlayers, PlayerIDs: []uuid.UUID{player}})
	f.box(t, player)
	if _, err := f.db.EraseSubject(f.ctx, player); err != nil {
		t.Fatalf("erase: %v", err)
	}
	var n int
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*)::int FROM gift_campaign_recipient WHERE player_id = $1::uuid`,
		player.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d recipient rows survive the erase", n)
	}
}

// agedPlayers knows every player and when each account was made.
type agedPlayers map[uuid.UUID]time.Time

func (a agedPlayers) CheckPlayer(context.Context, uuid.UUID) error { return nil }

func (a agedPlayers) CreatedAt(_ context.Context, id uuid.UUID) (time.Time, error) {
	if at, ok := a[id]; ok {
		return at, nil
	}
	return time.Time{}, entitlement.ErrPlayersUnavailable
}

// TestExistingPlayersOnlyKeepsNewAccountsOut: an "all" campaign for existing players reaches an
// account made before it started and not one made after, and an account whose age cannot be asked
// waits instead of being paid.
func TestExistingPlayersOnlyKeepsNewAccountsOut(t *testing.T) {
	f := newGiftFixture(t)
	now := f.clock.Now()
	veteran, newcomer, unknown := uuid.New(), uuid.New(), uuid.New()
	f.gifts.WithPlayers(agedPlayers{veteran: now.Add(-48 * time.Hour), newcomer: now.Add(time.Minute)})
	c := f.campaign(t, gift.CampaignRequest{ExistingOnly: true})
	if c.EligibleBefore == nil || !c.EligibleBefore.Equal(c.StartsAt) {
		t.Fatalf("eligible_before = %v, want the start %v", c.EligibleBefore, c.StartsAt)
	}
	if n := len(f.box(t, veteran)); n != 1 {
		t.Errorf("an existing player's box holds %d, want 1", n)
	}
	if n := len(f.box(t, newcomer)); n != 0 {
		t.Errorf("a new account received an existing-players gift")
	}
	gifts, problems, err := f.gifts.Box(f.ctx, unknown)
	if err != nil || len(gifts) != 0 || len(problems) != 1 || !errors.Is(problems[0].Err, gift.ErrPlayerAgeUnknown) {
		t.Errorf("an unknown age = %d gifts, %v, %v; want none and one age-unknown problem", len(gifts), problems, err)
	}
	if _, _, err := f.gifts.CreateCampaign(f.ctx, gift.CampaignRequest{Title: "x", Kind: "gift", Class: "gift.small",
		Audience: gift.AudiencePlayers, PlayerIDs: []uuid.UUID{veteran}, ExistingOnly: true, EndsAt: now.Add(time.Hour),
		Reason: "r", Key: "k-x", Actor: "ops"}); !errors.Is(err, gift.ErrInvalidRequest) {
		t.Errorf("existing-only on a named list = %v, want invalid", err)
	}
}

// TestReopenNeverPaysAgain: an opened gift whose stored payment has been swept by retention answers
// opened with nothing paid, rather than running the grant again.
func TestReopenNeverPaysAgain(t *testing.T) {
	f := newGiftFixture(t)
	f.campaign(t, gift.CampaignRequest{})
	player := uuid.New()
	g := f.box(t, player)[0]
	if _, err := f.gifts.Open(f.ctx, g.ID, player); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Pool.Exec(f.ctx, `DELETE FROM idempotency WHERE player_id = $1::uuid`, player.String()); err != nil {
		t.Fatal(err)
	}
	again, err := f.gifts.Open(f.ctx, g.ID, player)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if again.Applied || again.Gift.OpenedAt == nil {
		t.Errorf("reopen = applied %v opened %v", again.Applied, again.Gift.OpenedAt)
	}
	if got := f.wallet(t, player); got != 50 {
		t.Errorf("wallet after a reopen with the key swept = %d, want 50", got)
	}
}

// TestRetryWithAChangedFormIsRefused: the same key with a corrected window is not answered with the
// first campaign.
func TestRetryWithAChangedFormIsRefused(t *testing.T) {
	f := newGiftFixture(t)
	req := gift.CampaignRequest{Title: "T", Kind: "gift", Class: "gift.small", Audience: gift.AudienceAll,
		EndsAt: f.clock.Now().Add(time.Hour), Reason: "r", Key: "k-form", Actor: "ops"}
	if _, _, err := f.gifts.CreateCampaign(f.ctx, req); err != nil {
		t.Fatal(err)
	}
	req.EndsAt = req.EndsAt.Add(time.Hour)
	if _, _, err := f.gifts.CreateCampaign(f.ctx, req); !errors.Is(err, gift.ErrKeyReused) {
		t.Errorf("a changed window under the same key = %v, want key reused", err)
	}
}
