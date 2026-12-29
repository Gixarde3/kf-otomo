// Handlers is the seam between the route table and the code behind each route, the same
// shape as Config's.
//
// Routes() states which paths exist and which identity domain may call them; Handlers
// states which of them are implemented. A route with no entry here stays behind
// NotImplemented, so the 501 placeholders shrink one ticket at a time without the route
// table, or the boundaries it encodes, moving.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/experiments"
	"github.com/otomo-live/otomo/services/session/internal/ext"
	"github.com/otomo-live/otomo/services/session/internal/rank"
	"github.com/otomo-live/otomo/services/session/internal/rules"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// ProfileStore is the part of the store the profile handlers use. *store.DB implements
// it; handler tests supply a fake so the status mapping can be checked without Postgres.
type ProfileStore interface {
	InitProfile(ctx context.Context, playerID uuid.UUID, provisional func() string) (store.Profile, bool, error)
	GetProfile(ctx context.Context, playerID uuid.UUID) (store.Profile, error)
	RenameProfile(ctx context.Context, playerID uuid.UUID, name string, cooldown time.Duration) (store.Profile, error)
	// RenameProfileUnique is RenameProfile that also refuses a bare name another player holds
	// (names.unique), with store.ErrNameTaken.
	RenameProfileUnique(ctx context.Context, playerID uuid.UUID, name string, cooldown time.Duration) (store.Profile, error)
	// CheckName is the read-only half of a rename, for GET /names/check.
	CheckName(ctx context.Context, playerID uuid.UUID, name string, cooldown time.Duration, unique bool) (store.NameCheck, error)
}

// Handlers carries everything a route handler needs from outside this package. A nil
// field leaves the routes that need it failing closed with a 500, never panicking.
type Handlers struct {
	Profiles ProfileStore
	Log      *slog.Logger

	// Rules is where handlers read the game rules on each request. Nil means the
	// compiled-in defaults.
	Rules rules.Source

	// Events and Hub serve the long-poll: Events reads a player's stream and Hub holds
	// this instance's waiting polls. EventHold is how long a poll waits; zero means 25 s.
	Events EventReader
	// History is the staff timeline's read of a player's stream.
	History   EventHistory
	Hub       *events.Hub
	EventHold time.Duration

	// Parties is the party store, and Publisher sends the events a committed party
	// change owes. A nil Publisher publishes nothing.
	Parties   PartyStore
	Publisher Publisher

	// Launcher finishes a lobby launch after it is committed, and Tickets issues fresh
	// join tickets (LB-3). Nil leaves both launch routes at 503 launch_unavailable.
	Launcher Launcher
	Tickets  TicketIssuer

	// Admin is the store behind the staff routes (SE-7).
	Admin AdminStore
	// LinkedAccounts reads a player's sign-in methods from Auth for the staff player detail
	// (design/21 §9). Nil, or any failure, leaves linked_accounts null, which the
	// page shows as unavailable; the rest of the detail is unaffected.
	LinkedAccounts LinkedAccountsReader

	// Friends is the friend and block store (SE-5), and Limits counts friend requests
	// (SES-C5). A nil Limits applies no limit.
	Friends FriendStore
	Limits  RateLimiter

	// FriendIDs lists a player's accepted friends, for the profile.renamed event a rename
	// sends them. Nil sends it to party members only.
	FriendIDs FriendIDs

	// Invites is the friend-invitation store: a shareable code that makes its redeemer and
	// owner friends. Limits counts redeem attempts. Nil answers the invite routes 500.
	Invites FriendInviteStore

	// Follows is the asymmetric follow store: one player follows another without
	// consent, and the two lists read either direction. Nil answers those routes 500,
	// as a missing dependency does everywhere else.
	Follows FollowStore

	// Presence records heartbeats and reads member presence (SE-3). Nil answers the
	// heartbeat 500 and leaves GET /party without statuses.
	Presence PresenceService

	// Match is the Matchmaker's view of parties on the internal listener. Nil
	// answers those routes 501.
	Match MatchStateStore

	// Returns brings a lobby back from its match when the Allocator's callback says the
	// allocation ended (LB-4). Nil answers the callback 500, so the Allocator retries.
	Returns Returner

	// Loadouts keeps players' loadouts and LoadoutRules checks them (LO-4). Either nil
	// answers the loadout routes 503 loadout_unavailable.
	Loadouts     LoadoutStore
	LoadoutRules LoadoutRules

	// Ranks keeps players' battle points and RankRules is the ladder they are read
	// against (internal/rank). A nil Ranks answers the rank routes 500; a nil RankRules
	// means the compiled-in ladder.
	Ranks     RankStore
	RankRules rank.Source

	// Display keeps the item a player shows in each display slot, and DisplayItems is the
	// economy read that decides whether a slot may point at one: the item's catalogue entry,
	// and whether the player holds it. A nil Display answers every display route 500. A nil
	// DisplayItems leaves the reads working — a stored pointer needs no catalogue — and makes a
	// set answer 503 display_unavailable, because ownership cannot be established without it.
	Display      DisplayStore
	DisplayItems DisplayItems

	// Exts applies the platform's writes to a player's extension fields, and ExtRules is
	// the ext.session.player document they are validated against (internal/ext). A nil
	// Exts answers the internal route 500; a nil ExtRules means the compiled-in default,
	// which declares nothing — so a non-empty write is refused rather than stored
	// unvalidated.
	Exts     ExtStore
	ExtRules ext.Source

	// Ages keeps players' age and consent state (design/41 §3). Nil answers the age routes
	// 500. AgeTrustClient is SESSION_AGE_TRUST_CLIENT: whether a player's own client may set
	// any state and record consent, rather than only declare a minor.
	Ages           AgeStore
	AgeTrustClient bool

	// DataRequests records export and erasure requests, and DataRequestSteps names the
	// services a request of each kind runs (internal/privacy.Steps). Either nil answers the
	// request routes 503 data_requests_unavailable. EraseCooldown and ExportInterval are
	// SESSION_DATA_ERASE_COOLDOWN and SESSION_DATA_EXPORT_INTERVAL; zero is no cool-down and no
	// interval (session.go sets both from the configuration, 72 h and 24 h by default).
	DataRequests     DataRequestStore
	DataRequestSteps func(kind string) []string
	EraseCooldown    time.Duration
	ExportCooldown   time.Duration
	ExportInterval   time.Duration

	// Now is the clock the request routes read; nil is time.Now.
	Now func() time.Time
	// Experiments is the `experiments` document in force (design/37 §10), and ExperimentData
	// keeps exposures and reads the computed days. A nil Experiments serves no experiments; a
	// nil ExperimentData answers the exposure and results routes 500.
	Experiments    experiments.Source
	ExperimentData ExperimentStore
	// ExperimentChannel is the release channel this Session serves (SESSION_RULES_CHANNEL),
	// which an eligibility expression reads as player.channel.
	ExperimentChannel string
}

