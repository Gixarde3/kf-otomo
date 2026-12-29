// The player-facing match routes (design/19 MM-5, MG-1). These are the only routes
// on the matchmaker's public listener, and the only place a client learns anything from this
// service: enqueue a party, read where it stands, cancel it.
//
// Who is calling is decided by the token, never by the request: the party id in the query names
// which party the call is about, and Session's roster read is what says whether the caller may
// act on it. A body cannot add a player to a party or name another player's id in place of its
// own — the same rule formation follows, for the same reason (a queue entry holds no player
// identity, 03 §3).

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/player"
	"github.com/otomo-live/otomo/services/matchmaker/internal/rules"
	"github.com/otomo-live/otomo/services/matchmaker/internal/session"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// PlayerMatchPath is the route MG-1 adds to the gateway: the exact path and its subtree. The
// exact path is every method of the player API — POST queues, GET reads, DELETE cancels — because
// the route is a resource rather than one operation (design/19 MM-5).
const PlayerMatchPath = "/api/player/match"

// PlayerTicketPath is where any player in a live match gets a fresh credential for it
// (03-matchmaker §7.1): the reconnect path, and the path for a player who missed match.found.
// The gateway's /api/player/match/ subtree row already reaches it.
const PlayerTicketPath = PlayerMatchPath + "/ticket"

// PlayerRosterPath is the signed roster of a peer-hosted match (docs/p2p-wire-contract.md §3.4):
// GET, for any player of that match. The gateway already routes the /api/player/match/ subtree here.
const PlayerRosterPath = PlayerMatchPath + "/{match_id}/roster"

// The three answers a client can read, as design/19 MM-5 names them.
const (
	StateIdle    = "idle"
	StateQueued  = "queued"
	StateInMatch = "in_match"
)

// PlayerRoute is one route on the public listener. Unlike the internal Route it carries no roles:
// every one of them is a player route, verified against the player identity domain only.
type PlayerRoute struct {
	Method string
	Path   string
}

// Pattern returns the string to register with net/http.ServeMux: "<METHOD> <path>".
func (r PlayerRoute) Pattern() string { return r.Method + " " + r.Path }

// PlayerRoutes is the public listener's route table, the single place its paths are stated. The
// server builds the public router from it and refuses to start on a route with no handler.
func PlayerRoutes() []PlayerRoute {
	return []PlayerRoute{
		{Method: http.MethodPost, Path: PlayerMatchPath},
		{Method: http.MethodGet, Path: PlayerMatchPath},
		{Method: http.MethodDelete, Path: PlayerMatchPath},
		{Method: http.MethodPost, Path: PlayerTicketPath},
		{Method: http.MethodGet, Path: PlayerRosterPath},
		{Method: http.MethodGet, Path: PlayerRegionsPath},
		{Method: http.MethodPut, Path: PlayerLatenciesPath},
	}
}

// PartyStates is Session's state route: the move a party makes when this service queues it,
// cancels it, matches it or ends its match (03-matchmaker §6.2). *session.Client implements it.
type PartyStates interface {
	Transition(ctx context.Context, partyID string, t session.Transition) error
}

// TicketMinter mints one player's join ticket for a live match. *allocation.Client implements it.
type TicketMinter interface {
	Ticket(ctx context.Context, matchID, playerID string) (allocation.Ticket, error)
}

// HostTicketMinter mints a host claim for a p2p_host room's host. *allocation.Client implements
// it; a TicketMinter without it answers host_key with 409 not_p2p.
type HostTicketMinter interface {
	TicketWithKey(ctx context.Context, matchID, playerID, hostKey string) (allocation.Ticket, error)
}

// RosterReader is the Session read that answers who is in a party. *session.Client implements
// it, and so does a test's fake: it is the only owner of membership this service has (D-M3).
type RosterReader interface {
	Roster(ctx context.Context, partyID string) (session.Roster, error)
}

