package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/gift"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// Gifts is the gift box and the gift campaigns behind it.
//
// It owns no value path. A gift is an entitlement row, minted by mintTx (so a kind's guards hold
// for a campaign as they do for every other mint) and opened by Entitlements.Claim (so it pays once,
// through the ledger, under the entitlement's own key). What this type adds is the campaign row,
// the delivery of a campaign into one player's box when that player reads it, and the player's
// right to open a row whose kind says they may.
type Gifts struct {
	db      *DB
	rules   func() *rules.Set
	ent     *Entitlements
	ledger  *Ledger
	players entitlement.PlayerChecker
	ages    gift.PlayerCreation
	born    sync.Map // player id -> time.Time: when the account was made, which never changes
	now     func() time.Time
}

// NewGifts returns the gift store over the entitlement store it delivers into and claims through.
func NewGifts(db *DB, r func() *rules.Set, ent *Entitlements, l *Ledger) *Gifts {
	return &Gifts{db: db, rules: r, ent: ent, ledger: l, now: time.Now}
}

// WithPlayers makes a campaign with a named audience ask identity about every id before it is
// stored. The service's start-up wires it; without it the ids are trusted (tests).
func (g *Gifts) WithPlayers(p entitlement.PlayerChecker) *Gifts {
	g.players = p
	if ages, ok := p.(gift.PlayerCreation); ok {
		g.ages = ages
	}
	return g
}

// createdAt is when the player's account was made, asked once per process and player.
func (g *Gifts) createdAt(ctx context.Context, playerID uuid.UUID) (time.Time, error) {
	if v, ok := g.born.Load(playerID); ok {
		return v.(time.Time), nil
	}
	if g.ages == nil {
		return time.Time{}, fmt.Errorf("%w: no identity client", gift.ErrPlayerAgeUnknown)
	}
	at, err := g.ages.CreatedAt(ctx, playerID)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %v", gift.ErrPlayerAgeUnknown, err)
	}
	g.born.Store(playerID, at)
	return at, nil
}

// WithClock replaces the clock the windows are judged by. Tests only; the entitlement store it
// claims through keeps its own clock, which a test sets to the same function.
func (g *Gifts) WithClock(f func() time.Time) *Gifts {
	if f != nil {
		g.now = f
	}
	return g
}

func (g *Gifts) ruleSet() *rules.Set {
	if g == nil || g.rules == nil {
		return nil
	}
	return g.rules()
}

// giftMeta is what a delivered gift's meta holds: the campaign's words, copied at delivery so a
// row reads the same whatever happens to the campaign later. A game server minting a gift of its
// own may write the same two keys.
type giftMeta struct {
	Title   string `json:"title"`
	Message string `json:"message,omitempty"`
}

// Box delivers every open campaign the player is in the audience of and has not yet received, then
// answers the player's unopened, unexpired gifts, newest first.
//
// Delivery never fails the read. A campaign that cannot be minted for this player now (the kind's
// cap is full, or the rules no longer declare its kind or class) is reported in the second result
// and tried again on the next read; the player sees what they already have.
func (g *Gifts) Box(ctx context.Context, playerID uuid.UUID) ([]gift.Gift, []gift.DeliveryProblem, error) {
	if playerID == uuid.Nil() {
		return nil, nil, fmt.Errorf("%w: player_id is required", entitlement.ErrInvalidRequest)
	}
	problems, err := g.deliver(ctx, playerID)
	if err != nil {
		return nil, nil, err
	}
	gifts, err := g.list(ctx, playerID)
	if err != nil {
		return nil, problems, err
	}
	return gifts, problems, nil
}

// openCampaign is the part of a campaign delivery needs.
type openCampaign struct {
	id      uuid.UUID
	kind    string
	rule    string
	title   string
	message string
	endsAt  time.Time
	// eligible is the account age limit of an existing-players-only campaign, nil for none.
	eligible *time.Time
}

