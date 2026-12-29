package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// The staff surface. It exists because two questions come up in every incident — "what does this
// player have" and "did the money move" — and because a hand-made grant has to be possible without
// a database console. It is deliberately four reads and one write.
//
// Authorisation is the route table's: the two reads need `viewer`, the grant needs `live_ops`, and
// the guard refuses both by the staff token's own issuer and audience. A player token cannot reach
// these paths at all, whatever it claims: the player verifier and the staff verifier are different
// key sets and different audiences.

// AdminPlayer answers GET /api/admin/economy/players/{id}: the wallet, the inventory and the task
// progress of one player, in one call, because an operator reading a support ticket needs all
// three at once.
func AdminPlayer(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := pathUUID(w, r, "id")
		if !ok {
			return
		}
		balances, err := d.Ledger.Wallet(r.Context(), playerID)
		if err != nil {
			logFailure(d, r, "admin wallet read failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		items, err := d.Ledger.Inventory(r.Context(), playerID)
		if err != nil {
			logFailure(d, r, "admin inventory read failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		tracks, err := d.Ledger.Tasks(r.Context(), playerID)
		if err != nil {
			logFailure(d, r, "admin task read failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		writeJSON(w, map[string]any{
			"player_id": playerID,
			"balances":  balances,
			"items":     items,
			"tracks":    tracks,
			// The attributes an item may carry in this instance, so a reader renders the
			// declared set and not a guess. Each item's own attrs are in "items".
			"item_attrs": declaredAttrs(d),
		})
	}
}

// attrView is one declared item attribute as the staff read states it. Min and Max are the bounds
// as declared and are left out when the declaration names none.
type attrView struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Min         *int64 `json:"min,omitempty"`
	Max         *int64 `json:"max,omitempty"`
	Description string `json:"description,omitempty"`
}

// declaredAttrs lists the item attributes in force, by name. An instance that declares none gets
// the schema's default set, exactly as its items do.
func declaredAttrs(d Deps) []attrView {
	var set *rules.Set
	if d.Rules != nil {
		set = d.Rules()
	}
	fields := set.ItemAttrs().Fields()
	out := make([]attrView, 0, len(fields))
	for _, f := range fields {
		out = append(out, attrView{Name: f.Name, Type: string(f.Type), Min: f.Min, Max: f.Max, Description: f.Description})
	}
	return out
}

// entitlementView is one row as staff read it. The rule is named class here, the word the rest of
// the staff surface uses; the player id is the request's and is stated once on the envelope.
type entitlementView struct {
	ID              uuid.UUID            `json:"id"`
	Kind            string               `json:"kind"`
	Class           string               `json:"class"`
	Source          string               `json:"source"`
	AvailableAt     time.Time            `json:"available_at"`
	ClaimedAt       *time.Time           `json:"claimed_at"`
	Meta            json.RawMessage      `json:"meta"`
	CreatedAt       time.Time            `json:"created_at"`
	EarlyClaimPrice *earlyClaimPriceView `json:"early_claim_price,omitempty"`
}

// earlyClaimPriceView is what claiming the row early would cost now.
type earlyClaimPriceView struct {
	Cost []entitlement.Cost `json:"cost"`
}

// AdminEntitlements answers GET /api/admin/economy/players/{id}/entitlements?include_claimed=: one
// player's rows, newest first. Unclaimed rows only by default, as on the internal read.
//
// An open row whose kind offers an early claim carries early_claim_price, computed by the same
// store code the internal price read uses. A claimed row, or a kind with no early claim, carries
// none. A price that cannot be computed (it exceeds any balance) is left off the row rather than
// failing the whole list.
func AdminEntitlements(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := pathUUID(w, r, "id")
		if !ok {
			return
		}
		includeClaimed := false
		if raw := r.URL.Query().Get("include_claimed"); raw != "" {
			v, err := strconv.ParseBool(raw)
			if err != nil {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "include_claimed must be true or false")
				return
			}
			includeClaimed = v
		}
		if d.EarlyClaims == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		rows, err := d.Entitlements.List(r.Context(), playerID, includeClaimed)
		if err != nil {
			d.refuseEntitlement(w, r, err)
			return
		}
		out := make([]entitlementView, 0, len(rows))
		for _, row := range rows {
			v := entitlementView{
				ID: row.ID, Kind: row.Kind, Class: row.Rule, Source: row.Source,
				AvailableAt: row.AvailableAt, ClaimedAt: row.ClaimedAt, Meta: row.Meta, CreatedAt: row.CreatedAt,
			}
			if len(bytes.TrimSpace(v.Meta)) == 0 || string(bytes.TrimSpace(v.Meta)) == "null" {
				v.Meta = json.RawMessage(`{}`)
			}
			if row.ClaimedAt == nil {
				if price, err := d.EarlyClaims.PriceOf(row); err == nil && price != nil {
					v.EarlyClaimPrice = &earlyClaimPriceView{Cost: price.Cost}
				}
			}
			out = append(out, v)
		}
		writeJSON(w, map[string]any{"player_id": playerID, "entitlements": out})
	}
}

