package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/matchmaker/internal/regions"
)

// Errors formation's store calls answer with, exported so the worker can tell one
// outcome from another without reading a message.
var (
	// ErrNotEnoughEntries is returned when a lane offers fewer parties than its policy
	// needs. Nothing is claimed and nothing is written: the parties that are there stay
	// queued for the next attempt.
	ErrNotEnoughEntries = errors.New("not enough queued parties for the lane's policy")
	// ErrLaneBusy: another formation (another copy of the Matchmaker) holds the lane's
	// lock. Nothing was claimed; the holder is forming this lane, and the next pass
	// tries again.
	ErrLaneBusy = errors.New("another formation holds the lane")

	// ErrClaimLost is returned when the entries a match was claimed for no longer belong
	// to it — its claim expired and another formation took them. The whole transaction is
	// rolled back, so a lost claim leaves no match behind.
	ErrClaimLost = errors.New("the claimed entries no longer belong to this match")

	// ErrInvalidFormation is wrapped into the error for a formation that could never be
	// stored: no match id, no parties, a party with no players, or an id that is not a
	// UUID.
	ErrInvalidFormation = errors.New("invalid formation")
)

// MatchReserving is the status a formed match is written in when nothing was reserved for it: the
// parties are recorded together and the match waits for a server nothing is going to book. That is
// what formation.Unplaced leaves behind; with Placer wired, formation writes MatchActive instead.
// The schema agrees: only an active match must have an allocation_id.
const MatchReserving = "reserving"

// MatchActive is the status of a match that holds a server: it has an allocation and the
// descriptor a client connects with, written in the same transaction as the rest of the match.
// The schema enforces the pairing — `status <> 'active' OR allocation_id IS NOT NULL` — so a match
// cannot reach this status without a reservation.
const MatchActive = "active"

// maxPlayerCount is the schema's ceiling on match.player_count and the queue's on
// party_size.
const maxPlayerCount = 64

// candidateFactor bounds how many queued entries one claim reads for each slot of the
// match, so parties too large for the slots left can be stepped over without reading the
// whole lane.
const candidateFactor = 4

// Policy is how one lane forms a match: its pool's match_size and party_max_size, and the
// pools its anchor may be filled from once it has waited ExpandAfter (03-matchmaker R14,
// R16). It is the pool in matchmaking.rules (§8.1), so a game changes it with a Config
// release and no number of it is a constant here.
type Policy struct {
	MatchSize    int
	PartyMaxSize int
	ExpandAfter  time.Duration
	// ExpandTo is the pools of expand_to whose lobby accepts the lane's settings, in the
	// rules' order. The first that can complete a match is used.
	ExpandTo []Target
	// Regions chooses the region a match is formed in (design/43). The zero value is not
	// region-aware, and the lane forms exactly as it always did.
	Regions regions.Policy
}

// Target is a pool a lane may expand into: its own match_size and party_max_size, because
// expansion widens the pool and never the match (R16).
type Target struct {
	PoolID       string
	MatchSize    int
	PartyMaxSize int
}

// String renders the policy for a log line.
func (p Policy) String() string {
	return fmt.Sprintf("match_size %d, party_max_size %d", p.MatchSize, p.PartyMaxSize)
}

// Valid reports whether the policy could form any match at all. Config refuses these at
// publish (§8.1); this is the check that keeps a document that slipped through from making
// the worker spin.
func (p Policy) Valid() error {
	check := func(name string, matchSize, partyMax int) error {
		switch {
		case matchSize < 1 || matchSize > maxPlayerCount:
			return fmt.Errorf("%s: match_size must be 1 to %d, got %d", name, maxPlayerCount, matchSize)
		case partyMax < 1 || partyMax > matchSize:
			return fmt.Errorf("%s: party_max_size must be 1 to match_size %d, got %d", name, matchSize, partyMax)
		}
		return nil
	}
	if err := check("the lane's pool", p.MatchSize, p.PartyMaxSize); err != nil {
		return err
	}
	if p.ExpandAfter < 0 {
		return fmt.Errorf("expand_after must not be negative, got %s", p.ExpandAfter)
	}
	for _, t := range p.ExpandTo {
		if t.PoolID == "" {
			return errors.New("an expansion target has no pool")
		}
		if err := check("pool "+t.PoolID, t.MatchSize, t.PartyMaxSize); err != nil {
			return err
		}
	}
	return nil
}

