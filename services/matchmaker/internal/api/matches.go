// The match lifecycle routes: the Allocator registers a match and its roster, and a game
// server reports the match ended. The end is what makes the platform's match claim due: the
// claim is built from the registered roster, never from a request body, and Economy is told
// about it from a durable pending state so a crash cannot lose it. The Allocator's outbox also
// calls the ended route, to close a match this service formed; that end frees the parties and
// never makes a claim due.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/metrics"
	"github.com/otomo-live/otomo/services/matchmaker/internal/servicekey"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// MatchStore is the part of the store the routes below use. It is an interface so a handler
// test can answer without Postgres; store.Matches is the only implementation.
type MatchStore interface {
	// Register records a match and its roster, reporting whether this call created it.
	Register(ctx context.Context, matchID, source string, players []string) (store.RegisterResult, error)
	// End records that a match ended, once.
	End(ctx context.Context, matchID string) (store.EndResult, error)
	// Players answers the players a formed match was given, or store.ErrMatchNotFound when
	// this service never formed it.
	Players(ctx context.Context, matchID string) ([]string, error)
}

// PlacedMatches ends a match this service formed, when the Allocator ends the allocation it runs
// on. *store.DB is the implementation.
type PlacedMatches interface {
	// EndPlaced ends the match if it is active on allocationID and returns the parties it freed.
	EndPlaced(ctx context.Context, matchID, allocationID, reason string) ([]string, error)
	// MatchPool names the pool a match was formed in, for the ended count's label.
	MatchPool(ctx context.Context, matchID string) (string, error)
}

// ReturnNotifier tells a party's members that their match has ended. *session.Client is the
// implementation.
type ReturnNotifier interface {
	MatchReturned(ctx context.Context, matchID, partyID, reason string) error
}

// Deps is what the handlers need.
type Deps struct {
	// Matches is the match registry. Nil is refused at request time rather than panicking, the
	// same way a missing key set is refused: a server without one is a programming error, not
	// an open door.
	Matches MatchStore
	// Placed and Returns serve the Allocator's end of a formed match: the first closes it, the
	// second tells each party it freed. Nil Placed is refused the same way a nil Matches is.
	Placed  PlacedMatches
	Returns ReturnNotifier
	// Series counts what the Allocator's end did (03-matchmaker §10). Nil counts nothing.
	Series *metrics.Series
	// Subjects serves a player's export and erasure (design/41). Nil is refused at request time.
	Subjects SubjectStore
	Logger   *slog.Logger
}

// registerBody is the body of POST /internal/matchmaker/matches.
//
// The match id is the caller's, not ours: the Allocator names the match, hands the same id to
// the game server, and a server that minted its own here would give one match two identities.
// `source` is required for the same reason Economy requires it on a claim — it is how an audit
// tells a live match from one a job rebuilt.
type registerBody struct {
	MatchID   string   `json:"match_id"`
	PlayerIDs []string `json:"player_ids"`
	Source    string   `json:"source"`
}

// registerResponse answers a registration: the id, whether this call is what created it, and
// the roster as registered. A replay answers the same roster with created=false, so a caller
// retrying its own request can see that nothing was written.
type registerResponse struct {
	MatchID   string   `json:"match_id"`
	Created   bool     `json:"created"`
	PlayerIDs []string `json:"player_ids"`
}

// endedBody is the body of POST /internal/matchmaker/matches/{id}/ended.
//
// It is optional, and `player_ids` — the only field it accepts — is *ignored*. That is the
// point of the route rather than an oversight: the roster a reward is paid against is the one
// this service registered, so a game server that sends a roster of its own changes nothing. An
// unknown field is still refused, because a caller sending `players` and believing it counted
// is exactly the caller that needs to be told.
type endedBody struct {
	PlayerIDs []string `json:"player_ids"`
}