// AdminLedger answers GET /api/admin/economy/players/{id}/ledger: the money journal for one player,
// newest first, so an operator can read what happened rather than only what is now true.
func AdminLedger(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := pathUUID(w, r, "id")
		if !ok {
			return
		}
		limit := 100
		if raw := r.URL.Query().Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 || n > 1000 {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "limit must be 1-1000")
				return
			}
			limit = n
		}
		rows, err := d.Ledger.History(r.Context(), playerID, limit)
		if err != nil {
			logFailure(d, r, "ledger history read failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		writeJSON(w, map[string]any{"player_id": playerID, "entries": rows})
	}
}

// AdminReconciliation answers GET /api/admin/economy/reconciliation: every account whose cached
// balance disagrees with the sum of its entries.
//
// It repairs nothing, on purpose. The journal and the cache are not equivalent when one of them is
// broken, so the repair is a decision an operator makes with the numbers in front of them — and
// this route is how they get the numbers.
func AdminReconciliation(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.Audit == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		imbalances, err := d.Audit.Reconcile(r.Context())
		if err != nil {
			logFailure(d, r, "reconciliation failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		writeJSON(w, map[string]any{"imbalances": imbalances, "count": len(imbalances)})
	}
}

// adminGrantBody is the body of POST /api/admin/economy/grants. A reason is required and is
// recorded on the entry: a hand-made grant is the one way value enters the economy with no game
// fact behind it, so the record of *why* is the whole of its accountability.
type adminGrantBody struct {
	PlayerID string `json:"player_id"`
	Class    string `json:"class"`
	Reason   string `json:"reason"`
	// IdempotencyKey is required: a hand-made grant is money, and the difference between a double
	// click and two deliberate grants is a decision the caller has to make explicitly.
	IdempotencyKey string `json:"idempotency_key"`
	// Ref is optional context ("ticket 1234"). The actor is never taken from the body — a body
	// cannot name who pressed the button.
	Ref string `json:"ref"`
}

// AdminGrant pays a configured reward class to a player by hand.
//
// It goes through the same grant path as every other payout, so it is subject to the same faucet
// ceilings (T3) and lands in the same journal. The ref names the staff member, taken from the
// verified token rather than from the body.
func AdminGrant(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		var body adminGrantBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid grant request: "+err.Error())
			return
		}
		if body.Reason == "" {
			WriteError(w, r, http.StatusBadRequest, "missing_reason",
				"a staff grant needs a reason: it is the only record of why the value exists")
			return
		}
		if body.IdempotencyKey == "" {
			WriteError(w, r, http.StatusBadRequest, "missing_idempotency_key",
				"a staff grant needs an idempotency_key: a double click and two grants must be different requests")
			return
		}
		playerID, err := uuid.Parse(body.PlayerID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}
		// The ref names the person who made the grant, always from the verified token, plus any
		// context the caller supplied. A body-supplied ref on its own would let one operator file a
		// grant under another's name.
		// The ref names the account that made the grant, from the verified token, and nothing can
		// change that. The display name goes in the log line where it belongs; caller-supplied text is
		// sanitised and appended after a separator, so it cannot be read as the actor.
		ref := "staff:" + id.Actor
		if extra := sanitiseRef(body.Ref); extra != "" {
			ref += " (" + extra + ")"
		}
		res, err := d.Ledger.Grant(r.Context(), ledger.GrantRequest{
			PlayerID: playerID,
			Key:      body.IdempotencyKey,
			Op:       ledger.OpGrant,
			Reason:   body.Reason,
			Ref:      ref,
			Class:    body.Class,
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		logStaffGrant(d, r, id.ActorName(), playerID, body.Class, body.Reason, res.Replayed)
		writeJSON(w, ledgerResponse{Replayed: res.Replayed, Result: res})
	}
}

// logStaffGrant writes the audit line for a staff grant. It is a log line rather than a row
// because the entry the grant wrote is already the record; what the log adds is which staff member
// pressed the button, which no player-facing table should carry.
func logStaffGrant(d Deps, r *http.Request, actor string, player uuid.UUID, class, reason string, replayed bool) {
	if d.Logger == nil {
		return
	}
	d.Logger.InfoContext(r.Context(), "staff grant",
		"actor", actor,
		"player_id", player.String(),
		"class", class,
		"reason", reason,
		"replayed", replayed,
		"request_id", RequestID(r.Context()),
	)
}

// pathUUID reads a UUID path parameter, answering 400 when it is not one.
func pathUUID(w http.ResponseWriter, r *http.Request, name string) (uuid.UUID, bool) {
	raw := r.PathValue(name)
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "invalid_path", name+" must be a UUID")
		return uuid.Nil(), false
	}
	return id, true
}

// Audit is the store half the staff reconciliation route reads. It is an interface so the route
// can be tested without a database.
type Audit interface {
	Reconcile(ctx context.Context) ([]store.Imbalance, error)
}

// sanitiseRef bounds and cleans the free-text half of an audit ref: printable ASCII only, at most 64
// bytes. It reaches a database column and a log line, so a newline or a control character in it is a
// log-forging primitive rather than a detail.
func sanitiseRef(raw string) string {
	out := make([]rune, 0, len(raw))
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if len(string(out))+len(string(r)) > 64 {
			break
		}
		out = append(out, r)
	}
	return string(out)
}
