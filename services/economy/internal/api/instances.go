package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/instances"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// The instanced-item surface (design/33): copies of one item, each with attributes the economy
// rolled.
//
//	GET  /api/player/economy/instances/rules      the rules, odds included, as this release reads them
//	POST /api/player/economy/instances/upgrade    spend materials on one copy
//	POST /api/player/economy/instances/dismantle  destroy one copy for the item's declared grants
//	GET  /internal/economy/players/{player_id}/instances?prefix=   a game server reads a player's copies
//
// The two writes act on the caller's own rows and nobody else's: the player id comes from the
// verified token, and a copy is looked up by (that player, item, unique_ref). A ref that belongs
// to another player is `instance_not_found`, the same answer a ref nobody holds gets, so the
// route says nothing about what other players own.
//
// Copies are created elsewhere: by a roll, a purchase, a claim or a grant of an instanced item.
// Nothing here makes one.

// InstanceStore is what these routes need of the store. *store.Ledger implements it. It hangs off
// Deps rather than off Ledger so that a handler test's ledger fake does not have to grow with it,
// and a nil value answers the routes 500 without touching the code that spends.
type InstanceStore interface {
	UpgradeInstance(ctx context.Context, req ledger.InstanceUpgradeRequest) (ledger.InstanceUpgradeResult, error)
	DismantleInstance(ctx context.Context, req ledger.InstanceDismantleRequest) (ledger.InstanceDismantleResult, error)
	Instances(ctx context.Context, playerID uuid.UUID, prefix string) ([]string, []ledger.Instance, error)
}

// instanceRulesResponse is GET /api/player/economy/instances/rules. `instances` is the block of
// economy.rules as this service reads it, or null for a deployment that declares none.
// `item_attrs` is the declaration of the attributes the block's `fields` name, and nothing else of
// the document: a copy is stored in them, so their bounds are part of how a copy reads (a stored
// kind above the kind attributes' max is not a kind).
type instanceRulesResponse struct {
	Release   string                `json:"release"`
	ItemAttrs map[string]attrs.Spec `json:"item_attrs,omitempty"`
	Instances json.RawMessage       `json:"instances"`
}

// PlayerInstanceRules answers GET /api/player/economy/instances/rules.
//
// The rules are disclosed on purpose, as a pool's weights are (see poolView): every kind and its
// group, band, step and cap, every table weight, tier, scale, affinity and cost, and unlock_every:
// everything the server rolls with, so nothing a client shows has to be guessed. A client computes the chance of each outcome of
// an upgrade from them before the player commits, and the upgrade's answer carries the weights
// that were actually used, so the two can be compared. The server still makes every draw.
func PlayerInstanceRules(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		set := d.ruleSet()
		inst := set.Instances()
		out := instanceRulesResponse{Release: set.Release(), Instances: inst.Document()}
		if names := inst.FieldNames(); len(names) > 0 {
			out.ItemAttrs = make(map[string]attrs.Spec, len(names))
			for _, name := range names {
				if f, ok := set.ItemAttrs().Field(name); ok {
					out.ItemAttrs[name] = attrs.Spec{Type: string(f.Type), Min: f.Min, Max: f.Max}
				}
			}
		}
		writeJSON(w, out)
	}
}

// instanceUpgradeBody is the body of POST /api/player/economy/instances/upgrade. It names a copy
// and a pot and no outcome: how many levels the pot buys and what each one rolls is the rules'.
type instanceUpgradeBody struct {
	Item           string               `json:"item"`
	UniqueRef      string               `json:"unique_ref"`
	Materials      []instances.Material `json:"materials"`
	IdempotencyKey string               `json:"idempotency_key"`
	// Release is optional: the `release` the caller read the rules under. When it is sent and
	// another release is in force, the upgrade is refused with 409 release_changed and nothing is
	// spent, so odds shown under old rules are never rolled under new ones.
	Release string `json:"release"`
}