// deliver mints the player's gift for each open campaign they have not received. Each mint is its
// own short transaction: one campaign's refusal must not undo another's delivery.
func (g *Gifts) deliver(ctx context.Context, playerID uuid.UUID) ([]gift.DeliveryProblem, error) {
	now := g.now().UTC()
	rows, err := g.db.Pool.Query(ctx, `
		SELECT c.id::text, c.kind, c.rule, c.title, c.message, c.ends_at, c.eligible_before
		FROM gift_campaign c
		WHERE c.cancelled_at IS NULL AND c.starts_at <= $2 AND c.ends_at > $2
		  AND (c.audience = 'all' OR EXISTS (
		        SELECT 1 FROM gift_campaign_recipient r WHERE r.campaign_id = c.id AND r.player_id = $1::uuid))
		  AND NOT EXISTS (
		        SELECT 1 FROM entitlement e WHERE e.player_id = $1::uuid AND e.idempotency = 'gift:' || c.id::text)
		ORDER BY c.starts_at, c.id
		LIMIT $3`, playerID.String(), now, gift.MaxBoxRows)
	if err != nil {
		return nil, fmt.Errorf("read open campaigns: %w", err)
	}
	var pending []openCampaign
	for rows.Next() {
		var c openCampaign
		var id string
		if err := rows.Scan(&id, &c.kind, &c.rule, &c.title, &c.message, &c.endsAt, &c.eligible); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan open campaign: %w", err)
		}
		if c.id, err = uuid.Parse(id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("parse campaign id %q: %w", id, err)
		}
		pending = append(pending, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read open campaigns: %w", err)
	}

	set := g.ruleSet()
	var problems []gift.DeliveryProblem
	for _, c := range pending {
		if c.eligible != nil {
			born, err := g.createdAt(ctx, playerID)
			if err != nil {
				// Not knowing is not a yes: the campaign waits for the next read.
				problems = append(problems, gift.DeliveryProblem{CampaignID: c.id, Err: err})
				continue
			}
			if !born.Before(*c.eligible) {
				continue // the account is newer than the campaign: not in its audience
			}
		}
		if err := g.deliverOne(ctx, set, now, playerID, c); err != nil {
			if isRefusal(err) {
				problems = append(problems, gift.DeliveryProblem{CampaignID: c.id, Err: err})
				continue
			}
			return problems, err
		}
	}
	return problems, nil
}

// isRefusal tells a guard's answer (the campaign waits) from a fault (the read fails).
func isRefusal(err error) bool {
	for _, sentinel := range []error{entitlement.ErrKindUnknown, entitlement.ErrClassUnknown, entitlement.ErrClassNotAllowed,
		entitlement.ErrCap, entitlement.ErrMintLimited, entitlement.ErrOutOfRange, entitlement.ErrKeyReused,
		entitlement.ErrInvalidRequest, gift.ErrKindNotGift, gift.ErrPlayerAgeUnknown} {
		if errors.Is(err, sentinel) {
			return true
		}
	}
	return false
}