// Select is R14: from the anchor, the oldest entry, add each party that fits the slots left,
// skip one that would overshoot, and stop at zero. It returns nil when matchSize is not
// reached, so nothing forms short and no party is split. entries must be in FIFO order.
//
// "3, 2, 3" at 8 is one match of three parties. "3, 4, 4" at 8 is no match: the second 4
// would overshoot, so it is skipped and nothing reaches 8. A match is never 3+4 called full,
// and a 4 is never split into 3+1.
func Select(entries []Entry, matchSize int) []Entry {
	var picked []Entry
	left := matchSize
	for _, e := range entries {
		if e.PartySize > left {
			continue
		}
		picked = append(picked, e)
		left -= e.PartySize
		if left == 0 {
			return picked
		}
	}
	return nil
}

// mergeFIFO is two FIFO lists as one, by enqueued_at with entry_id as the tiebreak (R13).
func mergeFIFO(a, b []Entry) []Entry {
	out := slices.Concat(a, b)
	slices.SortStableFunc(out, func(x, y Entry) int {
		if c := x.EnqueuedAt.Compare(y.EnqueuedAt); c != 0 {
			return c
		}
		return strings.Compare(x.EntryID, y.EntryID)
	})
	return out
}

// Placement is where a formed match is to be played, as the Allocator described it when it
// reserved a server for the match.
//
// Descriptor is the Allocator's answer verbatim: the object a client connects with — transport,
// region, and either otomo-udp's endpoint or a room server's host and port triple, plus proxied.
// It is kept as JSON rather than as columns of this package's own because it is a wire shape the
// Allocator owns and adds to per transport (design/22 §2.2): modelling it here would make a new
// transport an edit to this service, and the player-facing API that hands the object to a client
// wants exactly what the Allocator said. Transport and Region are also columns on
// match, so a query can select on them without opening the descriptor.
//
// An empty AllocationID means nothing has been reserved: the match is written reserving, with no
// descriptor, which is the state formation.Unplaced leaves behind.
type Placement struct {
	AllocationID string
	Transport    string
	Region       string
	Descriptor   json.RawMessage
}

// Claim is the parties one formation has reserved for a match it is about to write.
type Claim struct {
	MatchID string
	Lane    Lane
	Entries []Entry
	// Region is where the match is to be played when the policy is region-aware; empty
	// otherwise (the Allocator's own region, as before).
	Region string
}

// Players is how many players the claimed parties hold between them: the match's
// player_count.
func (c Claim) Players() int {
	n := 0
	for _, e := range c.Entries {
		n += e.PartySize
	}
	return n
}

// MatchGroup is one party's place in a match: the queue entry it came from, its size,
// and the players the party holds. PlayerIDs may be empty when no roster source is
// wired; the party and the entry are still recorded.
type MatchGroup struct {
	PartyID   string
	EntryID   string
	PartySize int
	PlayerIDs []string
}

// Formation is one match, ready to be written: the parties it takes, the queue entries
// they were claimed through, and where it is to be played.
type Formation struct {
	MatchID   string
	Lane      Lane
	Groups    []MatchGroup
	Placement Placement
}

// Players is the sum of the groups' party sizes.
func (f Formation) Players() int {
	n := 0
	for _, g := range f.Groups {
		n += g.PartySize
	}
	return n
}