// For returns the handler for rt's pattern, or NotImplemented when the pattern has no
// implementation yet. A nil *Handlers is valid and returns NotImplemented for every
// route, which keeps the server tests that assert the 501 placeholders working.
func (h *Handlers) For(rt Route) http.Handler {
	if h == nil {
		return http.HandlerFunc(NotImplemented)
	}
	if handler, ok := h.implemented()[rt.Pattern()]; ok {
		return handler
	}
	return http.HandlerFunc(NotImplemented)
}

// implemented maps a ServeMux pattern to its handler. For is called once per route while
// the mux is built, so building the map on each call costs nothing that matters.
func (h *Handlers) implemented() map[string]http.Handler {
	return map[string]http.Handler{
		http.MethodPost + " " + PlayerPrefix + "/me/init": http.HandlerFunc(h.initProfile),
		http.MethodGet + " " + PlayerPrefix + "/me":       http.HandlerFunc(h.getProfile),
		http.MethodPatch + " " + PlayerPrefix + "/me":     http.HandlerFunc(h.renameProfile),

		http.MethodGet + " " + PlayerPrefix + "/events": http.HandlerFunc(h.pollEvents),

		http.MethodGet + " " + PlayerPrefix + "/loadout":        http.HandlerFunc(h.getLoadout),
		http.MethodPut + " " + PlayerPrefix + "/loadout":        http.HandlerFunc(h.putLoadout),
		http.MethodGet + " " + PlayerPrefix + "/party/loadouts": http.HandlerFunc(h.partyLoadouts),

		http.MethodGet + " " + PlayerPrefix + "/display":           http.HandlerFunc(h.getDisplay),
		http.MethodPut + " " + PlayerPrefix + "/display/{slot}":    http.HandlerFunc(h.setDisplay),
		http.MethodDelete + " " + PlayerPrefix + "/display/{slot}": http.HandlerFunc(h.clearDisplay),

		http.MethodGet + " " + PlayerPrefix + "/rank":             http.HandlerFunc(h.getRank),
		http.MethodGet + " " + PlayerPrefix + "/rank/{rule_type}": http.HandlerFunc(h.getOneRank),
		http.MethodGet + " " + PlayerPrefix + "/rank/board":       http.HandlerFunc(h.getRankBoard),

		http.MethodPost + " " + PlayerPrefix + "/presence/heartbeat": http.HandlerFunc(h.heartbeat),

		http.MethodGet + " " + PlayerPrefix + "/experiments":                        http.HandlerFunc(h.getAssignments),
		http.MethodPost + " " + PlayerPrefix + "/experiments/{experiment}/exposure": http.HandlerFunc(h.recordExposure),
		http.MethodGet + " " + StaffPrefix + "/experiments":                         http.HandlerFunc(h.listExperiments),
		http.MethodGet + " " + StaffPrefix + "/experiments/{id}/results":            http.HandlerFunc(h.experimentResults),

		http.MethodGet + " " + PlayerPrefix + "/friends":                               http.HandlerFunc(h.listFriends),
		http.MethodPost + " " + PlayerPrefix + "/friends/requests":                     http.HandlerFunc(h.requestFriend),
		http.MethodPost + " " + PlayerPrefix + "/friends/requests/{player_id}/accept":  http.HandlerFunc(h.acceptFriend),
		http.MethodPost + " " + PlayerPrefix + "/friends/requests/{player_id}/decline": http.HandlerFunc(h.declineFriend),
		http.MethodDelete + " " + PlayerPrefix + "/friends/{player_id}":                http.HandlerFunc(h.removeFriend),
		http.MethodGet + " " + PlayerPrefix + "/friends/invite":                        http.HandlerFunc(h.getFriendInvite),
		http.MethodPost + " " + PlayerPrefix + "/friends/invite/rotate":                http.HandlerFunc(h.rotateFriendInvite),
		http.MethodGet + " " + PlayerPrefix + "/names/check":                           http.HandlerFunc(h.checkName),
		http.MethodPost + " " + PlayerPrefix + "/friends/invite/redeem":                http.HandlerFunc(h.redeemFriendInvite),
		http.MethodGet + " " + PlayerPrefix + "/blocks":                                http.HandlerFunc(h.listBlocks),
		http.MethodPost + " " + PlayerPrefix + "/blocks/{player_id}":                   http.HandlerFunc(h.blockPlayer),
		http.MethodDelete + " " + PlayerPrefix + "/blocks/{player_id}":                 http.HandlerFunc(h.unblockPlayer),

		http.MethodPost + " " + PlayerPrefix + "/follows":               http.HandlerFunc(h.followPlayer),
		http.MethodDelete + " " + PlayerPrefix + "/follows/{player_id}": http.HandlerFunc(h.unfollowPlayer),
		http.MethodGet + " " + PlayerPrefix + "/follows/followers":      http.HandlerFunc(h.listFollowers),
		http.MethodGet + " " + PlayerPrefix + "/follows/following":      http.HandlerFunc(h.listFollowing),
		http.MethodGet + " " + PlayerPrefix + "/follows/count":          http.HandlerFunc(h.followCount),

		http.MethodGet + " " + StaffPrefix + "/players":                     http.HandlerFunc(h.listPlayers),
		http.MethodGet + " " + StaffPrefix + "/players/{id}":                http.HandlerFunc(h.getPlayer),
		http.MethodGet + " " + StaffPrefix + "/players/{id}/timeline":       http.HandlerFunc(h.playerTimeline),
		http.MethodPost + " " + StaffPrefix + "/parties/{party_id}/disband": http.HandlerFunc(h.forceDisband),
		http.MethodGet + " " + StaffPrefix + "/audit":                       http.HandlerFunc(h.listAudit),

		http.MethodGet + " " + PlayerPrefix + "/me/age": http.HandlerFunc(h.getMyAge),
		http.MethodPut + " " + PlayerPrefix + "/me/age": http.HandlerFunc(h.setMyAge),

		http.MethodPost + " " + PlayerPrefix + "/me/data-requests":                    http.HandlerFunc(h.createMyDataRequest),
		http.MethodGet + " " + PlayerPrefix + "/me/data-requests":                     http.HandlerFunc(h.listMyDataRequests),
		http.MethodDelete + " " + PlayerPrefix + "/me/data-requests/{request_id}":     http.HandlerFunc(h.cancelMyDataRequest),
		http.MethodGet + " " + PlayerPrefix + "/me/data-requests/{request_id}/bundle": http.HandlerFunc(h.myDataRequestBundle),
		http.MethodPut + " " + StaffPrefix + "/players/{id}/age":                      http.HandlerFunc(h.staffSetAge),
		http.MethodPost + " " + StaffPrefix + "/players/{id}/data-requests":           http.HandlerFunc(h.staffCreateDataRequest),
		http.MethodGet + " " + StaffPrefix + "/data-requests":                         http.HandlerFunc(h.staffListDataRequests),
		http.MethodGet + " " + StaffPrefix + "/data-requests/{request_id}":            http.HandlerFunc(h.staffGetDataRequest),
		http.MethodGet + " " + StaffPrefix + "/data-requests/{request_id}/bundle":     http.HandlerFunc(h.staffDataRequestBundle),
		http.MethodPost + " " + StaffPrefix + "/data-requests/{request_id}/cancel":    http.HandlerFunc(h.staffCancelDataRequest),
		http.MethodPost + " " + StaffPrefix + "/data-requests/{request_id}/retry":     http.HandlerFunc(h.staffRetryDataRequest),

		http.MethodPost + " " + PlayerPrefix + "/party":                             http.HandlerFunc(h.createParty),
		http.MethodGet + " " + PlayerPrefix + "/party":                              http.HandlerFunc(h.getParty),
		http.MethodPost + " " + PlayerPrefix + "/party/invites":                     http.HandlerFunc(h.inviteToParty),
		http.MethodPost + " " + PlayerPrefix + "/party/invites/{invite_id}/accept":  http.HandlerFunc(h.acceptInvite),
		http.MethodPost + " " + PlayerPrefix + "/party/invites/{invite_id}/decline": http.HandlerFunc(h.declineInvite),
		http.MethodPost + " " + PlayerPrefix + "/party/leave":                       http.HandlerFunc(h.leaveParty),
		http.MethodPost + " " + PlayerPrefix + "/party/kick/{player_id}":            http.HandlerFunc(h.kickFromParty),
		http.MethodPost + " " + PlayerPrefix + "/party/promote/{player_id}":         http.HandlerFunc(h.promoteInParty),
		http.MethodPatch + " " + PlayerPrefix + "/party/settings":                   http.HandlerFunc(h.updateSettings),
		http.MethodPost + " " + PlayerPrefix + "/party/ready":                       http.HandlerFunc(h.setReady),
		http.MethodPost + " " + PlayerPrefix + "/party/launch":                      http.HandlerFunc(h.launchParty),
		http.MethodPost + " " + PlayerPrefix + "/party/launch/ticket":               http.HandlerFunc(h.launchTicket),
	}
}