// PlayerDeps is what the player routes need: the queue, and the roster that says whether the
// caller may touch the party it named.
type PlayerDeps struct {
	// Queue is the durable queue and its index. A nil queue answers 500 rather than
	// panicking, the same way a missing match registry does.
	Queue *store.Queue
	// Roster is Session's party read. Nil answers 500: without it this service cannot tell a
	// party's leader from a stranger, so it must not guess.
	Roster RosterReader
	// Rules is the matchmaking.rules in force: the pools a party may queue in, their lobby
	// filters and party_max_size (03-matchmaker R8, R11). Nil, or nil rules, refuses every
	// enqueue with 503: a party queued into a pool nobody can check might never be matched.
	Rules func() *rules.Rules
	// States moves the party in Session (R3, R9): forming → queued when this call queues it,
	// and queued → forming when a cancel withdraws it. Nil leaves Session's state alone, which
	// is what a test of the queue by itself wants; the service always wires it.
	States PartyStates
	// Tickets mints a player's credential on the ticket route. Nil answers that route 500.
	Tickets TicketMinter
	// Rosters builds the signed roster of a p2p_host match. Nil answers the roster route 500.
	Rosters RosterSource
	// MaxWait, when positive, replaces every pool's max_wait in queue_timeout_at, as
	// MATCHMAKER_QUEUE_MAX_WAIT does for formation.
	MaxWait time.Duration
	// Regions is the region catalogue: the probe targets, and whether the deployment chooses
	// a region per match at all (design/43). Nil answers the regions route 500 and queues
	// every party for the default region.
	Regions RegionCatalog
	// Latencies keeps the players' reported latencies. Nil keeps none.
	Latencies LatencyStore
}

// PlayerHandlers binds the player routes to their handlers, keyed by route pattern. It is the
// counterpart of Handlers() for the public listener, and the server refuses to start when the two
// tables disagree.
func PlayerHandlers(d PlayerDeps) map[string]http.Handler {
	return map[string]http.Handler{
		http.MethodPost + " " + PlayerMatchPath:    Enqueue(d),
		http.MethodGet + " " + PlayerMatchPath:     MatchState(d),
		http.MethodDelete + " " + PlayerMatchPath:  CancelMatch(d),
		http.MethodPost + " " + PlayerTicketPath:   MatchTicket(d),
		http.MethodGet + " " + PlayerRosterPath:    MatchRoster(d),
		http.MethodGet + " " + PlayerRegionsPath:   MatchRegions(d),
		http.MethodPut + " " + PlayerLatenciesPath: ReportLatencies(d),
	}
}

// enqueueBody is the body of POST /api/player/match: the lane the party wants (its pool and its
// lobby settings). The party's size is not accepted from the caller — it is read from Session's
// roster, so a client cannot queue a party of one and arrive in a match of four. Revision, when
// sent, must be the party's current one (R5), so a leader who queues a party that changed under
// them is told rather than queuing the wrong one.
type enqueueBody struct {
	PoolID   string            `json:"pool_id"`
	Settings map[string]string `json:"settings"`
	Revision *int              `json:"revision"`
	// Latencies is the leader's measured round trip to each region in milliseconds
	// (design/43 §2); the other members report theirs on PUT /api/player/match/latencies.
	// Optional; ignored by a deployment of one region.
	Latencies map[string]int `json:"latencies"`
}

// queueView is a queued party as a client reads it: the ticket it was given, the lane, and where
// it stands. Position is omitted for a claimed entry, which is a party that is being matched and
// no longer has a place in the order. Every field but the party id and the state is omitted when
// the party is not queued, so an `in_match` answer says nothing about the queue it left.
type queueView struct {
	PartyID       string     `json:"party_id"`
	State         string     `json:"state"`
	TicketID      string     `json:"ticket_id,omitempty"`
	PoolID        string     `json:"pool_id,omitempty"`
	SettingsKey   string     `json:"settings_key,omitempty"`
	PartySize     int        `json:"party_size,omitempty"`
	EnqueuedAt    *time.Time `json:"enqueued_at,omitempty"`
	Position      int        `json:"position,omitempty"`
	WaitedSeconds *float64   `json:"waited_seconds,omitempty"`
	// QueueTimeoutAt is when the queue ends without a match (R15): enqueued_at plus the pool's
	// max_wait (§7.1).
	QueueTimeoutAt *time.Time `json:"queue_timeout_at,omitempty"`
}

