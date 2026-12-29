package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/economy"
	"github.com/otomo-live/otomo/services/matchmaker/internal/player"
	"github.com/otomo-live/otomo/services/matchmaker/internal/session"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// RosterSource builds the signed roster of a p2p_host match. *roster.Builder implements it.
type RosterSource interface {
	Signed(ctx context.Context, matchID string) (json.RawMessage, error)
}

// p2pTransport is the peer-hosted transport's wire name (design 31).
const p2pTransport = "p2p_host"

// MatchRoster serves GET /api/player/match/{match_id}/roster: the Allocator-signed roster of the
// caller's own peer-hosted match ({roster, payload, kid, signature}, docs/p2p-wire-contract.md
// §3.4). The host reads it before it hosts and every peer when it joins; both verify the
// signature with the placement-claim JWKS.
//
// Only a player of the match may read it, and only while it is live: 404 no_match for a match
// that is not the caller's current one (whether it exists is not told), 409 match_ended, 409
// not_p2p for a dedicated match, 502 roster_unavailable when Session, Economy or the Allocator
// could not be asked (retry), 409 with the Allocator's code for its refusals.
func MatchRoster(d PlayerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := player.IdentityFrom(r.Context())
		if id == nil {
			WriteError(w, r, http.StatusUnauthorized, player.ReasonMissingToken, player.MessageFor(player.ReasonMissingToken))
			return
		}
		want, err := uuid.Parse(r.PathValue("match_id"))
		if err != nil || want == uuid.Nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "match_id must be a UUID")
			return
		}
		if d.Queue == nil || d.Rosters == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "the roster route is not wired")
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
		if !strings.EqualFold(m.MatchID, want.String()) {
			WriteError(w, r, http.StatusNotFound, "no_match", "you are not in that match")
			return
		}
		if m.Transport != p2pTransport {
			WriteError(w, r, http.StatusConflict, "not_p2p", "a roster is served for a p2p_host match only")
			return
		}

		envelope, err := d.Rosters.Signed(r.Context(), m.MatchID)
		var refused *allocation.RefusedError
		switch {
		case err == nil:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(envelope)
		case errors.Is(err, allocation.ErrMatchOver):
			WriteError(w, r, http.StatusConflict, "match_ended", "your match has ended; read GET "+PlayerMatchPath)
		case errors.As(err, &refused) && refused.Code != "":
			WriteError(w, r, http.StatusConflict, refused.Code, "the roster could not be signed: "+refused.Code)
		case isUnavailable(err):
			WriteError(w, r, http.StatusBadGateway, "roster_unavailable", "the roster could not be gathered; try again")
		default:
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "the roster could not be built")
		}
	}
}

// isUnavailable is any dependency that could not be asked, as opposed to one that answered no.
func isUnavailable(err error) bool {
	return errors.Is(err, allocation.ErrUnavailable) || errors.Is(err, session.ErrUnavailable) ||
		errors.Is(err, economy.ErrUnavailable)
}
