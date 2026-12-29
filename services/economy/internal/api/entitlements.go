package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// Entitlements is the part of the entitlement store the routes use. It is an interface so a
// handler test can answer without a database; store.Entitlements is the only implementation.
type Entitlements interface {
	Create(ctx context.Context, req entitlement.CreateRequest) (entitlement.Entitlement, error)
	List(ctx context.Context, playerID uuid.UUID, includeClaimed bool) ([]entitlement.Entitlement, error)
	Claim(ctx context.Context, id, playerID uuid.UUID) (entitlement.ClaimResult, error)
}

// EarlyClaims is the early-claim half of the entitlement store, separate from Entitlements so a
// handler test that fakes the plain claim need not know it.
type EarlyClaims interface {
	ClaimEarly(ctx context.Context, req entitlement.EarlyClaimRequest) (entitlement.EarlyClaimResult, error)
	EarlyPrice(ctx context.Context, id, playerID uuid.UUID) (entitlement.EarlyPrice, error)
	// PriceOf prices a row already in hand, nil when its kind offers no early claim. It is the same
	// computation EarlyPrice ends in, without the read.
	PriceOf(row entitlement.Entitlement) (*entitlement.EarlyPrice, error)
}

// entitlementBody is the body of POST /internal/economy/entitlements.
//
// `rule` is a reward class name, never an amount: the same rule as a grant (T2), and an `amount`
// field is refused as unknown rather than ignored. `meta` is decoded only as far as "is this
// valid JSON" — it is handed to the store as bytes and never inspected, which is what lets an
// instance carry a game's own document in it.
type entitlementBody struct {
	PlayerID    string          `json:"player_id"`
	Kind        string          `json:"kind"`
	Rule        string          `json:"rule"`
	Source      string          `json:"source"`
	AvailableAt string          `json:"available_at"`
	Meta        json.RawMessage `json:"meta"`
	Key         string          `json:"key"`
}

// entitlementClaimBody is the body of POST /internal/economy/entitlements/{id}/claim.
//
// The key is the caller's own retry key, and it is deliberately *not* the ledger's key for the
// payout: two callers with two keys claiming one entitlement must still pay once, so the grant
// is keyed by the entitlement id (see store.Entitlements.Claim). The field is required because
// every mutating call in this service carries one and a caller that sends none has no retry
// story at all; a malformed one is refused here.
//
// `early: true` asks for a claim that may charge: before available_at, a kind that declares an
// early_claim is charged its price and then paid, in one transaction under this key. Already due,
// it charges nothing. Absent or false is the plain claim, unchanged.
type entitlementClaimBody struct {
	PlayerID string `json:"player_id"`
	Key      string `json:"key"`
	Early    bool   `json:"early"`
}

// CreateEntitlement answers POST /internal/economy/entitlements: an instance's caller records a
// reward owed to a player, for later.
func CreateEntitlement(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body entitlementBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid entitlement: "+err.Error())
			return
		}
		playerID, err := uuid.Parse(body.PlayerID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}
		var availableAt time.Time
		if body.AvailableAt != "" {
			availableAt, err = time.Parse(time.RFC3339, body.AvailableAt)
			if err != nil {
				WriteError(w, r, http.StatusBadRequest, "invalid_body", "available_at must be an RFC3339 timestamp")
				return
			}
		}
		row, err := d.Entitlements.Create(r.Context(), entitlement.CreateRequest{
			PlayerID:    playerID,
			Kind:        body.Kind,
			Rule:        body.Rule,
			Source:      body.Source,
			AvailableAt: availableAt,
			Meta:        body.Meta,
			Key:         body.Key,
		})
		if err != nil {
			d.refuseEntitlement(w, r, err)
			return
		}
		writeJSON(w, row)
	}
}