// matchView is the match a party is in: where to connect, and nothing about who else is there.
// The descriptor is the Allocator's object exactly as formation stored it (design/22 §2.2), which
// is why it is raw JSON here rather than a struct of this package's fields.
//
// Credential is always present. The read answers it null, because a read never mints (§7.1); the
// ticket route answers the same view with one minted for the caller.
type matchView struct {
	MatchID    string          `json:"match_id"`
	Status     string          `json:"status"`
	Transport  string          `json:"transport"`
	Region     string          `json:"region"`
	Descriptor json.RawMessage `json:"descriptor,omitempty"`
	Credential *credentialView `json:"credential"`
}

// credentialView is one player's join credential (§7.1): what kind it is, the signed claim, and
// when it expires. It is minted per request and never stored (R21).
type credentialView struct {
	Kind      string    `json:"kind"`
	Value     string    `json:"value"`
	ExpiresAt time.Time `json:"expires_at"`
}

// matchStateResponse is the answer to both POST and GET: one state, `idle`, `queued` or
// `in_match`. Created is only meaningful on the POST, where it says whether this call wrote the
// entry or answered the one an earlier call made.
type matchStateResponse struct {
	queueView
	Match   *matchView `json:"match,omitempty"`
	Created *bool      `json:"created,omitempty"`
}

// cancelResponse answers DELETE: the party is out of the queue. Cancelled says whether this call
// is what withdrew the entry, so a client retrying its own cancel can tell a repeat from a
// withdrawal.
type cancelResponse struct {
	PartyID   string `json:"party_id"`
	State     string `json:"state"`
	TicketID  string `json:"ticket_id"`
	Cancelled bool   `json:"cancelled"`
}

// Enqueue queues the caller's party (POST /api/player/match).
//
// It is idempotent per party because the store is: a repeat, including one that races the first,
// answers the existing entry and the same ticket. A party that is already matched is refused with
// the store's own ErrAlreadyMatched — 409 already_matched, the same code the queue's contract
// names (03 §6.3) — rather than a code invented here.
//
// The caller must be the party's leader (MM-5), which is read from Session rather than from the
// request. 201 means this call queued the party; 200 means it was already queued and the same
// ticket came back.
func Enqueue(d PlayerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		partyID, ok := partyIDParam(w, r)
		if !ok {
			return
		}
		// The body is read before Session is asked anything: a caller that sent a field this route
		// does not take is told so without costing a cross-service read, and the answer to a
		// malformed request does not depend on the roster being reachable.
		var body enqueueBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", err.Error())
			return
		}
		if err := validLatencies(body.Latencies); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		roster, ok := readRoster(w, r, d, partyID)
		if !ok {
			return
		}
		if !requireLeader(w, r, roster) {
			return
		}
		if body.Revision != nil && *body.Revision != roster.Revision {
			WriteError(w, r, http.StatusConflict, "revision_mismatch",
				fmt.Sprintf("the party is at revision %d; read it again before queuing", roster.Revision))
			return
		}
		if d.Queue == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "the queue is not wired")
			return
		}
		if roster.Size < 1 {
			WriteError(w, r, http.StatusConflict, "party_empty", "the party has no members to queue")
			return
		}

		// The pool, from the rules in force (03-matchmaker R8). Without rules nothing can say
		// whether a pool exists or what it takes, so the queue is unavailable rather than open.
		var loaded *rules.Rules
		if d.Rules != nil {
			loaded = d.Rules()
		}
		if loaded == nil {
			WriteError(w, r, http.StatusServiceUnavailable, "queue_unavailable",
				"no matchmaking rules are loaded yet; try again shortly")
			return
		}
		// Absent, the rules' default_pool. A pool the rules do not name could never be matched.
		if body.PoolID == "" {
			body.PoolID = loaded.DefaultPool
		}
		pool, known := loaded.Pools[body.PoolID]
		if !known {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", fmt.Sprintf("pool %q is not a pool", body.PoolID))
			return
		}
		settingsKey, err := store.SettingsKey(body.Settings)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		// Settings are a filter, not a hint: a party whose settings the pool does not take is
		// refused rather than queued into a lane nothing will match (R8).
		if !pool.Accepts(settingsKey) {
			WriteError(w, r, http.StatusConflict, "no_pool_for_settings",
				fmt.Sprintf("pool %q does not accept these lobby settings", body.PoolID))
			return
		}
		// R11: a party no match of the pool could hold would sit at the head of its lane for
		// ever, so it is refused here rather than queued.
		if roster.Size > pool.PartyMaxSize {
			WriteError(w, r, http.StatusConflict, "party_too_large",
				fmt.Sprintf("pool %q takes parties of at most %d", body.PoolID, pool.PartyMaxSize))
			return
		}

		// The party's worst-member latency per region (design/43 §3). A figure that cannot be
		// read only costs the choice of region: the party queues for the default one.
		latency, err := partyLatency(r.Context(), d, roster, player.IdentityFrom(r.Context()).Subject, body.Latencies)
		if err != nil {
			latency = nil
		}

		entry, created, err := d.Queue.Enqueue(r.Context(), store.EnqueueRequest{
			PartyID:       partyID,
			PoolID:        body.PoolID,
			Settings:      body.Settings,
			PartySize:     roster.Size,
			RegionLatency: latency,
		})
		switch {
		case errors.Is(err, store.ErrAlreadyMatched):
			WriteError(w, r, http.StatusConflict, "already_matched",
				"the party is already in a match; read GET "+PlayerMatchPath)
			return
		case errors.Is(err, store.ErrInvalidEntry):
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		case err != nil:
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "the party could not be queued")
			return
		}

		// R3: the entry is written first, then Session is asked for forming → queued, with the
		// revision the leader queued at. If Session refuses, the entry this call wrote is
		// withdrawn, so the queue never holds a party Session does not show as queued: one that
		// is launching or in a game, one that changed since that revision, or one Session could
		// not be asked about. A repeat wrote nothing and moves nothing.
		if created && d.States != nil {
			if !moveToQueued(w, r, d, partyID, body.Revision) {
				return
			}
		}

		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		// The answer to a queue is the answer to a read: the ticket, the lane, and where the party
		// stands in it. One shape for both means a client parses one thing, and the position is
		// worth the one read it costs — a queued client's first question is how far back it is.
		out := matchStateResponse{queueView: queueView{
			PartyID:     partyID,
			State:       StateQueued,
			TicketID:    entry.TicketID,
			PoolID:      entry.PoolID,
			SettingsKey: entry.SettingsKey,
			PartySize:   entry.PartySize,
			EnqueuedAt:  &entry.EnqueuedAt,
		}, Created: &created}
		if state, err := d.Queue.DB.PartyState(r.Context(), partyID); err == nil {
			out = stateResponse(partyID, state)
			out.Created = &created
		}
		d.addQueueTimeout(&out)
		writeJSONStatus(w, status, out)
	}
}