// endedResponse answers an end with the roster the claim uses, when the match ended, whether
// an earlier call had already ended it, and what happened to the claim. A second end answers
// already_ended=true with the same roster and the same timestamp: the match ended once, and a
// repeated request cannot change when.
type endedResponse struct {
	MatchID      string   `json:"match_id"`
	PlayerIDs    []string `json:"player_ids"`
	EndedAt      string   `json:"ended_at"`
	AlreadyEnded bool     `json:"already_ended"`
	// Claim is "recorded" when Economy already holds this match's claim, and "pending" when it
	// does not yet: the end is durable and the claim sweep will send it.
	Claim string `json:"claim"`
}

// The two values of endedResponse.Claim.
const (
	claimRecorded = "recorded"
	claimPending  = "pending"
)

// allocatorEndedBody is the Allocator's body on the same route (03-matchmaker §7.5): the match,
// the allocation it ran on, and why the Allocator ended it. Its outbox sends it for every way an
// allocation ends except a release, which is this service handing the server back itself.
type allocatorEndedBody struct {
	MatchID      string `json:"match_id"`
	AllocationID string `json:"allocation_id"`
	Reason       string `json:"reason"`
}

// allocatorEndReasons are the reasons §7.5 names.
var allocatorEndReasons = []string{"ended", "expired", "server_dead", "server_restarted", "host_lost"}

// RegisterMatch registers a match and its roster. It answers 201 when this call created the
// match and 200 when the match was already registered with the same roster; a repeat with a
// *different* roster is 409, because the roster is the fact that authorises a payout and a
// caller that could extend it after the match would be adding a player who was never in it.
//
// Authorisation is the route table's, not this handler's: the route admits the Allocator's role
// only, so a game server's key is refused with 403 before this code runs.
func RegisterMatch(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body registerBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", err.Error())
			return
		}

		matchID, err := uuid.Parse(body.MatchID)
		if err != nil || matchID == uuid.Nil() {
			WriteError(w, r, http.StatusBadRequest, "invalid_match_id", "match_id must be a UUID")
			return
		}
		if body.Source == "" {
			WriteError(w, r, http.StatusBadRequest, "missing_source",
				"source is required: it is how an audit separates a live match from a rebuilt one")
			return
		}
		if len(body.PlayerIDs) == 0 {
			WriteError(w, r, http.StatusBadRequest, "no_players", "player_ids must name at least one player")
			return
		}
		players, err := parsePlayers(body.PlayerIDs)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_player_id", "player_ids must all be UUIDs")
			return
		}

		if d.Matches == nil {
			logRefusal(d, r, "no match store configured; refusing the request")
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}

		result, err := d.Matches.Register(r.Context(), matchID.String(), body.Source, players)
		switch {
		case errors.Is(err, store.ErrRosterConflict):
			WriteError(w, r, http.StatusConflict, "roster_conflict",
				"this match is already registered with a different roster; a roster cannot be extended after a match is registered")
			return
		case errors.Is(err, store.ErrInvalidMatch):
			WriteError(w, r, http.StatusBadRequest, "invalid_match", err.Error())
			return
		case err != nil:
			logRefusal(d, r, "register match: "+err.Error())
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}

		status := http.StatusOK
		if result.Created {
			status = http.StatusCreated
		}
		writeJSONStatus(w, status, registerResponse{
			MatchID:   matchID.String(),
			Created:   result.Created,
			PlayerIDs: result.Players,
		})
	}
}