// InternalEntitlements answers GET /internal/economy/entitlements?player_id=&include_claimed=:
// one player's rows, newest first. The unclaimed ones are the default because they are the ones
// a reward is still owed for; include_claimed widens it for an audit.
func InternalEntitlements(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		playerID, err := uuid.Parse(query.Get("player_id"))
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}
		includeClaimed := false
		if raw := query.Get("include_claimed"); raw != "" {
			includeClaimed, err = strconv.ParseBool(raw)
			if err != nil {
				WriteError(w, r, http.StatusBadRequest, "invalid_body", "include_claimed must be true or false")
				return
			}
		}
		rows, err := d.Entitlements.List(r.Context(), playerID, includeClaimed)
		if err != nil {
			d.refuseEntitlement(w, r, err)
			return
		}
		writeJSON(w, entitlementsResponse{PlayerID: playerID, Entitlements: rows})
	}
}

// ClaimEntitlement answers POST /internal/economy/entitlements/{id}/claim: pay what the row
// says it owes, once.
func ClaimEntitlement(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body entitlementClaimBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid claim: "+err.Error())
			return
		}
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the entitlement id must be a UUID")
			return
		}
		playerID, err := uuid.Parse(body.PlayerID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}
		if !ledger.ValidKey(body.Key) {
			WriteError(w, r, http.StatusBadRequest, "invalid_body",
				"key must be 1-128 characters of [A-Za-z0-9._:-]")
			return
		}
		if body.Early {
			if d.EarlyClaims == nil {
				WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
				return
			}
			res, err := d.EarlyClaims.ClaimEarly(r.Context(), entitlement.EarlyClaimRequest{ID: id, PlayerID: playerID, Key: body.Key})
			if err != nil {
				d.refuseEntitlement(w, r, err)
				return
			}
			writeJSON(w, res)
			return
		}
		res, err := d.Entitlements.Claim(r.Context(), id, playerID)
		if err != nil {
			d.refuseEntitlement(w, r, err)
			return
		}
		writeJSON(w, res)
	}
}

// EntitlementEarlyClaim answers GET /internal/economy/entitlements/{id}/early_claim?player_id=:
// what claiming the row now would cost, so a game can show the price before asking.
func EntitlementEarlyClaim(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the entitlement id must be a UUID")
			return
		}
		playerID, err := uuid.Parse(r.URL.Query().Get("player_id"))
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}
		if d.EarlyClaims == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		price, err := d.EarlyClaims.EarlyPrice(r.Context(), id, playerID)
		if err != nil {
			d.refuseEntitlement(w, r, err)
			return
		}
		writeJSON(w, price)
	}
}

// PlayerEntitlements answers GET /api/player/economy/entitlements: the caller's own unclaimed
// rewards, because a client has to render them (a box there to be opened, a mail to collect).
// The player id comes from the verified token and never from the request, so there is no
// parameter to tamper with and no way to read another player's list.
func PlayerEntitlements(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil {
			// Unreachable behind the route's guard, as in PlayerWallet: a nil identity here
			// means the route table did not wrap this handler, which is a bug in this service.
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		rows, err := d.Entitlements.List(r.Context(), id.Subject, false)
		if err != nil {
			d.refuseEntitlement(w, r, err)
			return
		}
		writeJSON(w, entitlementsResponse{PlayerID: id.Subject, Entitlements: rows})
	}
}

// entitlementsResponse is the list body. The array is always present, and empty rather than
// null when the player is owed nothing, so a client renderer has one case instead of two.
type entitlementsResponse struct {
	PlayerID     uuid.UUID                 `json:"player_id"`
	Entitlements []entitlement.Entitlement `json:"entitlements"`
}