// moveToQueued asks Session for forming → queued after this call wrote the party's entry, and
// withdraws the entry if Session refuses. It reports whether the enqueue may answer.
func moveToQueued(w http.ResponseWriter, r *http.Request, d PlayerDeps, partyID string, revision *int) bool {
	err := d.States.Transition(r.Context(), partyID, session.Transition{
		From: session.StateForming, To: session.StateQueued, Revision: revision,
	})
	var conflict *session.StateConflictError
	if err == nil || (errors.As(err, &conflict) && conflict.Current == session.StateQueued) {
		// Already queued is an earlier move whose answer was lost, not a refusal.
		return true
	}
	// The withdraw's own failure changes nothing about the answer: the party is not queued in
	// Session, and the entry is the truth the next enqueue or cancel corrects.
	_, _ = d.Queue.DB.Cancel(r.Context(), partyID)

	var stale *session.RevisionMismatchError
	switch {
	case errors.As(err, &stale):
		WriteError(w, r, http.StatusConflict, "revision_mismatch",
			fmt.Sprintf("the party is at revision %d; read it again before queuing", stale.Current))
	case errors.As(err, &conflict):
		WriteError(w, r, http.StatusConflict, "party_locked",
			fmt.Sprintf("the party is %s and cannot queue until it is forming again", conflict.Current))
	case errors.Is(err, session.ErrPartyNotFound):
		WriteError(w, r, http.StatusNotFound, "not_found", "no such party")
	default:
		WriteError(w, r, http.StatusServiceUnavailable, "queue_unavailable",
			"session could not be told the party is queued; nothing was queued, try again")
	}
	return false
}