// validate refuses a formation that could only fail halfway through its transaction.
// Every check is made before the first write, so a refused formation leaves nothing
// behind (the same rule the enqueue path follows).
func (f Formation) validate() error {
	if _, err := uuid.Parse(f.MatchID); err != nil {
		return fmt.Errorf("%w: match_id %q is not a UUID", ErrInvalidFormation, f.MatchID)
	}
	if f.Lane.PoolID == "" {
		return fmt.Errorf("%w: the lane has no pool", ErrInvalidFormation)
	}
	if f.Placement.Transport == "" || f.Placement.Region == "" {
		return fmt.Errorf("%w: a match needs its placement's transport and region", ErrInvalidFormation)
	}
	if f.Placement.AllocationID != "" {
		if _, err := uuid.Parse(f.Placement.AllocationID); err != nil {
			return fmt.Errorf("%w: allocation_id %q is not a UUID", ErrInvalidFormation, f.Placement.AllocationID)
		}
		// An allocation without a descriptor is an active match whose columns cannot tell a client
		// where to connect; a descriptor without an allocation is a reserving match claiming a server
		// it does not hold. Both are refused before the write rather than stored as a half-answer.
		if err := validDescriptor(f.Placement.Descriptor); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidFormation, err)
		}
	} else if len(f.Placement.Descriptor) > 0 {
		return fmt.Errorf("%w: a placement with a descriptor but no allocation_id describes a match reserving a server it does not hold", ErrInvalidFormation)
	}
	if len(f.Groups) == 0 {
		return fmt.Errorf("%w: a match needs at least one party", ErrInvalidFormation)
	}
	players := 0
	for _, g := range f.Groups {
		if _, err := uuid.Parse(g.PartyID); err != nil {
			return fmt.Errorf("%w: party_id %q is not a UUID", ErrInvalidFormation, g.PartyID)
		}
		if _, err := uuid.Parse(g.EntryID); err != nil {
			return fmt.Errorf("%w: queue entry %q is not a UUID", ErrInvalidFormation, g.EntryID)
		}
		if g.PartySize < 1 || g.PartySize > maxPlayerCount {
			return fmt.Errorf("%w: party %s has %d players", ErrInvalidFormation, g.PartyID, g.PartySize)
		}
		players += g.PartySize
		for _, id := range g.PlayerIDs {
			if _, err := uuid.Parse(id); err != nil {
				return fmt.Errorf("%w: player %q is not a UUID", ErrInvalidFormation, id)
			}
		}
	}
	if players > maxPlayerCount {
		return fmt.Errorf("%w: %d players is more than the schema allows (%d)", ErrInvalidFormation, players, maxPlayerCount)
	}
	return nil
}

// validDescriptor checks that the Allocator's descriptor is an object before it reaches a jsonb
// column. It does not model the object's fields: which of them a descriptor carries is the
// transport's business (design/22 §2.2), and this service only relays it.
func validDescriptor(descriptor json.RawMessage) error {
	switch {
	case len(descriptor) == 0:
		return errors.New("an allocated match needs the allocator's descriptor")
	case descriptor[0] != '{':
		return errors.New("the allocator's descriptor is not a JSON object")
	case !json.Valid(descriptor):
		return errors.New("the allocator's descriptor is not valid JSON")
	}
	return nil
}