// refuseEntitlement maps an entitlement or ledger error onto the status and code the caller
// should see. Like refuse for the ledger, the mapping is exhaustive over the sentinels; a case
// it does not know is a bug here and answers an opaque 500 with the cause logged.
func (d Deps) refuseEntitlement(w http.ResponseWriter, r *http.Request, err error) {
	status, code, message := http.StatusInternalServerError, "internal_error", "internal server error"
	switch {
	case errors.Is(err, entitlement.ErrInvalidRequest):
		status, code, message = http.StatusBadRequest, "invalid_request", err.Error()
	case errors.Is(err, entitlement.ErrKindUnknown):
		status, code, message = http.StatusUnprocessableEntity, "kind_unknown",
			"the entitlement kind is not declared by this deployment"
	case errors.Is(err, entitlement.ErrClassUnknown):
		status, code, message = http.StatusUnprocessableEntity, "class_unknown",
			"the rule names no configured reward class; the amount comes from configuration, never from the caller"
	case errors.Is(err, entitlement.ErrClassNotAllowed):
		status, code, message = http.StatusUnprocessableEntity, "class_not_allowed", err.Error()
	case errors.Is(err, entitlement.ErrOutOfRange):
		status, code, message = http.StatusUnprocessableEntity, "available_at_out_of_range", err.Error()
	case errors.Is(err, entitlement.ErrMintLimited):
		status, code, message = http.StatusTooManyRequests, "mint_limited", err.Error()
	case errors.Is(err, entitlement.ErrPlayerNotFound):
		status, code, message = http.StatusNotFound, "player_not_found", "no such player"
	case errors.Is(err, entitlement.ErrPlayersUnavailable):
		status, code, message = http.StatusServiceUnavailable, "identity_unavailable",
			"the player could not be verified, so nothing was recorded; retry"
	case errors.Is(err, entitlement.ErrEarlyNotOffered):
		status, code, message = http.StatusNotFound, "early_claim_not_offered", "this kind has no early claim"
	case errors.Is(err, ledger.ErrInsufficientFunds):
		// The ledger's own code and status for the same condition on every other route.
		status, code, message = http.StatusConflict, "insufficient_funds", err.Error()
	case errors.Is(err, ledger.ErrMinorSpendLimit):
		// The player is a minor and this spend would pass the deployment's cap for the currency
		// (ECONOMY_MINOR_SPEND_CAPS). Nothing moved.
		status, code, message = http.StatusForbidden, "minor_spend_limit", err.Error()
	case errors.Is(err, ledger.ErrAgeStateUnavailable):
		status, code, message = http.StatusServiceUnavailable, "age_state_unavailable",
			"the spending cap could not be checked, so nothing was spent; retry"
	case errors.Is(err, ledger.ErrBudgetExceeded):
		status, code, message = http.StatusConflict, "budget_exceeded", err.Error()
	case errors.Is(err, ledger.ErrInstanceLimit):
		// The class would give the player more copies of an instanced item than they may hold
		// (design/33). Nothing was paid or charged and the row is still owed.
		status, code, message = http.StatusConflict, "instance_limit", err.Error()
	case errors.Is(err, ledger.ErrIdempotencyReuse):
		status, code, message = http.StatusConflict, "idempotency_key_reused", err.Error()
	case errors.Is(err, entitlement.ErrCap):
		status, code, message = http.StatusConflict, "entitlement_cap", err.Error()
	case errors.Is(err, entitlement.ErrKeyReused):
		status, code, message = http.StatusConflict, "idempotency_key_reused", err.Error()
	case errors.Is(err, entitlement.ErrNotFound):
		status, code, message = http.StatusNotFound, "entitlement_not_found", "no such entitlement for this player"
	case errors.Is(err, entitlement.ErrNotReady):
		status, code, message = http.StatusConflict, "entitlement_not_ready", err.Error()
	case errors.Is(err, entitlement.ErrClaimed):
		status, code, message = http.StatusConflict, "entitlement_claimed", err.Error()
	case errors.Is(err, entitlement.ErrExpired):
		// The row is still a record of what was owed; it can no longer be claimed.
		status, code, message = http.StatusGone, "entitlement_expired", err.Error()
	}
	if status == http.StatusInternalServerError && d.Logger != nil {
		d.Logger.LogAttrs(r.Context(), slog.LevelError, "entitlement call failed",
			slog.String("route", r.Pattern),
			slog.String("request_id", RequestID(r.Context())),
			slog.Any("error", err),
		)
	}
	WriteError(w, r, status, code, message)
}