// addQueueTimeout sets queue_timeout_at on a queued answer: enqueued_at plus the pool's max_wait,
// or MATCHMAKER_QUEUE_MAX_WAIT when that is set (§7.1, R15). A pool the rules no longer name, or
// one with no max_wait, leaves it out rather than inventing one.
func (d PlayerDeps) addQueueTimeout(out *matchStateResponse) {
	if out.State != StateQueued || out.EnqueuedAt == nil {
		return
	}
	maxWait := d.MaxWait
	if maxWait <= 0 && d.Rules != nil {
		if loaded := d.Rules(); loaded != nil {
			if pool, ok := loaded.Pools[out.PoolID]; ok {
				maxWait = pool.MaxWait()
			}
		}
	}
	if maxWait <= 0 {
		return
	}
	at := out.EnqueuedAt.Add(maxWait)
	out.QueueTimeoutAt = &at
}

// MatchState answers GET /api/player/match: where the caller's party stands.
//
// `queued` carries the ticket, the lane and the party's place in it; `in_match` carries the match
// id and the descriptor a client connects with; `idle` says the party holds no live entry. A
// member may read it — not only the leader — because every member of a party needs to know that
// its match was found: a `match.found` event only tells a client to read now, and this read is
// where a client that missed the event, or polls, learns it (see services/matchmaker/README.md).
func MatchState(d PlayerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		partyID, ok := partyIDParam(w, r)
		if !ok {
			return
		}
		roster, ok := readRoster(w, r, d, partyID)
		if !ok {
			return
		}
		if !requireMember(w, r, roster) {
			return
		}
		if d.Queue == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "the queue is not wired")
			return
		}

		state, err := d.Queue.DB.PartyState(r.Context(), partyID)
		if err != nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "the party's place could not be read")
			return
		}
		out := stateResponse(partyID, state)
		d.addQueueTimeout(&out)
		writeJSONStatus(w, http.StatusOK, out)
	}
}

// stateResponse renders a party's place as the client reads it. It is separate from the handler so
// the store's shape and the wire shape stay recognisably different things: one entry, one state.
func stateResponse(partyID string, state store.PartyState) matchStateResponse {
	if state.Idle() {
		return matchStateResponse{queueView: queueView{PartyID: partyID, State: StateIdle}}
	}
	entry := state.Entry
	// A claimed entry is still a party waiting for a match, from the client's point of view: the
	// server is reserving one for it. It has no position, which is the only difference.
	out := matchStateResponse{queueView: queueView{
		PartyID:     partyID,
		State:       StateQueued,
		TicketID:    entry.TicketID,
		PoolID:      entry.PoolID,
		SettingsKey: entry.SettingsKey,
		PartySize:   entry.PartySize,
		EnqueuedAt:  &entry.EnqueuedAt,
		Position:    state.Position,
	}}
	if waited := state.Waited.Seconds(); waited > 0 {
		out.WaitedSeconds = &waited
	}
	if state.Match != nil {
		// A matched party's answer is the match and nothing about the queue: the ticket, the lane
		// and the place it held are all in the past.
		return matchStateResponse{
			queueView: queueView{PartyID: partyID, State: StateInMatch},
			Match: &matchView{
				MatchID:    state.Match.MatchID,
				Status:     state.Match.Status,
				Transport:  state.Match.Transport,
				Region:     state.Match.Region,
				Descriptor: state.Match.Descriptor,
			},
		}
	}
	return out
}

