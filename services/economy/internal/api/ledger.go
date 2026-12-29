package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/instances"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/players"
	"github.com/otomo-live/otomo/services/economy/internal/purchases"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// Ledger is the part of the ledger the routes use. It is an interface so a handler test can answer
// without a database; store.Ledger is the only implementation.
type Ledger interface {
	Grant(ctx context.Context, req ledger.GrantRequest) (ledger.Result, error)
	ReportMatch(ctx context.Context, req ledger.MatchReportRequest) (ledger.MatchReportResult, error)
	Wallet(ctx context.Context, playerID uuid.UUID) ([]ledger.Balance, error)
	Inventory(ctx context.Context, playerID uuid.UUID) ([]store.ItemOwned, error)
	Purchase(ctx context.Context, req ledger.PurchaseRequest) (ledger.PurchaseResult, error)
	Roll(ctx context.Context, req ledger.RollRequest) (ledger.RollResult, error)
	PityFor(ctx context.Context, playerID uuid.UUID) (map[string]int64, error)
	Tasks(ctx context.Context, playerID uuid.UUID) ([]ledger.TrackState, error)
	Claim(ctx context.Context, req ledger.ClaimRequest) (ledger.ClaimResult, error)
	Consume(ctx context.Context, req ledger.ConsumeRequest) (ledger.ConsumeResult, error)
	SetAttrs(ctx context.Context, req ledger.AttrsRequest) (ledger.AttrsResult, error)
	AdvanceAttr(ctx context.Context, req ledger.AdvanceRequest) (ledger.AdvanceResult, error)
	ReportProgress(ctx context.Context, req ledger.ProgressRequest) (ledger.ProgressResult, error)
	SetGauge(ctx context.Context, req ledger.GaugeRequest) (ledger.GaugeResult, error)
	ReportFact(ctx context.Context, req ledger.FactRequest) (ledger.FactResult, error)
	History(ctx context.Context, playerID uuid.UUID, limit int) ([]store.LedgerRow, error)
}

// Deps is what the handlers need: the ledger, the entitlement store, a logger for the one line a
// refused call writes, the claim writer of T1, and the rule set in force.
//
// Rules is a function rather than a value because a published release replaces the rule set on a
// running service (internal/configsource). A handler reads it once per request, which is what keeps
// one response consistent with one release.
type Deps struct {
	Ledger Ledger
	Logger *slog.Logger
	Rules  func() *rules.Set

	// Entitlements is the store's entitlement table: a reward owed to a player, claimable once.
	// It hangs off Deps rather than off Ledger because it is not a way to move money — a claim
	// pays through the ledger, and no entitlement handler touches a balance.
	Entitlements Entitlements

	// EarlyClaims is the same store's early-claim half. Nil refuses an `early` claim and the price
	// read with a 500 rather than silently paying a plain claim.
	EarlyClaims EarlyClaims

	// Audit is the store's reconciliation pass, which the staff reconciliation route reports. A
	// nil value makes that route answer 500 rather than 200 with no numbers.
	Audit Audit

	// Claims is the write side of T1: the platform's record that a player was in a match. Nil is
	// refused at request time rather than panicking, the same way a missing verifier is refused (a
	// server without one is a programming error, not an open door).
	Claims ClaimWriter

	// Catalogue answers GET /internal/economy/items/{id}: one entry of the rules' catalogue, and
	// whether a named player holds it. Nil answers that route 500. It is separate from Ledger
	// because it reads rather than moves value, and a service that wires the ledger without it
	// still serves every route that spends.
	Catalogue Catalogue

	// Possessions answers the one boolean chat asks about an attachment. Nil is refused at
	// request time with 500 rather than answered `owned: false`, which would refuse every
	// attachment a player does own.
	Possessions Possessions

	// Instances is the store's instanced-item surface (design/33): upgrade and dismantle a copy,
	// and the game server's read of a player's copies. Nil answers those routes 500.
	Instances InstanceStore

	// ExperimentFacts answers Session's experiment metrics job (design/37 §11.2). Nil answers
	// that route 500.
	ExperimentFacts ExperimentFacts
	// Subjects is the export and erase of one player for Session's privacy orchestrator
	// (design/41). Nil answers those routes 500.
	Subjects SubjectStore

	// Purchases is store purchase verification and web payments (design/47). Nil answers the
	// purchase routes as not configured and the purchase lists as empty.
	Purchases *purchases.Service
	// Hooks is the hook audit and kill switch (design/44 §3, §6), and Replay the replay of a
	// draft (§5). Nil answers those staff routes 500.
	Hooks  HookAdmin
	Replay Replayer

	// Experiments answers the conditional experiments Session enrolled a player in, for the
	// shelf (design/37 §10.3); the purchase reads the same through the ledger. Nil resolves
	// those offers to the values as written.
	Experiments players.ExperimentReader

	// Gifts is the gift box and the gift campaigns. Nil answers those routes 500.
	Gifts GiftStore
}

