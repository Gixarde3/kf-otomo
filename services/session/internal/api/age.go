// A player's age and consent state (design/41-player-data-rights.md §3): the player route a
// game's own age question writes, the internal routes chat and the economy read (and a game
// server writes), and the staff correction.
//
// Who may write what is the point of the design. A player's own client is not a trusted
// witness to their age, so by default it may only make the state stricter: declare itself a
// minor. Saying "adult" or recording a guardian's consent from the client is a deployment's
// choice (SESSION_AGE_TRUST_CLIENT), for a game whose age gate lives in the client and is
// accepted as such. A game server (the Matchmaker's key on the internal listener) and staff
// may write any state.

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// AgeStore keeps the age state. *store.DB implements it.
type AgeStore interface {
	GetAge(ctx context.Context, playerID uuid.UUID) (store.Age, error)
	SetAge(ctx context.Context, playerID uuid.UUID, c store.AgeChange) (store.Age, error)
}

// AgeAuditor writes the audit row of a staff correction. *store.DB implements it.
type AgeAuditor interface {
	SetAgeAudited(ctx context.Context, playerID uuid.UUID, c store.AgeChange, e store.Entry) (store.Age, error)
}

// The age routes' internal paths.
const (
	PlayerAgePattern    = "GET /internal/session/players/{player_id}/age"
	PlayerAgeSetPattern = "PUT /internal/session/players/{player_id}/age"
)

const maxAgeBody = 1 << 10

type consentView struct {
	Granted bool       `json:"granted"`
	By      *string    `json:"by"`
	At      *time.Time `json:"at"`
}

type ageView struct {
	SchemaVersion int         `json:"schema_version"`
	PlayerID      string      `json:"player_id"`
	AgeState      string      `json:"age_state"`
	Consent       consentView `json:"consent"`
	Restricted    bool        `json:"restricted"`
	SetBy         *string     `json:"set_by"`
	UpdatedAt     *time.Time  `json:"updated_at"`
}

func viewAge(a store.Age) ageView {
	v := ageView{SchemaVersion: 1, PlayerID: a.PlayerID.String(), AgeState: a.State, Restricted: a.Restricted(),
		Consent: consentView{Granted: a.ConsentGranted, At: a.ConsentAt}, UpdatedAt: a.UpdatedAt}
	if a.ConsentBy != "" {
		by := a.ConsentBy
		v.Consent.By = &by
	}
	if a.SetBy != "" {
		s := a.SetBy
		v.SetBy = &s
	}
	if v.Consent.At != nil {
		t := v.Consent.At.UTC()
		v.Consent.At = &t
	}
	if v.UpdatedAt != nil {
		t := v.UpdatedAt.UTC()
		v.UpdatedAt = &t
	}
	return v
}

type ageRequest struct {
	AgeState string `json:"age_state"`
	Consent  *struct {
		Granted bool   `json:"granted"`
		By      string `json:"by"`
	} `json:"consent"`
	Reason string `json:"reason"`
}

// change turns a request into a store change, or answers 400 and returns false.
func (req ageRequest) change(w http.ResponseWriter, r *http.Request, setBy, defaultBy string) (store.AgeChange, bool) {
	if !store.ValidAgeState(req.AgeState) {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed",
			"age_state must be unknown, minor or verified_adult", map[string]any{"field": "age_state"})
		return store.AgeChange{}, false
	}
	c := store.AgeChange{State: req.AgeState, SetBy: setBy}
	if req.Consent != nil {
		if req.AgeState != store.AgeMinor {
			WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed",
				"consent applies to a minor only", map[string]any{"field": "consent"})
			return store.AgeChange{}, false
		}
		by := req.Consent.By
		if req.Consent.Granted && by == "" {
			by = defaultBy
		}
		if req.Consent.Granted && !store.ValidConsentBy(by) {
			WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed",
				"consent.by must be guardian, platform, staff or game_server", map[string]any{"field": "consent.by"})
			return store.AgeChange{}, false
		}
		c.Consent = &store.ConsentChange{Granted: req.Consent.Granted, By: by}
	}
	return c, true
}

func (h *Handlers) agesReady(w http.ResponseWriter, r *http.Request) bool {
	if h.Ages == nil {
		h.internalError(w, r, errors.New("no age store configured"))
		return false
	}
	return true
}

// getMyAge serves GET /api/player/session/me/age.
func (h *Handlers) getMyAge(w http.ResponseWriter, r *http.Request) {
	if !h.agesReady(w, r) {
		return
	}
	a, err := h.Ages.GetAge(r.Context(), auth.IdentityFrom(r.Context()).PlayerUUID())
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, viewAge(a))
}