// MatchEnded serves the one ended path for its two callers. The Allocator's end closes the match
// this service formed (allocatorEnded, below); a game server's end records the match over, which
// makes its claim due. Which of the two a request is comes from the key the guard admitted, never
// from the body, so neither caller can take the other's contract.
//
// For a game server, any player list it sends is ignored and said so in the log: a caller that
// asks for a payout must not be able to author the fact that authorises it, so the roster is
// read from the registry and the request body never reaches the store.
//
// A game server's answer is 200 on the first end and on every repeat, with already_ended telling
// them apart. It does not wait for Economy: the end is persisted first, the claim is emitted from
// a durable pending state by the claim sweep, and a crash between the two loses nothing because
// the pending row is still there to be retried. That is why a repeat changes nothing rather than
// sending a second claim.
func MatchEnded(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		matchID, err := uuid.Parse(r.PathValue("id"))
		if err != nil || matchID == uuid.Nil() {
			WriteError(w, r, http.StatusBadRequest, "invalid_match_id", "the match id in the path must be a UUID")
			return
		}
		if Caller(r.Context()) == servicekey.RoleAllocator {
			allocatorEnded(d, w, r, matchID.String())
			return
		}

		// The body is optional. Anything it carries about players is dropped here, and said so
		// in the log, so nobody has to guess whether it was used.
		var body endedBody
		if err := decode(r, &body); err != nil && !errors.Is(err, io.EOF) {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", err.Error())
			return
		}
		if len(body.PlayerIDs) > 0 && d.Logger != nil {
			d.Logger.Info("ignoring the player list an ending caller sent; the claim uses the registered roster",
				slog.String("request_id", RequestID(r.Context())),
				slog.String("match_id", matchID.String()),
				slog.Int("sent_players", len(body.PlayerIDs)),
			)
		}

		if d.Matches == nil {
			logRefusal(d, r, "no match store configured; refusing the request")
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}

		result, err := d.Matches.End(r.Context(), matchID.String())
		switch {
		case errors.Is(err, store.ErrMatchNotFound):
			WriteError(w, r, http.StatusNotFound, "not_found", "no such match: the platform never registered it")
			return
		case err != nil:
			logRefusal(d, r, "end match: "+err.Error())
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}

		claim := claimPending
		if result.Claimed {
			claim = claimRecorded
		}
		writeJSONStatus(w, http.StatusOK, endedResponse{
			MatchID:      result.MatchID,
			PlayerIDs:    result.Players,
			EndedAt:      result.EndedAt.UTC().Format(time.RFC3339),
			AlreadyEnded: result.AlreadyEnded,
			Claim:        claim,
		})
	}
}