// ruleSet is the current rules, or nil when the handler was built without them.
func (d Deps) ruleSet() *rules.Set {
	if d.Rules == nil {
		return nil
	}
	return d.Rules()
}

// grantBody is the body of POST /internal/economy/grants: a class to pay, never an amount. An
// `amount` field is rejected as unknown rather than ignored, so a caller that thinks it is choosing
// the number finds out instead of being paid something else.
type grantBody struct {
	PlayerID string `json:"player_id"`
	Key      string `json:"key"`
	Reason   string `json:"reason"`
	Ref      string `json:"ref"`
	Class    string `json:"class"`
}

// lootBody is the body of POST /internal/economy/loot. There is no key field: the idempotency key
// of a match reward is the match id, so that a retried callback pays once per (player, match)
// without the caller having to remember anything.
type lootBody struct {
	PlayerID string `json:"player_id"`
	MatchID  string `json:"match_id"`
	Class    string `json:"class"`
	Reason   string `json:"reason"`
	Ref      string `json:"ref"`
}

// ledgerResponse is a mutating call's answer: the stored result, plus whether this call was a
// replay. `replayed` is outside the stored result on purpose — the result is what the first call
// answered, and it stays that.
type ledgerResponse struct {
	Replayed bool `json:"replayed"`
	ledger.Result
}

// Grants pays a configured reward class to a player under a caller-chosen key.
func Grants(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body grantBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid grant request: "+err.Error())
			return
		}
		playerID, err := uuid.Parse(body.PlayerID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}
		res, err := d.Ledger.Grant(r.Context(), ledger.GrantRequest{
			PlayerID: playerID,
			Key:      body.Key,
			Op:       ledger.OpGrant,
			Reason:   body.Reason,
			Ref:      body.Ref,
			Class:    body.Class,
			Gated:    true, // economy.trust: grant_route classes only, inside the reward budget
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, ledgerResponse{Replayed: res.Replayed, Result: res})
	}
}

// Loot pays the reward for a finished match. It is the same payout as Grants with three
// differences, all of them decisions: the key is the match id (T2), the match must be one the
// platform observed for this player (T1), and the amount is whatever the named class says it is.
func Loot(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body lootBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid loot request: "+err.Error())
			return
		}
		playerID, err := uuid.Parse(body.PlayerID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}
		matchID, err := uuid.Parse(body.MatchID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "match_id must be a UUID")
			return
		}
		reason := body.Reason
		if reason == "" {
			reason = "match_reward"
		}
		res, err := d.Ledger.Grant(r.Context(), ledger.GrantRequest{
			PlayerID: playerID,
			Key:      matchID.String(),
			Op:       ledger.OpLoot,
			Reason:   reason,
			Ref:      matchID.String(),
			Class:    body.Class,
			MatchID:  matchID,
			Gated:    true, // economy.trust: inside the reward budget
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, ledgerResponse{Replayed: res.Replayed, Result: res})
	}
}