// ClaimForMatch claims the parties of one match in one lane.
//
// # Why the claim is its own transaction
//
// Formation asks the Allocator for a server between choosing the parties and writing the
// match, and a network call must not be made while holding row locks. So the entries are
// claimed first, and the claim is what the match is written against. A process that dies
// after the claim and before the match leaves no match and no double booking: the claim
// expires (claim_expires_at) and the entries return to the queue, which is what
// ReleaseExpiredClaims and the release at the top of this function do. The reverse order
// — write the match, then claim — would leave a match whose parties are still queued and
// could be matched a second time.
//
// # Concurrency
//
// The transaction first takes the lane's advisory lock (LaneLockClass, the lane's hash),
// without waiting: a second formation of the same lane, another copy woken by the same
// enqueue, answers ErrLaneBusy and claims nothing, instead of skipping past the parties
// the first holds and forming from younger ones (design/38-replica-audit.md). The lock
// ends with the transaction. The candidates are still read with FOR UPDATE SKIP LOCKED,
// which covers an expansion reaching into a lane another formation holds: two formations
// never see the same queued row, the second skips what the first holds. Rows claimed by an earlier
// formation are not candidates at all — status is 'claimed', not 'queued' — and only a
// claim whose claim_expires_at has passed is returned to the queue. Both directions are
// tested in formation_test.go.
//
// # Which parties
//
// R14 over the lane's own entries first, at the lane's match_size. When that cannot fill a
// match and the anchor has waited the policy's ExpandAfter, R16: each target of ExpandTo in
// turn, over the anchor, the rest of the lane and the target lane's entries in one FIFO
// order, at the target's match_size, leaving out any party larger than its party_max_size.
// The claim then names the target's lane, and the match is the target pool's. An anchor too
// large for a target never expands into it.
//
// Nothing is written when no match can be filled: the transaction rolls back, so an attempt
// that could not complete is invisible.
func (d *DB) ClaimForMatch(ctx context.Context, lane Lane, policy Policy, matchID string, ttl time.Duration) (Claim, error) {
	if err := policy.Valid(); err != nil {
		return Claim{}, fmt.Errorf("%w: %v", ErrInvalidFormation, err)
	}
	if _, err := uuid.Parse(matchID); err != nil {
		return Claim{}, fmt.Errorf("%w: match_id %q is not a UUID", ErrInvalidFormation, matchID)
	}
	if lane.PoolID == "" {
		return Claim{}, fmt.Errorf("%w: the lane has no pool", ErrInvalidFormation)
	}
	if ttl <= 0 {
		return Claim{}, fmt.Errorf("%w: a claim needs a positive lifetime", ErrInvalidFormation)
	}

	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return Claim{}, fmt.Errorf("claim lane %s: begin: %w", laneLabel(lane), err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1, hashtext($2))`,
		LaneLockClass, lane.PoolID+"/"+lane.SettingsKey).Scan(&locked); err != nil {
		return Claim{}, fmt.Errorf("claim lane %s: take the lane lock: %w", laneLabel(lane), err)
	}
	if !locked {
		return Claim{}, fmt.Errorf("%w: lane %s", ErrLaneBusy, laneLabel(lane))
	}

	// An entry whose claim has expired belongs to a formation that is never going to write
	// its match. Returning it here, in the same transaction that looks for candidates,
	// means a lane is never starved by one dead process even if the periodic sweep has not
	// reached it yet. The dead formation may have reserved a server before it died, so its
	// match id is recorded for the repair pass to ask about, as the sweep records it.
	var returned int
	if err := tx.QueryRow(ctx, fmt.Sprintf(releaseExpiredSQL, "AND pool_id = $1 AND settings_key = $2"),
		lane.PoolID, lane.SettingsKey).Scan(&returned); err != nil {
		return Claim{}, fmt.Errorf("claim lane %s: return expired claims: %w", laneLabel(lane), err)
	}

	limit := candidateFactor * policy.MatchSize
	if policy.Regions.Regional() {
		// Each region's queue is a subset of the lane, so the window is wider by the number of
		// regions a party could be in (design/43 §3).
		limit = min(limit*(len(policy.Regions.Placeable)+1), regionalWindow)
	}
	own, err := candidates(ctx, tx, lane, limit)
	if err != nil {
		return Claim{}, fmt.Errorf("claim lane %s: read candidates: %w", laneLabel(lane), err)
	}
	if len(own) == 0 {
		return Claim{}, fmt.Errorf("%w: lane %s has no queued party", ErrNotEnoughEntries, laneLabel(lane))
	}

	claimLane, planned, region := lane, []Entry(nil), ""
	if policy.Regions.Regional() {
		claimLane, region, planned, err = claimRegional(ctx, tx, lane, policy, own)
		if err != nil {
			return Claim{}, fmt.Errorf("claim lane %s: %w", laneLabel(lane), err)
		}
	} else {
		planned = Select(own, policy.MatchSize)
	}
	if planned == nil && len(policy.ExpandTo) > 0 && !policy.Regions.Regional() {
		// The anchor's wait is read on the database's clock, the one enqueued_at was written
		// with, so a skewed process clock cannot expand early or late.
		var waited time.Duration
		if err := tx.QueryRow(ctx, `SELECT now() - $1::timestamptz`, own[0].EnqueuedAt).Scan(&waited); err != nil {
			return Claim{}, fmt.Errorf("claim lane %s: read the anchor's wait: %w", laneLabel(lane), err)
		}
		if waited >= policy.ExpandAfter {
			claimLane, planned, err = expand(ctx, tx, lane, policy, own)
			if err != nil {
				return Claim{}, fmt.Errorf("claim lane %s: %w", laneLabel(lane), err)
			}
		}
	}
	if planned == nil {
		return Claim{}, fmt.Errorf("%w: lane %s cannot fill a match of %d with whole parties",
			ErrNotEnoughEntries, laneLabel(lane), policy.MatchSize)
	}

	ids := make([]string, len(planned))
	for i, e := range planned {
		ids[i] = e.EntryID
	}
	// The deadline is written on the database's clock, the one ReleaseExpiredClaims and
	// FormMatch compare it with, so a copy whose clock is skewed cannot write a claim that
	// expires early (and is taken from it mid-formation) or late.
	if _, err := tx.Exec(ctx, `
		UPDATE queue_entry
		SET status = 'claimed', claim_match_id = $1::uuid,
		    claim_expires_at = now() + make_interval(secs => $2)
		WHERE entry_id::text = ANY($3::text[]) AND status = 'queued'`, matchID, ttl.Seconds(), ids); err != nil {
		return Claim{}, fmt.Errorf("claim lane %s: claim entries: %w", laneLabel(lane), err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Claim{}, fmt.Errorf("claim lane %s: commit: %w", laneLabel(lane), err)
	}
	return Claim{MatchID: matchID, Lane: claimLane, Entries: planned, Region: region}, nil
}

// regionalWindow caps the candidates a region-aware claim reads from one lane.
const regionalWindow = 512

// claimRegional is the region-aware claim (design/43 §3): each region's queue is the lane's
// parties eligible there (regions.Eligible, on the database's clock), the queues are tried
// oldest anchor first, and in each the match is filled as R14 fills a lane. A queue that
// cannot fill a match and whose anchor has waited ExpandAfter expands into the policy's
// target pools (R16), within the same region. It answers the lane, the region and the
// parties, or nil parties when no region can fill a match.
func claimRegional(ctx context.Context, tx pgx.Tx, lane Lane, policy Policy, own []Entry) (Lane, string, []Entry, error) {
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return lane, "", nil, fmt.Errorf("read the clock: %w", err)
	}
	cands := candidatesOf(own, now)
	queues := regions.Queues(cands, policy.Regions)
	for _, region := range regions.Order(queues, policy.Regions) {
		queue := queues[region]
		if picked := regions.SelectSizes(cands, queue, policy.MatchSize); picked != nil {
			return lane, region, pick(own, picked), nil
		}
		if len(policy.ExpandTo) == 0 || cands[queue[0]].Waited < policy.ExpandAfter {
			continue
		}
		eligible := func(e Entry) bool {
			return slices.Contains(regions.Eligible(e.RegionLatency, now.Sub(e.EnqueuedAt), policy.Regions), region)
		}
		into, planned, err := expandWith(ctx, tx, lane, policy, pick(own, queue), eligible)
		if err != nil {
			return lane, "", nil, err
		}
		if planned != nil {
			return into, region, planned, nil
		}
	}
	return lane, "", nil, nil
}

func candidatesOf(entries []Entry, now time.Time) []regions.Candidate {
	out := make([]regions.Candidate, len(entries))
	for i, e := range entries {
		out[i] = regions.Candidate{Size: e.PartySize, Waited: now.Sub(e.EnqueuedAt), Latency: e.RegionLatency}
	}
	return out
}

func pick(entries []Entry, indices []int) []Entry {
	out := make([]Entry, len(indices))
	for i, j := range indices {
		out[i] = entries[j]
	}
	return out
}

// candidates reads, and locks, the oldest queued entries of one lane whose retry_after has
// passed, at most limit of them: enough for a match with parties to step over. SKIP LOCKED
// means two formations never see the same row, and a lane being formed elsewhere is not
// waited on.
func candidates(ctx context.Context, tx pgx.Tx, lane Lane, limit int) ([]Entry, error) {
	rows, err := tx.Query(ctx, `
		SELECT `+entryColumns+` FROM queue_entry
		WHERE pool_id = $1 AND settings_key = $2 AND status = 'queued' AND retry_after <= now()
		ORDER BY enqueued_at, entry_id
		LIMIT $3
		FOR UPDATE SKIP LOCKED`, lane.PoolID, lane.SettingsKey, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Entry, error) { return scanEntry(row) })
}

// expand is R16 for an anchor that has waited: each target in turn, at the target's own
// match_size, over the anchor and then the rest of its lane and the target's lane in one FIFO
// order. A party larger than the target's party_max_size is left out of the union, so no
// party is split to fit; an anchor that is too large skips the target. It answers the lane
// the match belongs to and the parties, or nil parties when no target can fill a match.
func expand(ctx context.Context, tx pgx.Tx, lane Lane, policy Policy, own []Entry) (Lane, []Entry, error) {
	return expandWith(ctx, tx, lane, policy, own, nil)
}

// expandWith is expand with a filter on the target lanes' entries: a region-aware claim
// takes only those eligible in the region it is filling. nil keeps every entry.
func expandWith(ctx context.Context, tx pgx.Tx, lane Lane, policy Policy, own []Entry, keep func(Entry) bool) (Lane, []Entry, error) {
	anchor := own[0]
	for _, target := range policy.ExpandTo {
		if anchor.PartySize > target.PartyMaxSize {
			continue
		}
		into := Lane{PoolID: target.PoolID, SettingsKey: lane.SettingsKey}
		limit := candidateFactor * target.MatchSize
		if keep != nil {
			limit = min(limit*(len(policy.Regions.Placeable)+1), regionalWindow)
		}
		theirs, err := candidates(ctx, tx, into, limit)
		if err != nil {
			return Lane{}, nil, fmt.Errorf("read the lane %s to expand into: %w", laneLabel(into), err)
		}
		if keep != nil {
			theirs = slices.DeleteFunc(theirs, func(e Entry) bool { return !keep(e) })
		}
		union := []Entry{anchor}
		for _, e := range mergeFIFO(own[1:], theirs) {
			if e.PartySize <= target.PartyMaxSize {
				union = append(union, e)
			}
		}
		if picked := Select(union, target.MatchSize); picked != nil {
			return into, picked, nil
		}
	}
	return lane, nil, nil
}

// FailExpiredAnchor is R15: it marks the lane's anchor failed with reason timeout, but only
// once the anchor has waited maxWait, and answers the entry with true. One entry at most per
// call, so a thin lane fails its parties one at a time rather than all at once. The anchor is
// the oldest queued entry whose retry_after has passed, read with SKIP LOCKED, so an entry a
// formation has claimed or is claiming is never the one failed. false with a nil error means
// nothing had waited long enough.
func (d *DB) FailExpiredAnchor(ctx context.Context, lane Lane, maxWait time.Duration) (Entry, bool, error) {
	if maxWait <= 0 {
		return Entry{}, false, fmt.Errorf("%w: max_wait must be positive", ErrInvalidFormation)
	}
	e, err := scanEntry(d.Pool.QueryRow(ctx, `
		UPDATE queue_entry
		SET status = 'failed', ended_at = now(), end_reason = 'timeout'
		WHERE entry_id = (
			SELECT entry_id FROM queue_entry
			WHERE pool_id = $1 AND settings_key = $2 AND status = 'queued' AND retry_after <= now()
			ORDER BY enqueued_at, entry_id
			LIMIT 1
			FOR UPDATE SKIP LOCKED)
		  AND status = 'queued'
		  AND enqueued_at <= now() - make_interval(secs => $3)
		RETURNING `+entryColumns, lane.PoolID, lane.SettingsKey, maxWait.Seconds()))
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, fmt.Errorf("fail the expired anchor of lane %s: %w", laneLabel(lane), err)
	}
	return e, true, nil
}

// ReleaseClaim returns the entries a formation claimed to the queue, for an attempt that
// will not write its match — a placement that refused, or a roster it could not read. The
// guard on claim_match_id means it cannot touch entries another match has since claimed.
func (d *DB) ReleaseClaim(ctx context.Context, matchID string) (int, error) {
	tag, err := d.Pool.Exec(ctx, `
		UPDATE queue_entry
		SET status = 'queued', claim_match_id = NULL, claim_expires_at = NULL
		WHERE status = 'claimed' AND claim_match_id = $1::uuid`, matchID)
	if err != nil {
		return 0, fmt.Errorf("release the claim for match %s: %w", matchID, err)
	}
	return int(tag.RowsAffected()), nil
}

// ReleaseExpiredClaims returns every entry whose claim has expired to the queue, whatever
// its lane. It is the sweep that keeps a lane whose worker died from staying invisible
// until someone else queues in it, and it is cheap: it touches the rows the partial index
// queue_entry_claim_expiry already covers.
//
// Each expired claim's match id is recorded in reservation_check in the same statement: the
// formation that held it died after claiming, and it may have died after the Allocator
// reserved a server for it (03-matchmaker §9). The repair pass asks and releases.
func (d *DB) ReleaseExpiredClaims(ctx context.Context) (int, error) {
	var n int
	if err := d.Pool.QueryRow(ctx, fmt.Sprintf(releaseExpiredSQL, "")).Scan(&n); err != nil {
		return 0, fmt.Errorf("return expired claims: %w", err)
	}
	return n, nil
}

// FormMatch writes a formed match: the match row, one match_group per party, one
// match_player per player, and the queue entries it consumed marked matched — all in one
// transaction, so a crash cannot leave a match with no entries or entries pointing at a
// match that was never written.
//
// The status comes from the placement and is written once, not updated later: a match with an
// allocation is active — the schema requires an active match to have one, and requires an
// allocated one to have a descriptor — and a match without one is reserving. There is no
// reserving row that a later step promotes, because a formation that fails after reserving
// releases its claim and its server and writes nothing: a match row that outlived the parties it
// was written for would be a match nobody is in.
//
// The last statement moves the entries from claimed to matched and is guarded on
// claim_match_id: if the claim expired and another formation took the entries, the update
// touches fewer rows than there are parties, and the whole transaction — including the
// match — is rolled back with ErrClaimLost. That is the double-match guard: a match is
// only ever written for entries this attempt still holds.
func (d *DB) FormMatch(ctx context.Context, f Formation) error {
	if err := f.validate(); err != nil {
		return err
	}

	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("form match %s: begin: %w", f.MatchID, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The status follows the placement: a reserved match is written active, with its allocation and
	// the descriptor a client connects with, in this one transaction — the schema's
	// `status <> 'active' OR allocation_id IS NOT NULL` is what makes "active" and "has a server" the
	// same fact. A match nothing reserved stays reserving, which is the Unplaced path.
	status := MatchReserving
	var reservedAt *time.Time
	if f.Placement.AllocationID != "" {
		status = MatchActive
		reserved := time.Now().UTC()
		reservedAt = &reserved
	}

	// Empty strings become NULL so "nothing reserved" is one representation rather than two; the
	// schema's CHECK on active matches then reads honestly. The descriptor is passed as text and
	// cast, because a []byte parameter would be encoded as bytea.
	if _, err := tx.Exec(ctx, `
		INSERT INTO match (match_id, pool_id, settings_key, status, player_count,
		                   allocation_id, transport, region, descriptor, reserved_at)
		VALUES ($1::uuid, $2, $3, $4, $5, NULLIF($6, '')::uuid, $7, $8, NULLIF($9, '')::jsonb, $10)`,
		f.MatchID, f.Lane.PoolID, f.Lane.SettingsKey, status, f.Players(),
		f.Placement.AllocationID, f.Placement.Transport, f.Placement.Region,
		string(f.Placement.Descriptor), reservedAt); err != nil {
		return fmt.Errorf("form match %s: write the match: %w", f.MatchID, err)
	}

	entries := make([]string, len(f.Groups))
	for i, g := range f.Groups {
		entries[i] = g.EntryID
		if _, err := tx.Exec(ctx, `
			INSERT INTO match_group (match_id, party_id, queue_entry_id, party_size)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4)`, f.MatchID, g.PartyID, g.EntryID, g.PartySize); err != nil {
			return fmt.Errorf("form match %s: add party %s: %w", f.MatchID, g.PartyID, err)
		}
		for _, playerID := range g.PlayerIDs {
			if _, err := tx.Exec(ctx, `
				INSERT INTO match_player (match_id, party_id, player_id)
				VALUES ($1::uuid, $2::uuid, $3::uuid)`, f.MatchID, g.PartyID, playerID); err != nil {
				return fmt.Errorf("form match %s: add player %s: %w", f.MatchID, playerID, err)
			}
		}
	}

	tag, err := tx.Exec(ctx, `
		UPDATE queue_entry
		SET status = 'matched', match_id = $1::uuid, claim_match_id = NULL, claim_expires_at = NULL
		WHERE entry_id::text = ANY($2::text[]) AND status = 'claimed' AND claim_match_id = $1::uuid`,
		f.MatchID, entries)
	if err != nil {
		return fmt.Errorf("form match %s: mark the entries matched: %w", f.MatchID, err)
	}
	if got := int(tag.RowsAffected()); got != len(entries) {
		return fmt.Errorf("%w: %d of %d entries are still claimed for match %s",
			ErrClaimLost, got, len(entries), f.MatchID)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("form match %s: commit: %w", f.MatchID, err)
	}
	return nil
}

// QueuedLanes lists the lanes that hold a queued entry, the one with the oldest waiting
// party first. It is how the debounce sweep finds work the wake channel did not name: the
// index wakes a lane, but it cannot be enumerated — a lane key is pool_id and settings_key
// joined by ':' and either half may contain one — so the list comes from Postgres, which
// is the truth (D-M8).
func (d *DB) QueuedLanes(ctx context.Context, limit int) ([]Lane, error) {
	if limit < 1 {
		limit = 1
	}
	rows, err := d.Pool.Query(ctx, `
		SELECT pool_id, settings_key FROM queue_entry
		WHERE status = 'queued' AND retry_after <= now()
		GROUP BY pool_id, settings_key
		ORDER BY min(enqueued_at), pool_id, settings_key
		LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list the queued lanes: %w", err)
	}
	lanes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Lane, error) {
		var l Lane
		err := row.Scan(&l.PoolID, &l.SettingsKey)
		return l, err
	})
	if err != nil {
		return nil, fmt.Errorf("list the queued lanes: %w", err)
	}
	return lanes, nil
}

// LaneOfEntry returns the lane a queue entry waits in, which is how a wake message — an
// entry id — is turned into the lane to form. It is an error wrapping ErrNotFound when the
// entry does not exist.
func (d *DB) LaneOfEntry(ctx context.Context, entryID string) (Lane, error) {
	var l Lane
	err := d.Pool.QueryRow(ctx, `
		SELECT pool_id, settings_key FROM queue_entry WHERE entry_id = $1::uuid`, entryID).
		Scan(&l.PoolID, &l.SettingsKey)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Lane{}, fmt.Errorf("queue entry %s: %w", entryID, ErrNotFound)
	case err != nil:
		return Lane{}, fmt.Errorf("read the lane of entry %s: %w", entryID, err)
	}
	return l, nil
}

// laneLabel names a lane in a log line or an error without pretending its two halves can
// be re-split.
func laneLabel(l Lane) string { return fmt.Sprintf("%s/%s", l.PoolID, l.SettingsKey) }