// allocatorEnded closes a formed match because the Allocator ended its allocation, then tells
// each party it freed (§4 step 9).
//
// The answer is 204 for a first delivery, a duplicate and an unknown match alike (§7.5): the
// outbox retries anything else, and a retry of an end that changed nothing would change nothing
// again. A store failure is 500, because then nothing was ended and a retry can still do it.
// Telling the parties follows the commit (R24) and its failure is only logged: the event is a
// notice about a fact already true, and a retry would find the match ended and tell nobody.
func allocatorEnded(d Deps, w http.ResponseWriter, r *http.Request, matchID string) {
	var body allocatorEndedBody
	if err := decode(r, &body); err != nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body must be {match_id, allocation_id, reason}")
		return
	}
	if body.MatchID != matchID {
		WriteError(w, r, http.StatusBadRequest, "invalid_match_id", "match_id must be the match in the path")
		return
	}
	allocation, err := uuid.Parse(body.AllocationID)
	if err != nil || allocation == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "invalid_allocation_id", "allocation_id must be a UUID")
		return
	}
	if !slices.Contains(allocatorEndReasons, body.Reason) {
		WriteError(w, r, http.StatusBadRequest, "invalid_reason", "reason must be ended, expired, server_dead, server_restarted or host_lost")
		return
	}
	if d.Placed == nil {
		logRefusal(d, r, "no formed-match store configured; refusing the request")
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}

	parties, err := d.Placed.EndPlaced(r.Context(), matchID, allocation.String(), body.Reason)
	if err != nil {
		logRefusal(d, r, "end formed match: "+err.Error())
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	// A peer-hosted match has no game server to end it on the registry side: its end is the room's,
	// and the Allocator is the one that reports it. For that transport only, the end is also the
	// claim's: record it from the roster this service formed (never one the caller sends), so the
	// sweep tells Economy who played, with origin p2p_host and the host. A dedicated match keeps the
	// two sides apart (the Allocator's end never reaches the claim registry). A failure is logged,
	// never fatal: the formed match is already closed, and a repeat end records it then.
	transport := ""
	if tp, ok := d.Placed.(interface {
		MatchTransport(ctx context.Context, matchID string) (string, error)
	}); ok {
		transport, _ = tp.MatchTransport(r.Context(), matchID)
	}
	if d.Matches != nil && transport == "p2p_host" {
		if _, err := d.Matches.End(r.Context(), matchID); err != nil && !errors.Is(err, store.ErrMatchNotFound) && d.Logger != nil {
			d.Logger.Warn("could not record a formed match's end for its claim",
				slog.String("request_id", RequestID(r.Context())), slog.String("match_id", matchID), slog.Any("error", err))
		}
	}
	if len(parties) > 0 {
		// The pool is only a label: a read that fails counts the end under no pool rather than
		// failing an end that is already committed.
		pool, _ := d.Placed.MatchPool(r.Context(), matchID)
		d.Series.Match(pool, metrics.MatchEnded)
	}
	for _, partyID := range parties {
		if d.Returns == nil {
			break
		}
		err := d.Returns.MatchReturned(r.Context(), matchID, partyID, body.Reason)
		d.Series.Event(metrics.EventReturned, err)
		if err != nil && d.Logger != nil {
			d.Logger.Warn("could not tell a party its match ended; it reads idle from the match route",
				slog.String("request_id", RequestID(r.Context())),
				slog.String("match_id", matchID),
				slog.String("party_id", partyID),
				slog.Any("error", err),
			)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// matchPlayersResponse answers the roster read: the match, and the players it was formed with.
// `player_ids` is a list even when it is empty, so a reader can iterate it without a nil check
// and a formed-but-empty match is a 200 rather than an absence.
type matchPlayersResponse struct {
	MatchID   string   `json:"match_id"`
	PlayerIDs []string `json:"player_ids"`
}

// MatchPlayers serves GET /internal/matchmaker/matches/{id}/players: who was in a formed match.
//
// It exists for chat and for nothing else. A match channel's audience cannot be stored by chat
// (a party leaves one match and enters another) and cannot be read from Session (a party's
// match_id is cleared when the match ends, while the channel outlives it), so the roster of the
// match is asked of the service that formed it.
//
// 400 invalid_match_id for a path that is not a UUID, 404 match_not_found for an id this service
// never formed. A match with no players is a 200 with an empty list: the match exists, and
// "nobody" is an answer, not a missing route — the difference is what lets chat fail a
// non-member with 403 instead of an outage with 503.
func MatchPlayers(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		matchID, err := uuid.Parse(r.PathValue("id"))
		if err != nil || matchID == uuid.Nil() {
			WriteError(w, r, http.StatusBadRequest, "invalid_match_id", "the match id in the path must be a UUID")
			return
		}

		if d.Matches == nil {
			logRefusal(d, r, "no match store configured; refusing the request")
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}

		players, err := d.Matches.Players(r.Context(), matchID.String())
		switch {
		case errors.Is(err, store.ErrMatchNotFound):
			WriteError(w, r, http.StatusNotFound, "match_not_found",
				"no such match: this service never formed it")
			return
		case err != nil:
			logRefusal(d, r, "read match players: "+err.Error())
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		if players == nil {
			players = []string{}
		}
		writeJSONStatus(w, http.StatusOK, matchPlayersResponse{MatchID: matchID.String(), PlayerIDs: players})
	}
}

// parsePlayers turns the wire's ids into UUID strings, dropping a repeated one. A repeat is not
// an error — a caller assembling a roster from two sources can produce one — but it is one
// player, not two.
func parsePlayers(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	players := make([]string, 0, len(raw))
	for _, text := range raw {
		id, err := uuid.Parse(text)
		if err != nil || id == uuid.Nil() {
			return nil, errors.New("not a UUID: " + text)
		}
		if _, dup := seen[id.String()]; dup {
			continue
		}
		seen[id.String()] = struct{}{}
		players = append(players, id.String())
	}
	return players, nil
}

// writeJSONStatus answers with status and v encoded.
func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// logRefusal writes one line about a refused or failed call when a logger is configured.
func logRefusal(d Deps, r *http.Request, msg string) {
	if d.Logger != nil {
		d.Logger.Error(msg, slog.String("request_id", RequestID(r.Context())), slog.String("path", r.URL.Path))
	}
}