// CancelMatch answers DELETE /api/player/match: the leader withdraws the party's queue entry.
//
// It is idempotent, and it is safe against formation: a party whose match has just been written is
// refused with the store's ErrAlreadyMatched (409 already_matched) rather than cancelled, and one
// whose match is being placed is refused with 409 match_in_progress. A party whose entry was
// already cancelled answers 200 with cancelled=false.
func CancelMatch(d PlayerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		partyID, ok := partyIDParam(w, r)
		if !ok {
			return
		}
		roster, ok := readRoster(w, r, d, partyID)
		if !ok {
			return
		}
		if !requireLeader(w, r, roster) {
			return
		}
		if d.Queue == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "the queue is not wired")
			return
		}

		got, err := d.Queue.DB.Cancel(r.Context(), partyID)
		switch {
		case errors.Is(err, store.ErrAlreadyMatched):
			WriteError(w, r, http.StatusConflict, "already_matched",
				"the party is already in a match; nothing was cancelled")
			return
		case errors.Is(err, store.ErrMatchInProgress):
			WriteError(w, r, http.StatusConflict, "match_in_progress",
				"the party is being matched; retry, or read GET "+PlayerMatchPath)
			return
		case errors.Is(err, store.ErrNotFound):
			WriteError(w, r, http.StatusNotFound, "not_found", "the party has nothing queued")
			return
		case err != nil:
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "the party could not be withdrawn")
			return
		}
		// R9: the entry is withdrawn first, then the party goes queued → forming. A repeat makes
		// the move too, which is what lets a retry finish a cancel whose move Session missed; a
		// party already elsewhere needs nothing, and a party that is gone has nothing to move.
		if d.States != nil {
			err := d.States.Transition(r.Context(), partyID, session.Transition{From: session.StateQueued, To: session.StateForming})
			if err != nil && !errors.Is(err, session.ErrStateConflict) && !errors.Is(err, session.ErrPartyNotFound) {
				WriteError(w, r, http.StatusBadGateway, "session_unavailable",
					"the entry is withdrawn but session was not told; cancel again to finish")
				return
			}
		}
		writeJSONStatus(w, http.StatusOK, cancelResponse{
			PartyID:   partyID,
			State:     StateIdle,
			TicketID:  got.Entry.TicketID,
			Cancelled: got.Cancelled,
		})
	}
}

// credentialKind names what a credential is, so a client can tell this claim from another kind a
// transport might hand out later (§7.1).
const credentialKind = "placement_claim"

// MatchTicket answers POST /api/player/match/ticket: a fresh credential for the caller's live
// match (03-matchmaker §7.1, R21). It is the reconnect path. The answer is the read's match view
// with the credential filled in, so a reconnecting client is told the same match and placement the
// read tells it, and only the credential is new.
//
// The caller is the token's subject and nothing else: any player the match was formed with may
// ask, whichever party they are in now, and the ticket names that player only (R25). No party id
// is taken, because a match, not a party, is what the player is joining. 404 no_match is a player
// in no live match; 409 match_ended is a match that is over, by the queue's record or the
// Allocator's.
func MatchTicket(d PlayerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := player.IdentityFrom(r.Context())
		if id == nil {
			WriteError(w, r, http.StatusUnauthorized, player.ReasonMissingToken, player.MessageFor(player.ReasonMissingToken))
			return
		}
		// No body is needed; one that is sent must be an empty object or carry only host_key, so a
		// client that thinks it is naming a match or a party is told it is not. host_key is the
		// p2p_host room host's Ed25519 public key (docs/p2p-wire-contract.md §3.2).
		var body struct {
			HostKey string `json:"host_key"`
		}
		if err := decode(r, &body); err != nil && !errors.Is(err, io.EOF) {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if d.Queue == nil || d.Tickets == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "the ticket route is not wired")
			return
		}

		m, err := d.Queue.DB.PlayerMatch(r.Context(), id.Subject)
		switch {
		case errors.Is(err, store.ErrNotFound):
			WriteError(w, r, http.StatusNotFound, "no_match", "you are not in a live match")
			return
		case errors.Is(err, store.ErrMatchEnded):
			WriteError(w, r, http.StatusConflict, "match_ended", "your match has ended; read GET "+PlayerMatchPath)
			return
		case err != nil:
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "your match could not be read")
			return
		}

		var ticket allocation.Ticket
		if body.HostKey == "" {
			ticket, err = d.Tickets.Ticket(r.Context(), m.MatchID, id.Subject)
		} else if hk, ok := d.Tickets.(HostTicketMinter); ok {
			ticket, err = hk.TicketWithKey(r.Context(), m.MatchID, id.Subject, body.HostKey)
		} else {
			WriteError(w, r, http.StatusConflict, "not_p2p", "host_key is only for a p2p_host match")
			return
		}
		var refused *allocation.RefusedError
		if errors.As(err, &refused) {
			switch refused.Code {
			case "not_host":
				WriteError(w, r, http.StatusForbidden, "not_host", "you are not this match's host")
				return
			case "host_key_required":
				WriteError(w, r, http.StatusConflict, "host_key_required", "you host this match: send host_key to get a host claim")
				return
			case "not_p2p":
				WriteError(w, r, http.StatusConflict, "not_p2p", "host_key is only for a p2p_host match")
				return
			case "invalid_request":
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "host_key must be the base64url (unpadded) 32-byte Ed25519 public key")
				return
			}
		}
		switch {
		case errors.Is(err, allocation.ErrMatchOver):
			WriteError(w, r, http.StatusConflict, "match_ended", "your match has ended; read GET "+PlayerMatchPath)
			return
		case errors.Is(err, allocation.ErrUnavailable):
			WriteError(w, r, http.StatusBadGateway, "allocator_unavailable", "a credential could not be minted; try again")
			return
		case err != nil:
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "a credential could not be minted")
			return
		}

		writeJSONStatus(w, http.StatusOK, matchView{
			MatchID:    m.MatchID,
			Status:     m.Status,
			Transport:  m.Transport,
			Region:     m.Region,
			Descriptor: m.Descriptor,
			Credential: &credentialView{Kind: credentialKind, Value: ticket.Value, ExpiresAt: ticket.ExpiresAt},
		})
	}
}