// setMyAge serves PUT /api/player/session/me/age. Without SESSION_AGE_TRUST_CLIENT the client
// may only declare a minor (from unknown, or again), with no consent: 403 age_change_forbidden
// for anything else. With it, the client may set any state and grant consent (by guardian or
// platform; staff and game_server are not the client's to claim).
func (h *Handlers) setMyAge(w http.ResponseWriter, r *http.Request) {
	var req ageRequest
	if !decodeBody(w, r, maxAgeBody, &req) {
		return
	}
	if !h.agesReady(w, r) {
		return
	}
	player := auth.IdentityFrom(r.Context()).PlayerUUID()
	c, ok := req.change(w, r, store.SetByPlayer, store.ConsentGuardian)
	if !ok {
		return
	}
	if c.Consent != nil && c.Consent.Granted && c.Consent.By != store.ConsentGuardian && c.Consent.By != store.ConsentPlatform {
		WriteError(w, r, http.StatusForbidden, "age_change_forbidden", "a client may record consent by a guardian or a platform only")
		return
	}
	if !h.AgeTrustClient {
		cur, err := h.Ages.GetAge(r.Context(), player)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		stricter := c.State == store.AgeMinor && c.Consent == nil &&
			(cur.State == store.AgeUnknown || cur.State == store.AgeMinor)
		if !stricter {
			WriteError(w, r, http.StatusForbidden, "age_change_forbidden",
				"this deployment accepts only a declaration of minor from the client; a game server or staff sets the rest")
			return
		}
		if cur.State == store.AgeMinor {
			// Already a minor: the same declaration again changes nothing, and must not
			// overwrite a consent someone trusted recorded.
			writeJSON(w, http.StatusOK, viewAge(cur))
			return
		}
	}
	a, err := h.Ages.SetAge(r.Context(), player, c)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, viewAge(a))
}

// PlayerAge serves GET /internal/session/players/{player_id}/age: chat's and the economy's
// read. A player with no state is unknown, not 404.
func (h *Handlers) PlayerAge(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("player_id"))
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "invalid_player_id", "player_id must be a UUID")
		return
	}
	if !h.agesReady(w, r) {
		return
	}
	a, err := h.Ages.GetAge(r.Context(), id)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, viewAge(a))
}

// SetPlayerAge serves PUT /internal/session/players/{player_id}/age: a game server's write,
// any state; consent by defaults to game_server.
func (h *Handlers) SetPlayerAge(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("player_id"))
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "invalid_player_id", "player_id must be a UUID")
		return
	}
	var req ageRequest
	if !decodeBody(w, r, maxAgeBody, &req) {
		return
	}
	if !h.agesReady(w, r) {
		return
	}
	c, ok := req.change(w, r, store.SetByGameServer, store.ConsentGameServer)
	if !ok {
		return
	}
	a, err := h.Ages.SetAge(r.Context(), id, c)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, viewAge(a))
}

// staffSetAge serves PUT /api/admin/session/players/{id}/age: live_ops, with a reason, audited
// in the same transaction. Consent by defaults to staff.
func (h *Handlers) staffSetAge(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "id must be a UUID")
		return
	}
	var req ageRequest
	if !decodeBody(w, r, maxAgeBody, &req) {
		return
	}
	if !reasonOK(w, r, req.Reason) {
		return
	}
	auditor, ok := h.Ages.(AgeAuditor)
	if h.Ages == nil || !ok {
		h.internalError(w, r, errors.New("no audited age store configured"))
		return
	}
	c, ok := req.change(w, r, store.SetByStaff, store.ConsentStaff)
	if !ok {
		return
	}
	who := auth.IdentityFrom(r.Context())
	if who == nil {
		h.internalError(w, r, errors.New("age correction reached without a verified identity"))
		return
	}
	a, err := auditor.SetAgeAudited(r.Context(), id, c, store.Entry{
		ActorID: who.Subject, ActorName: who.ActorName(), Action: "player.age_set", Target: id.String(),
		Details: map[string]any{"reason": strings.TrimSpace(req.Reason), "age_state": c.State},
	})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, viewAge(a))
}

// reasonOK applies 06-admin-webui rule 4 to a staff write's reason.
func reasonOK(w http.ResponseWriter, r *http.Request, reason string) bool {
	n := len([]rune(strings.TrimSpace(reason)))
	if n < minDisbandReason {
		WriteErrorDetails(w, r, http.StatusUnprocessableEntity, "reason_required",
			"reason must be at least 8 characters", map[string]any{"field": "reason"})
		return false
	}
	if n > maxDisbandReason {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "reason must be at most 500 characters")
		return false
	}
	return true
}