// PlayerInstanceUpgrade answers POST /api/player/economy/instances/upgrade.
func PlayerInstanceUpgrade(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		var body instanceUpgradeBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid upgrade request: "+err.Error())
			return
		}
		if d.Instances == nil {
			d.refuse(w, r, errors.New("no instance store configured"))
			return
		}
		res, err := d.Instances.UpgradeInstance(r.Context(), ledger.InstanceUpgradeRequest{
			PlayerID:  id.Subject,
			ItemID:    body.Item,
			UniqueRef: body.UniqueRef,
			Materials: body.Materials,
			Key:       keyOrNew(body.IdempotencyKey),
			Release:   body.Release,
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, instanceUpgradeResponse{InstanceUpgradeResult: res, Replayed: res.Replayed})
	}
}

type instanceUpgradeResponse struct {
	ledger.InstanceUpgradeResult
	Replayed bool `json:"replayed"`
}

// instanceDismantleBody is the body of POST /api/player/economy/instances/dismantle.
type instanceDismantleBody struct {
	Item           string `json:"item"`
	UniqueRef      string `json:"unique_ref"`
	IdempotencyKey string `json:"idempotency_key"`
}

// PlayerInstanceDismantle answers POST /api/player/economy/instances/dismantle.
func PlayerInstanceDismantle(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		var body instanceDismantleBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid dismantle request: "+err.Error())
			return
		}
		if d.Instances == nil {
			d.refuse(w, r, errors.New("no instance store configured"))
			return
		}
		res, err := d.Instances.DismantleInstance(r.Context(), ledger.InstanceDismantleRequest{
			PlayerID:  id.Subject,
			ItemID:    body.Item,
			UniqueRef: body.UniqueRef,
			Key:       keyOrNew(body.IdempotencyKey),
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, instanceDismantleResponse{InstanceDismantleResult: res, Replayed: res.Replayed})
	}
}

type instanceDismantleResponse struct {
	ledger.InstanceDismantleResult
	Replayed bool `json:"replayed"`
}

// MaxInstancePrefix bounds the prefix of the internal read, as the owned-items batch bounds its.
const MaxInstancePrefix = 64

// playerInstancesResponse is GET /internal/economy/players/{player_id}/instances. `held` is the
// distinct item ids the player holds under the prefix, whatever kind of row holds them;
// `instances` is the copies, each with its attrs.
type playerInstancesResponse struct {
	PlayerID  string            `json:"player_id"`
	Held      []string          `json:"held"`
	Instances []ledger.Instance `json:"instances"`
}

// PlayerInstances serves GET /internal/economy/players/{player_id}/instances?prefix=… for a game
// server: one read, when a player joins, of which items they hold and the attributes of every
// copy. The prefix is required and non-empty for the reason the owned-items batch gives: "all a
// player holds" is not a question a game server needs to ask.
//
// 400 invalid_request for a player_id that is not a UUID or a prefix that is empty or over-long,
// 500 when the read fails. A player who holds nothing is a 200 with two empty lists.
func PlayerInstances(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, err := uuid.Parse(r.PathValue("player_id"))
		if err != nil || playerID == uuid.Nil() {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "player_id must be a UUID")
			return
		}
		prefix := r.URL.Query().Get("prefix")
		if prefix == "" || len(prefix) > MaxInstancePrefix || !ledger.ValidKey(prefix) {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "prefix must be 1 to 64 characters of an item id")
			return
		}
		if d.Instances == nil {
			d.refuse(w, r, errors.New("no instance store configured"))
			return
		}
		held, copies, err := d.Instances.Instances(r.Context(), playerID, prefix)
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, playerInstancesResponse{PlayerID: playerID.String(), Held: held, Instances: copies})
	}
}

// potNotExactBody is the one refusal of this surface that carries more than a code: the totals
// that would have been accepted, beside the envelope, the way a loadout's revision conflict
// carries the current loadout. A client fills the pot to one of them.
type potNotExactBody struct {
	Error       errorDetail `json:"error"`
	ValidTotals []int64     `json:"valid_totals"`
}

// writePotNotExact answers 422 pot_not_exact with the valid totals.
func writePotNotExact(w http.ResponseWriter, r *http.Request, pot *instances.PotError) {
	totals := pot.ValidTotals
	if totals == nil {
		totals = []int64{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(potNotExactBody{
		Error: errorDetail{
			Code:      "pot_not_exact",
			Message:   pot.Error(),
			RequestID: RequestID(r.Context()),
		},
		ValidTotals: totals,
	})
}