// rules returns the rules in force for this request.
func (h *Handlers) rules() *rules.Rules {
	if h.Rules == nil {
		return rules.Static{}.Current()
	}
	return h.Rules.Current()
}

// internalError renders the one 500 shape and logs the cause with the request ID. The
// error itself never reaches the client: a database error can name a table or a row.
func (h *Handlers) internalError(w http.ResponseWriter, r *http.Request, err error) {
	if h.Log != nil {
		h.Log.LogAttrs(r.Context(), slog.LevelError, "session request failed",
			slog.String("error", err.Error()),
			slog.String("request_id", RequestID(r.Context())),
		)
	}
	WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
}

// decodeBody reads one JSON object of at most max bytes into v. Unknown fields and
// trailing data are refused. On failure it has already written the 400 and returns false.
func decodeBody(w http.ResponseWriter, r *http.Request, max int64, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, max)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			WriteError(w, r, http.StatusRequestEntityTooLarge, "body_too_large", "request body is too large")
			return false
		}
		WriteError(w, r, http.StatusBadRequest, "invalid_body", "request body is not valid JSON")
		return false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		WriteError(w, r, http.StatusBadRequest, "invalid_body", "request body must contain a single JSON object")
		return false
	}
	return true
}

// writeJSON writes v as the response body. It is the success-path counterpart to
// WriteError and, like it, takes exclusive ownership of the response.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