// refuse maps a ledger error onto the status and code the caller should see. The mapping is
// exhaustive over the ledger's sentinels; anything else is a bug in this service and answers an
// opaque 500 with a logged cause.
func (d Deps) refuse(w http.ResponseWriter, r *http.Request, err error) {
	// The one refusal with a body beyond the envelope: the totals a pot may hold.
	var pot *instances.PotError
	if errors.As(err, &pot) {
		writePotNotExact(w, r, pot)
		return
	}
	status, code, message := http.StatusInternalServerError, "internal_error", "internal server error"
	switch {
	case errors.Is(err, ledger.ErrInvalidRequest):
		status, code, message = http.StatusBadRequest, "invalid_request", err.Error()
	case errors.Is(err, ledger.ErrUnknownRewardClass):
		status, code, message = http.StatusUnprocessableEntity, "unknown_reward_class",
			"the reward class is not configured; the amount comes from configuration, never from the caller"
	case errors.Is(err, ledger.ErrUnknownCurrency):
		status, code, message = http.StatusUnprocessableEntity, "unknown_currency", "the currency is not configured"
	case errors.Is(err, ledger.ErrUnknownItem):
		status, code, message = http.StatusUnprocessableEntity, "unknown_item", "the item is not in the catalogue"
	case errors.Is(err, ledger.ErrMatchNotObserved):
		status, code, message = http.StatusConflict, "match_not_observed",
			"the platform has no record of this player in this match"
	case errors.Is(err, ledger.ErrGrantRouteClosed):
		// Not retryable: the class is a match reward and the document says so. The message names the
		// route that pays it.
		status, code, message = http.StatusConflict, "grant_route_closed", err.Error()
	case errors.Is(err, ledger.ErrRewardBudgetExceeded):
		status, code, message = http.StatusConflict, "reward_budget_exceeded", err.Error()
	case errors.Is(err, ledger.ErrOriginNotSupported):
		status, code, message = http.StatusConflict, "origin_not_supported", err.Error()
	case errors.Is(err, ledger.ErrBudgetExceeded):
		status, code, message = http.StatusConflict, "budget_exceeded", err.Error()
	case errors.Is(err, hooks.ErrDenied):
		// The studio's own hook refused the operation (design/44 §3). Nothing was written.
		status, code, message = http.StatusConflict, "hook_denied", err.Error()
	case errors.Is(err, hooks.ErrUnavailable):
		// A fail-closed hook could not be reached or answered out of bounds. Nothing was written,
		// and the same key may be retried.
		status, code, message = http.StatusServiceUnavailable, "hook_unavailable", err.Error()
	case errors.Is(err, ledger.ErrIdempotencyReuse):
		status, code, message = http.StatusConflict, "idempotency_key_reused",
			"this key was already used for a different operation"
	case errors.Is(err, entitlement.ErrPlayersUnavailable):
		// A fact report whose trigger would mint cannot verify the player. Nothing was recorded, and
		// the same key can be retried.
		status, code, message = http.StatusServiceUnavailable, "identity_unavailable",
			"the player could not be verified, so nothing was recorded; retry"
	case errors.Is(err, ledger.ErrInsufficientFunds):
		status, code, message = http.StatusConflict, "insufficient_funds", err.Error()
	case errors.Is(err, ledger.ErrMinorSpendLimit):
		// The player is a minor and this spend would pass the deployment's cap for the currency
		// (ECONOMY_MINOR_SPEND_CAPS). Nothing moved.
		status, code, message = http.StatusForbidden, "minor_spend_limit", err.Error()
	case errors.Is(err, ledger.ErrAgeStateUnavailable):
		status, code, message = http.StatusServiceUnavailable, "age_state_unavailable",
			"the spending cap could not be checked, so nothing was spent; retry"
	case errors.Is(err, ledger.ErrInsufficientItems):
		status, code, message = http.StatusConflict, "insufficient_items", err.Error()
	case errors.Is(err, ledger.ErrStackOverflow):
		status, code, message = http.StatusConflict, "stack_overflow", err.Error()
	case errors.Is(err, ledger.ErrUnknownOffer):
		status, code, message = http.StatusNotFound, "unknown_offer", "the shop does not sell that offer"
	case errors.Is(err, ledger.ErrOfferClosed):
		status, code, message = http.StatusConflict, "offer_closed", "that offer is not on the shelf now"
	case errors.Is(err, ledger.ErrOfferLimitReached):
		status, code, message = http.StatusConflict, "offer_limit_reached", err.Error()
	case errors.Is(err, ledger.ErrUnknownPool):
		status, code, message = http.StatusNotFound, "unknown_pool", "that gacha pool does not exist"
	case errors.Is(err, ledger.ErrNoMatch):
		status, code, message = http.StatusUnprocessableEntity, "no_match", "no open pool is rolled by that payment"
	case errors.Is(err, ledger.ErrPoolClosed):
		status, code, message = http.StatusConflict, "pool_closed", "that pool is not open now"
	case errors.Is(err, ledger.ErrUnknownTrack):
		status, code, message = http.StatusNotFound, "unknown_track", "that task track does not exist"
	case errors.Is(err, ledger.ErrTrackNotClaimable):
		status, code, message = http.StatusConflict, "not_claimable", err.Error()
	case errors.Is(err, ledger.ErrUnknownCounter):
		status, code, message = http.StatusUnprocessableEntity, "unknown_counter", err.Error()
	case errors.Is(err, ledger.ErrCounterMode):
		// A named refusal, not a coercion: the two modes mean different things (a total against a
		// present value), and guessing which the caller meant would silently change what a track
		// measures. The message names the route that does fit.
		status, code, message = http.StatusConflict, "counter_mode_mismatch", err.Error()
	case errors.Is(err, ledger.ErrUnknownFact):
		status, code, message = http.StatusUnprocessableEntity, "unknown_fact",
			"the fact is not declared in the rules document"
	case errors.Is(err, ledger.ErrUnknownFactField):
		status, code, message = http.StatusBadRequest, "unknown_fact_field", err.Error()
	case errors.Is(err, ledger.ErrMissingFactField):
		status, code, message = http.StatusBadRequest, "missing_fact_field", err.Error()
	case errors.Is(err, ledger.ErrInvalidFactField):
		status, code, message = http.StatusBadRequest, "invalid_fact_field", err.Error()
	case errors.Is(err, ledger.ErrInstanceNotFound):
		// The same words whether nobody holds that ref or somebody else does: the lookup is among
		// the caller's own rows, and the answer must not tell the two apart.
		status, code, message = http.StatusNotFound, "instance_not_found", "you hold no copy of that item with that unique_ref"
	case errors.Is(err, ledger.ErrInstanceLimit):
		status, code, message = http.StatusConflict, "instance_limit", err.Error()
	case errors.Is(err, ledger.ErrReleaseChanged):
		status, code, message = http.StatusConflict, "release_changed", err.Error()
	case errors.Is(err, ledger.ErrInstanceMaxLevel):
		status, code, message = http.StatusConflict, "instance_max_level", err.Error()
	case errors.Is(err, ledger.ErrNotInstanced):
		status, code, message = http.StatusUnprocessableEntity, "not_instanced",
			"the item is not an instanced item in the rules in force"
	case errors.Is(err, ledger.ErrMaterialUnknown):
		status, code, message = http.StatusUnprocessableEntity, "material_unknown", err.Error()
	case errors.Is(err, ledger.ErrInvalidPot):
		status, code, message = http.StatusBadRequest, "invalid_request", err.Error()
	case errors.Is(err, ledger.ErrItemNotHeld):
		status, code, message = http.StatusConflict, "item_not_held", err.Error()
	case errors.Is(err, ledger.ErrAttrsAboveMax):
		status, code, message = http.StatusConflict, "attrs_above_max", err.Error()
	case errors.Is(err, attrs.ErrUnknown):
		// The instance's declaration does not name that field. 422 rather than 400: the body is
		// well-formed, it just names something this instance has not declared (compare
		// unknown_fact, unknown_counter).
		status, code, message = http.StatusUnprocessableEntity, "attr_unknown", err.Error()
	case errors.Is(err, attrs.ErrInvalid):
		// A schema refusal: a bad level, a timestamp that is not RFC 3339, an unknown key inside a
		// patch. The message names the field, because a caller that sent one needs to know which.
		status, code, message = http.StatusBadRequest, "invalid_request", err.Error()
	}
	if status == http.StatusInternalServerError && d.Logger != nil {
		d.Logger.LogAttrs(r.Context(), slog.LevelError, "ledger call failed",
			slog.String("route", r.Pattern),
			slog.String("request_id", RequestID(r.Context())),
			slog.Any("error", err),
		)
	}
	WriteError(w, r, status, code, message)
}

// PlayerWallet answers GET /api/player/economy/wallet: the caller's own balances and nobody else's.
// The player id comes from the verified token, never from the request, so there is no path
// parameter to tamper with.
func PlayerWallet(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil {
			// Unreachable behind the route's guard: a nil identity means the route table did not
			// wrap this handler, which is a bug here rather than a client error.
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		balances, err := d.Ledger.Wallet(r.Context(), id.Subject)
		if err != nil {
			logFailure(d, r, "wallet read failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		writeJSON(w, walletResponse{PlayerID: id.Subject, Balances: balances})
	}
}

// walletResponse is the wallet body. balances is an array rather than an object so the order is
// the currency order and not a JSON object's accidental one.
type walletResponse struct {
	PlayerID uuid.UUID        `json:"player_id"`
	Balances []ledger.Balance `json:"balances"`
}

// logFailure writes one line about a failed call when a logger is configured.
func logFailure(d Deps, r *http.Request, msg string, err error) {
	if d.Logger != nil {
		d.Logger.LogAttrs(r.Context(), slog.LevelError, msg,
			slog.String("route", r.Pattern),
			slog.String("request_id", RequestID(r.Context())),
			slog.Any("error", err),
		)
	}
}