func (g *Gifts) deliverOne(ctx context.Context, set *rules.Set, now time.Time, playerID uuid.UUID, c openCampaign) error {
	if kind, ok := set.EntitlementKind(c.kind); ok && !kind.PlayerClaim {
		// The kind stopped being a gift kind after the campaign was made. Minting it would put a
		// row in the player's list that their gift box cannot show and they cannot open.
		return fmt.Errorf("%w: %q", gift.ErrKindNotGift, c.kind)
	}
	meta, err := json.Marshal(giftMeta{Title: c.title, Message: c.message})
	if err != nil {
		return fmt.Errorf("encode gift meta: %w", err)
	}
	tx, err := g.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The campaign is read again under a share lock: a cancel holds the row FOR UPDATE while it
	// withdraws the unopened gifts, so a delivery racing it either waits and then sees it cancelled,
	// or commits first and is withdrawn by it. Without this a gift minted after the cancel's withdraw
	// would survive the cancel.
	var stillOpen bool
	if err := tx.QueryRow(ctx, `SELECT cancelled_at IS NULL AND ends_at > $2 FROM gift_campaign WHERE id = $1::uuid FOR SHARE`,
		c.id.String(), now).Scan(&stillOpen); err != nil {
		return fmt.Errorf("recheck campaign: %w", err)
	}
	if !stillOpen {
		return nil
	}
	if _, err := mintTx(ctx, tx, set, now, entitlement.CreateRequest{
		PlayerID:    playerID,
		Kind:        c.kind,
		Rule:        c.rule,
		Source:      "campaign:" + c.id.String(),
		AvailableAt: now,
		Meta:        meta,
		Key:         gift.Key(c.id),
		ExpiresAt:   c.endsAt,
		CampaignID:  c.id,
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// list answers the player's unopened, unexpired gifts: open rows of a kind that declares
// player_claim.
func (g *Gifts) list(ctx context.Context, playerID uuid.UUID) ([]gift.Gift, error) {
	set := g.ruleSet()
	kinds := giftKinds(set)
	out := make([]gift.Gift, 0, 4)
	if len(kinds) == 0 {
		return out, nil
	}
	rows, err := g.db.Pool.Query(ctx, `
		SELECT `+entitlementColumns+`
		FROM entitlement
		WHERE player_id = $1::uuid AND claimed_at IS NULL AND kind = ANY($2::text[])
		  AND (expires_at IS NULL OR expires_at > $3)
		ORDER BY created_at DESC, id DESC
		LIMIT $4`, playerID.String(), kinds, g.now().UTC(), gift.MaxBoxRows)
	if err != nil {
		return nil, fmt.Errorf("read gifts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		row, err := scanEntitlement(rows)
		if err != nil {
			return nil, fmt.Errorf("scan gift: %w", err)
		}
		out = append(out, giftOf(set, row))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read gifts: %w", err)
	}
	return out, nil
}

// giftKinds is the declared kinds the player opens themselves.
func giftKinds(set *rules.Set) []string {
	var kinds []string
	for _, k := range set.EntitlementKinds() {
		if kind, ok := set.EntitlementKind(k); ok && kind.PlayerClaim {
			kinds = append(kinds, k)
		}
	}
	return kinds
}

// giftOf renders one row for the player. The contents are the class as configured now, which is
// what opening it would pay; a class that has left the rules shows no contents (and its open is
// refused as class_unknown, leaving the row owed).
func giftOf(set *rules.Set, row entitlement.Entitlement) gift.Gift {
	var meta giftMeta
	_ = json.Unmarshal(row.Meta, &meta) // a row minted by a game server may carry any document
	contents := []rules.Granted{}
	if class, ok := set.Class(row.Rule); ok {
		contents = class.Grants
	}
	return gift.Gift{
		ID: row.ID, Title: meta.Title, Message: meta.Message, Kind: row.Kind, Class: row.Rule,
		Contents: contents, AvailableAt: row.AvailableAt, ExpiresAt: row.ExpiresAt, CreatedAt: row.CreatedAt,
		OpenedAt: row.ClaimedAt, CampaignID: row.CampaignID,
	}
}

// Open opens one of the player's gifts: the claim pays the row's class through the ledger, once.
//
// A gift already opened answers 200 with what the first open paid, replayed from the ledger's own
// record under the same key, so a client that lost the answer (or a second device) can show the
// contents again without a second payment and without telling "opened" apart from "opened twice".
// A row of a kind the player may not open is answered as not found, like another player's row.
func (g *Gifts) Open(ctx context.Context, id, playerID uuid.UUID) (gift.OpenResult, error) {
	if id == uuid.Nil() || playerID == uuid.Nil() {
		return gift.OpenResult{}, fmt.Errorf("%w: id and player_id are required", entitlement.ErrInvalidRequest)
	}
	set := g.ruleSet()
	row, err := scanEntitlement(g.db.Pool.QueryRow(ctx,
		`SELECT `+entitlementColumns+` FROM entitlement WHERE id = $1::uuid`, id.String()))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return gift.OpenResult{}, fmt.Errorf("%w: %s", entitlement.ErrNotFound, id)
	case err != nil:
		return gift.OpenResult{}, fmt.Errorf("read gift: %w", err)
	}
	if row.PlayerID != playerID {
		return gift.OpenResult{}, fmt.Errorf("%w: %s", entitlement.ErrNotFound, id)
	}
	if kind, ok := set.EntitlementKind(row.Kind); !ok || !kind.PlayerClaim {
		return gift.OpenResult{}, fmt.Errorf("%w: %s (%w)", entitlement.ErrNotFound, id, entitlement.ErrNotPlayerClaimable)
	}

	if row.ClaimedAt != nil {
		return g.replayOpen(ctx, set, row)
	}

	claim, err := g.ent.Claim(ctx, id, playerID)
	if errors.Is(err, entitlement.ErrClaimed) {
		// Opened by a concurrent call between the read and the claim: answer as the replay does.
		return g.Open(ctx, id, playerID)
	}
	if err != nil {
		return gift.OpenResult{}, err
	}
	opened := g.now().UTC()
	row.ClaimedAt = &opened
	return openResult(giftOf(set, row), claim, claim.Applied), nil
}

// replayOpen answers an already-opened gift with what its open paid, read from the ledger's
// stored result for the payout key. It never calls the grant path: the idempotency row is swept
// by retention long before a claimed entitlement is, and a grant whose key row is gone would pay
// again. With the stored result gone the answer is the gift, opened, and an empty payment.
func (g *Gifts) replayOpen(ctx context.Context, set *rules.Set, row entitlement.Entitlement) (gift.OpenResult, error) {
	var raw []byte
	err := g.db.Pool.QueryRow(ctx, `SELECT result FROM idempotency WHERE player_id = $1::uuid AND key = $2`,
		row.PlayerID.String(), payoutKey(row.ID)).Scan(&raw)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return openResult(giftOf(set, row), entitlement.ClaimResult{Balances: []ledger.Balance{}}, false), nil
	case err != nil:
		return gift.OpenResult{}, fmt.Errorf("read the stored payment: %w", err)
	}
	var res ledger.Result
	if err := json.Unmarshal(raw, &res); err != nil {
		return gift.OpenResult{}, fmt.Errorf("decode the stored payment: %w", err)
	}
	res.Replayed = true
	return openResult(giftOf(set, row), entitlement.ClaimResultOf(res), false), nil
}

func openResult(view gift.Gift, claim entitlement.ClaimResult, applied bool) gift.OpenResult {
	items := claim.Items
	if items == nil {
		items = []ledger.ItemMove{}
	}
	return gift.OpenResult{Gift: view, Applied: applied, Balances: claim.Balances, Items: items,
		Duplicates: claim.Duplicates, Instances: claim.Instances}
}

// CreateCampaign stores one campaign, and for a named audience its recipients, in one transaction.
//
// The kind must be a declared gift kind and the class one it may pay, both checked now against the
// rules in force (and again at every delivery, because a release can change them). A named
// audience is checked against identity first, outside the transaction, and an unknown id refuses
// the whole campaign with the list of ids, because a support list with a typo in it is a player who
// silently gets nothing.
//
// A repeated key answers the campaign it already made, with replayed = true, provided it is the
// same campaign (kind, class, audience and title); a different one is refused.
func (g *Gifts) CreateCampaign(ctx context.Context, req gift.CampaignRequest) (gift.Campaign, bool, error) {
	now := g.now().UTC()
	explicitStart := !req.StartsAt.IsZero()
	req.Normalise(now)
	if existing, found, err := g.campaignByKey(ctx, req.Key); err != nil {
		return gift.Campaign{}, false, err
	} else if found {
		if err := sameCampaign(existing, req, explicitStart); err != nil {
			return gift.Campaign{}, false, err
		}
		return existing, true, nil
	}
	if err := req.Validate(now); err != nil {
		return gift.Campaign{}, false, err
	}
	set := g.ruleSet()
	kind, declared := set.EntitlementKind(req.Kind)
	if !declared {
		return gift.Campaign{}, false, fmt.Errorf("%w: %q", entitlement.ErrKindUnknown, req.Kind)
	}
	if !kind.PlayerClaim {
		return gift.Campaign{}, false, fmt.Errorf("%w: %q does not declare player_claim, so players could not open it", gift.ErrKindNotGift, req.Kind)
	}
	if _, known := set.Class(req.Class); !known {
		return gift.Campaign{}, false, fmt.Errorf("%w: %q", entitlement.ErrClassUnknown, req.Class)
	}
	if !kind.AllowsClass(req.Class) {
		return gift.Campaign{}, false, fmt.Errorf("%w: %s does not pay %q", entitlement.ErrClassNotAllowed, req.Kind, req.Class)
	}
	if kind.Delay != nil && !kind.Delay.Allows(0) {
		// A gift is ready the moment it is delivered; a kind whose delay bounds refuse "now" would
		// refuse every delivery.
		return gift.Campaign{}, false, fmt.Errorf("%w: %s requires %s", entitlement.ErrOutOfRange, req.Kind, describeDelay(*kind.Delay))
	}
	if req.Audience == gift.AudiencePlayers {
		if err := g.checkPlayers(ctx, req.PlayerIDs); err != nil {
			return gift.Campaign{}, false, err
		}
	}

	tx, err := g.db.Pool.Begin(ctx)
	if err != nil {
		return gift.Campaign{}, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	id := uuid.New()
	var eligible *time.Time
	if req.ExistingOnly {
		at := req.StartsAt
		eligible = &at
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO gift_campaign (id, kind, rule, title, message, audience, recipients, starts_at, ends_at,
		                           reason, created_by, idempotency, eligible_before)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		ON CONFLICT (idempotency) DO NOTHING`,
		id.String(), req.Kind, req.Class, req.Title, req.Message, string(req.Audience), len(req.PlayerIDs),
		req.StartsAt, req.EndsAt, req.Reason, req.Actor, req.Key, eligible)
	if err != nil {
		return gift.Campaign{}, false, fmt.Errorf("insert campaign: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// A concurrent create with the same key won. Answer its campaign, as a retry would.
		_ = tx.Rollback(ctx)
		existing, found, err := g.campaignByKey(ctx, req.Key)
		if err != nil {
			return gift.Campaign{}, false, err
		}
		if !found {
			return gift.Campaign{}, false, fmt.Errorf("create campaign: the key %q was taken and then vanished", req.Key)
		}
		if err := sameCampaign(existing, req, explicitStart); err != nil {
			return gift.Campaign{}, false, err
		}
		return existing, true, nil
	}
	if len(req.PlayerIDs) > 0 {
		ids := make([]string, len(req.PlayerIDs))
		for i, p := range req.PlayerIDs {
			ids[i] = p.String()
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO gift_campaign_recipient (campaign_id, player_id)
			SELECT $1::uuid, p FROM unnest($2::uuid[]) AS p`, id.String(), ids); err != nil {
			return gift.Campaign{}, false, fmt.Errorf("insert recipients: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return gift.Campaign{}, false, fmt.Errorf("commit: %w", err)
	}
	c, err := g.Campaign(ctx, id)
	return c, false, err
}

// sameCampaign refuses a key that already made a different campaign. Everything a sender can
// change in the form is compared (the start only when the request names one: "now" moves), so a
// corrected list or window sent under the old key is refused rather than silently answered with
// the first campaign. A named list is compared by its size and its audience check, not id by id.
func sameCampaign(existing gift.Campaign, req gift.CampaignRequest, explicitStart bool) error {
	if existing.Kind != req.Kind || existing.Class != req.Class || existing.Audience != req.Audience ||
		existing.Title != req.Title || existing.Message != req.Message || !existing.EndsAt.Equal(req.EndsAt) ||
		existing.Recipients != len(req.PlayerIDs) || (existing.EligibleBefore != nil) != req.ExistingOnly ||
		(explicitStart && !existing.StartsAt.Equal(req.StartsAt)) {
		return fmt.Errorf("%w: %q already made campaign %s (%q)", gift.ErrKeyReused, req.Key, existing.ID, existing.Title)
	}
	return nil
}

// checkPlayers asks identity about every id, a few at a time, and answers the unknown ones
// together. An unanswered question about any id refuses the campaign: an unknown is not a yes.
func (g *Gifts) checkPlayers(ctx context.Context, ids []uuid.UUID) error {
	if g.players == nil {
		return nil
	}
	const workers = 8
	var (
		mu      sync.Mutex
		unknown []uuid.UUID
		failure error
		wg      sync.WaitGroup
		next    = make(chan uuid.UUID)
	)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range next {
				err := g.players.CheckPlayer(ctx, id)
				if err == nil {
					continue
				}
				mu.Lock()
				switch {
				case errors.Is(err, entitlement.ErrPlayerNotFound):
					unknown = append(unknown, id)
				case failure == nil:
					failure = err
					cancel()
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, id := range ids {
		select {
		case next <- id:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	if failure != nil {
		return failure
	}
	if len(unknown) > 0 {
		// In the order staff listed them, so the message reads against their list.
		order := make(map[uuid.UUID]int, len(ids))
		for i, id := range ids {
			order[id] = i
		}
		sortByOrder(unknown, order)
		return &gift.UnknownPlayersError{IDs: unknown}
	}
	return nil
}

func sortByOrder(ids []uuid.UUID, order map[uuid.UUID]int) {
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && order[ids[j]] < order[ids[j-1]]; j-- {
			ids[j], ids[j-1] = ids[j-1], ids[j]
		}
	}
}

const campaignColumns = `c.id::text, c.kind, c.rule, c.title, c.message, c.audience, c.recipients, c.starts_at, c.ends_at,
	c.reason, c.created_by, c.created_at, c.cancelled_at, COALESCE(c.cancelled_by, ''), COALESCE(c.cancel_reason, ''),
	COALESCE(s.delivered, 0), COALESCE(s.opened, 0), COALESCE(s.withdrawn, 0), c.eligible_before`

// campaignStats is joined to every campaign read: what it has delivered, how much of it was opened,
// and how much a cancellation withdrew. It reads the entitlement rows through their campaign index.
const campaignStats = `
	LEFT JOIN LATERAL (
		SELECT count(*)::int AS delivered,
		       count(e.claimed_at)::int AS opened,
		       count(*) FILTER (WHERE e.claimed_at IS NULL AND c.cancelled_at IS NOT NULL
		                          AND e.expires_at IS NOT NULL AND e.expires_at <= c.cancelled_at)::int AS withdrawn
		FROM entitlement e WHERE e.campaign_id = c.id
	) s ON true`

func (g *Gifts) scanCampaign(row pgx.Row) (gift.Campaign, error) {
	var (
		c        gift.Campaign
		id       string
		audience string
	)
	if err := row.Scan(&id, &c.Kind, &c.Class, &c.Title, &c.Message, &audience, &c.Recipients, &c.StartsAt, &c.EndsAt,
		&c.Reason, &c.CreatedBy, &c.CreatedAt, &c.CancelledAt, &c.CancelledBy, &c.CancelReason,
		&c.Delivered, &c.Opened, &c.Withdrawn, &c.EligibleBefore); err != nil {
		return gift.Campaign{}, err
	}
	parsed, err := uuid.Parse(id)
	if err != nil {
		return gift.Campaign{}, fmt.Errorf("parse campaign id %q: %w", id, err)
	}
	c.ID = parsed
	c.Audience = gift.Audience(audience)
	c.StartsAt, c.EndsAt, c.CreatedAt = c.StartsAt.UTC(), c.EndsAt.UTC(), c.CreatedAt.UTC()
	if c.CancelledAt != nil {
		at := c.CancelledAt.UTC()
		c.CancelledAt = &at
	}
	if c.EligibleBefore != nil {
		at := c.EligibleBefore.UTC()
		c.EligibleBefore = &at
	}
	c.Contents = []rules.Granted{}
	if class, ok := g.ruleSet().Class(c.Class); ok {
		c.Contents = class.Grants
	}
	c.Status = c.StatusAt(g.now().UTC())
	return c, nil
}

// Campaign reads one campaign with its counts.
func (g *Gifts) Campaign(ctx context.Context, id uuid.UUID) (gift.Campaign, error) {
	c, err := g.scanCampaign(g.db.Pool.QueryRow(ctx,
		`SELECT `+campaignColumns+` FROM gift_campaign c `+campaignStats+` WHERE c.id = $1::uuid`, id.String()))
	if errors.Is(err, pgx.ErrNoRows) {
		return gift.Campaign{}, fmt.Errorf("%w: %s", gift.ErrNotFound, id)
	}
	if err != nil {
		return gift.Campaign{}, fmt.Errorf("read campaign: %w", err)
	}
	return c, nil
}

func (g *Gifts) campaignByKey(ctx context.Context, key string) (gift.Campaign, bool, error) {
	if key == "" {
		return gift.Campaign{}, false, nil
	}
	c, err := g.scanCampaign(g.db.Pool.QueryRow(ctx,
		`SELECT `+campaignColumns+` FROM gift_campaign c `+campaignStats+` WHERE c.idempotency = $1`, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return gift.Campaign{}, false, nil
	}
	if err != nil {
		return gift.Campaign{}, false, fmt.Errorf("read campaign by key: %w", err)
	}
	return c, true, nil
}

// Campaigns lists campaigns newest first: by default the ones not yet over (scheduled and open),
// with includeEnded every one up to limit.
func (g *Gifts) Campaigns(ctx context.Context, includeEnded bool, limit int) ([]gift.Campaign, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	where := ``
	args := []any{limit}
	if !includeEnded {
		where = `WHERE c.cancelled_at IS NULL AND c.ends_at > $2`
		args = append(args, g.now().UTC())
	}
	rows, err := g.db.Pool.Query(ctx, `SELECT `+campaignColumns+` FROM gift_campaign c `+campaignStats+` `+where+`
		ORDER BY c.created_at DESC, c.id DESC LIMIT $1`, args...)
	if err != nil {
		return nil, fmt.Errorf("read campaigns: %w", err)
	}
	defer rows.Close()
	out := make([]gift.Campaign, 0, 8)
	for rows.Next() {
		c, err := g.scanCampaign(rows)
		if err != nil {
			return nil, fmt.Errorf("scan campaign: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read campaigns: %w", err)
	}
	return out, nil
}

// Recipients answers a named campaign's players, in id order, at most limit of them.
func (g *Gifts) Recipients(ctx context.Context, id uuid.UUID, limit int) ([]uuid.UUID, error) {
	if limit <= 0 || limit > gift.MaxRecipients {
		limit = gift.MaxRecipients
	}
	rows, err := g.db.Pool.Query(ctx, `SELECT player_id::text FROM gift_campaign_recipient
		WHERE campaign_id = $1::uuid ORDER BY player_id LIMIT $2`, id.String(), limit)
	if err != nil {
		return nil, fmt.Errorf("read recipients: %w", err)
	}
	defer rows.Close()
	out := make([]uuid.UUID, 0, 8)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("scan recipient: %w", err)
		}
		p, err := uuid.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("parse recipient %q: %w", raw, err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CancelCampaign stops a campaign: it is delivered to nobody else, and every gift of it not yet
// opened expires now, so it leaves the gift boxes it reached. Opened gifts are paid and stay paid;
// reversing value already granted is a different decision with its own record.
func (g *Gifts) CancelCampaign(ctx context.Context, id uuid.UUID, actor, reason string) (gift.Campaign, error) {
	if actor == "" {
		return gift.Campaign{}, fmt.Errorf("%w: the actor is required", gift.ErrInvalidRequest)
	}
	if reason == "" {
		return gift.Campaign{}, fmt.Errorf("%w: a reason is required", gift.ErrInvalidRequest)
	}
	if len([]rune(reason)) > gift.MaxReasonRunes {
		return gift.Campaign{}, fmt.Errorf("%w: reason is longer than %d characters", gift.ErrInvalidRequest, gift.MaxReasonRunes)
	}
	now := g.now().UTC()
	tx, err := g.db.Pool.Begin(ctx)
	if err != nil {
		return gift.Campaign{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		cancelled *time.Time
		endsAt    time.Time
	)
	err = tx.QueryRow(ctx, `SELECT cancelled_at, ends_at FROM gift_campaign WHERE id = $1::uuid FOR UPDATE`,
		id.String()).Scan(&cancelled, &endsAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return gift.Campaign{}, fmt.Errorf("%w: %s", gift.ErrNotFound, id)
	case err != nil:
		return gift.Campaign{}, fmt.Errorf("read campaign: %w", err)
	case cancelled != nil:
		return gift.Campaign{}, fmt.Errorf("%w: %s at %s", gift.ErrAlreadyCancelled, id, cancelled.UTC().Format(time.RFC3339))
	case !now.Before(endsAt):
		return gift.Campaign{}, fmt.Errorf("%w: %s ended at %s", gift.ErrEnded, id, endsAt.UTC().Format(time.RFC3339))
	}
	if _, err := tx.Exec(ctx, `UPDATE gift_campaign SET cancelled_at = $2, cancelled_by = $3, cancel_reason = $4
		WHERE id = $1::uuid`, id.String(), now, actor, reason); err != nil {
		return gift.Campaign{}, fmt.Errorf("cancel campaign: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE entitlement SET expires_at = $2
		WHERE campaign_id = $1::uuid AND claimed_at IS NULL AND (expires_at IS NULL OR expires_at > $2)`,
		id.String(), now); err != nil {
		return gift.Campaign{}, fmt.Errorf("withdraw unopened gifts: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return gift.Campaign{}, fmt.Errorf("commit: %w", err)
	}
	return g.Campaign(ctx, id)
}

// Options lists the gift kinds staff may send and, for each, the classes it may pay with what each
// pays now: what the admin website's campaign form offers.
func (g *Gifts) Options() []GiftKindOption {
	set := g.ruleSet()
	out := []GiftKindOption{}
	for _, k := range giftKinds(set) {
		kind, _ := set.EntitlementKind(k)
		names := kind.Classes
		if names == nil {
			names = set.ClassNames()
		}
		opt := GiftKindOption{Kind: k, Description: kind.Description, Classes: []GiftClassOption{}}
		for _, name := range names {
			if class, ok := set.Class(name); ok {
				opt.Classes = append(opt.Classes, GiftClassOption{Class: name, Contents: class.Grants})
			}
		}
		out = append(out, opt)
	}
	return out
}

// GiftKindOption is one gift kind as the campaign form offers it.
type GiftKindOption struct {
	Kind        string            `json:"kind"`
	Description string            `json:"description,omitempty"`
	Classes     []GiftClassOption `json:"classes"`
}

// GiftClassOption is one class a gift kind may pay, with its contents.
type GiftClassOption struct {
	Class    string          `json:"class"`
	Contents []rules.Granted `json:"contents"`
}