// partyIDParam reads ?party_id= and refuses anything that is not a UUID. It is a query parameter
// rather than a path segment because all three methods are the same resource: design/19 MM-5
// names one path, `/api/player/match`, for enqueue, read and cancel.
func partyIDParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	raw := r.URL.Query().Get("party_id")
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_request", "party_id must be a UUID, as a query parameter")
		return "", false
	}
	return id.String(), true
}

// readRoster asks Session who is in the party. A party Session does not hold is 404; a Session
// that cannot be reached is 502, because the answer is unknown rather than no; anything else is
// this service's own error, and it does not pretend the party is the problem.
func readRoster(w http.ResponseWriter, r *http.Request, d PlayerDeps, partyID string) (session.Roster, bool) {
	if d.Roster == nil {
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "the party read is not wired")
		return session.Roster{}, false
	}
	got, err := d.Roster.Roster(r.Context(), partyID)
	switch {
	case errors.Is(err, session.ErrPartyNotFound):
		WriteError(w, r, http.StatusNotFound, "not_found", "no such party")
		return session.Roster{}, false
	case errors.Is(err, session.ErrUnavailable):
		WriteError(w, r, http.StatusBadGateway, "session_unavailable", "session could not be asked who is in the party")
		return session.Roster{}, false
	case err != nil:
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "the party could not be read")
		return session.Roster{}, false
	}
	// A body that answers for another party is not a roster of this one; trusting it would let a
	// misconfigured Session (or something between the two) authorise the wrong party.
	if got.PartyID != "" && got.PartyID != partyID {
		WriteError(w, r, http.StatusBadGateway, "session_unavailable", "session answered for another party")
		return session.Roster{}, false
	}
	return got, true
}

// requireLeader is the queue's own rule (MM-5: the party's leader queues it and cancels it). A
// member who is not the leader is 403: presenting the token again changes nothing.
func requireLeader(w http.ResponseWriter, r *http.Request, roster session.Roster) bool {
	id := player.IdentityFrom(r.Context())
	if id == nil {
		WriteError(w, r, http.StatusUnauthorized, player.ReasonMissingToken, player.MessageFor(player.ReasonMissingToken))
		return false
	}
	if roster.LeaderID != id.Subject {
		WriteError(w, r, http.StatusForbidden, "forbidden", "only the party's leader may queue or cancel it")
		return false
	}
	return true
}

// requireMember is the read's rule: every member of a party may see its state, and nobody else.
// A caller who is not in the party is 403 — the party exists, and it is not theirs.
func requireMember(w http.ResponseWriter, r *http.Request, roster session.Roster) bool {
	id := player.IdentityFrom(r.Context())
	if id == nil {
		WriteError(w, r, http.StatusUnauthorized, player.ReasonMissingToken, player.MessageFor(player.ReasonMissingToken))
		return false
	}
	if !slices.Contains(roster.Players, id.Subject) {
		WriteError(w, r, http.StatusForbidden, "forbidden", "you are not in that party")
		return false
	}
	return true
}
