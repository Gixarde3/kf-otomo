package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/gift"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// The gift box and gift campaigns (internal/gift). The player reads their box and opens a gift; staff
// send a campaign (one player, a list, or everyone), read campaigns with their counts, and cancel
// one. A gift pays through its reward class and the ledger like every other claim, so these routes
// add no new way for value to enter the economy: a campaign is a hand-made grant with a note,
// a window and an audience, and it is a live_ops act with a reason for the same reason.

// GiftStore is the part of the gift store the routes use; store.Gifts is the only implementation.
type GiftStore interface {
	Box(ctx context.Context, playerID uuid.UUID) ([]gift.Gift, []gift.DeliveryProblem, error)
	Open(ctx context.Context, id, playerID uuid.UUID) (gift.OpenResult, error)
	CreateCampaign(ctx context.Context, req gift.CampaignRequest) (gift.Campaign, bool, error)
	Campaigns(ctx context.Context, includeEnded bool, limit int) ([]gift.Campaign, error)
	Campaign(ctx context.Context, id uuid.UUID) (gift.Campaign, error)
	Recipients(ctx context.Context, id uuid.UUID, limit int) ([]uuid.UUID, error)
	CancelCampaign(ctx context.Context, id uuid.UUID, actor, reason string) (gift.Campaign, error)
	Options() []store.GiftKindOption
}

// giftBoxResponse is the gift box. The array is always present, empty rather than null.
type giftBoxResponse struct {
	PlayerID uuid.UUID   `json:"player_id"`
	Gifts    []gift.Gift `json:"gifts"`
}

// PlayerGifts answers GET /api/player/economy/gifts: the caller's unopened gifts, after delivering
// any open campaign they have not received yet. The player id is the verified token's.
func PlayerGifts(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil || d.Gifts == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		gifts, problems, err := d.Gifts.Box(r.Context(), id.Subject)
		for _, p := range problems {
			// The read still answers; the campaign waits for the next read. An operator learns of
			// it here: the usual cause is a release that removed the campaign's kind or class.
			if d.Logger != nil {
				d.Logger.LogAttrs(r.Context(), slog.LevelWarn, "gift campaign not delivered",
					slog.String("campaign_id", p.CampaignID.String()),
					slog.String("request_id", RequestID(r.Context())),
					slog.Any("error", p.Err))
			}
		}
		if err != nil {
			d.refuseGift(w, r, err)
			return
		}
		if gifts == nil {
			gifts = []gift.Gift{}
		}
		writeJSON(w, giftBoxResponse{PlayerID: id.Subject, Gifts: gifts})
	}
}

// PlayerOpenGift answers POST /api/player/economy/gifts/{id}/open: pay the gift's class to the
// caller, once. It takes no body: the gift is the path's, the player the token's, and a retry is
// answered with the first open's payment rather than a second one (see store.Gifts.Open).
func PlayerOpenGift(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil || d.Gifts == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		giftID, ok := pathUUID(w, r, "id")
		if !ok {
			return
		}
		res, err := d.Gifts.Open(r.Context(), giftID, id.Subject)
		if err != nil {
			d.refuseGift(w, r, err)
			return
		}
		if d.Logger != nil && res.Applied {
			d.Logger.InfoContext(r.Context(), "gift opened",
				"player_id", id.Subject.String(),
				"gift_id", giftID.String(),
				"class", res.Gift.Class,
				"request_id", RequestID(r.Context()))
		}
		writeJSON(w, res)
	}
}

// AdminGiftOptions answers GET /api/admin/economy/gift-options: the gift kinds this deployment
// declares and the classes each may pay, with their contents. It is the campaign form's menu.
func AdminGiftOptions(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.Gifts == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		writeJSON(w, map[string]any{"kinds": d.Gifts.Options()})
	}
}

// AdminGiftCampaigns answers GET /api/admin/economy/gift-campaigns?include_ended=&limit=.
func AdminGiftCampaigns(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.Gifts == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		includeEnded := false
		if raw := r.URL.Query().Get("include_ended"); raw != "" {
			v, err := strconv.ParseBool(raw)
			if err != nil {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "include_ended must be true or false")
				return
			}
			includeEnded = v
		}
		limit := 100
		if raw := r.URL.Query().Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 || n > 500 {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "limit must be 1-500")
				return
			}
			limit = n
		}
		campaigns, err := d.Gifts.Campaigns(r.Context(), includeEnded, limit)
		if err != nil {
			d.refuseGift(w, r, err)
			return
		}
		writeJSON(w, map[string]any{"campaigns": campaigns})
	}
}

// AdminGiftCampaign answers GET /api/admin/economy/gift-campaigns/{id}: one campaign, its counts,
// and for a named audience its players.
func AdminGiftCampaign(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.Gifts == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		id, ok := pathUUID(w, r, "id")
		if !ok {
			return
		}
		c, err := d.Gifts.Campaign(r.Context(), id)
		if err != nil {
			d.refuseGift(w, r, err)
			return
		}
		recipients := []uuid.UUID{}
		if c.Audience == gift.AudiencePlayers {
			if recipients, err = d.Gifts.Recipients(r.Context(), id, gift.MaxRecipients); err != nil {
				d.refuseGift(w, r, err)
				return
			}
		}
		writeJSON(w, map[string]any{"campaign": c, "player_ids": recipients})
	}
}

// adminCampaignBody is the body of POST /api/admin/economy/gift-campaigns. The actor is never the
// body's: a body cannot name who pressed the button.
type adminCampaignBody struct {
	Title     string   `json:"title"`
	Message   string   `json:"message"`
	Kind      string   `json:"kind"`
	Class     string   `json:"class"`
	Audience  string   `json:"audience"`
	PlayerIDs []string `json:"player_ids"`
	StartsAt  string   `json:"starts_at"`
	EndsAt    string   `json:"ends_at"`
	// ExistingOnly keeps an "all" campaign to players whose account was made before it starts.
	ExistingOnly   bool   `json:"existing_players_only"`
	Reason         string `json:"reason"`
	IdempotencyKey string `json:"idempotency_key"`
}

// AdminCreateGiftCampaign answers POST /api/admin/economy/gift-campaigns: send a reward class as a
// gift to one player, a list of players, or every player who comes back while it is open.
func AdminCreateGiftCampaign(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor := auth.IdentityFrom(r.Context())
		if actor == nil || d.Gifts == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		var body adminCampaignBody
		if err := decodeLarge(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid gift campaign: "+err.Error())
			return
		}
		req := gift.CampaignRequest{
			Title: body.Title, Message: body.Message, Kind: body.Kind, Class: body.Class,
			Audience: gift.Audience(body.Audience), ExistingOnly: body.ExistingOnly, Reason: body.Reason, Key: body.IdempotencyKey,
			Actor: actor.ActorName(),
		}
		for _, raw := range body.PlayerIDs {
			p, err := uuid.Parse(raw)
			if err != nil {
				WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_ids must be UUIDs: "+sanitiseRef(raw))
				return
			}
			req.PlayerIDs = append(req.PlayerIDs, p)
		}
		for _, t := range []struct {
			raw  string
			into *time.Time
			name string
		}{{body.StartsAt, &req.StartsAt, "starts_at"}, {body.EndsAt, &req.EndsAt, "ends_at"}} {
			if t.raw == "" {
				continue
			}
			at, err := time.Parse(time.RFC3339, t.raw)
			if err != nil {
				WriteError(w, r, http.StatusBadRequest, "invalid_body", t.name+" must be an RFC3339 timestamp")
				return
			}
			*t.into = at
		}
		c, replayed, err := d.Gifts.CreateCampaign(r.Context(), req)
		if err != nil {
			d.refuseGift(w, r, err)
			return
		}
		if d.Logger != nil {
			d.Logger.InfoContext(r.Context(), "staff gift campaign",
				"actor", actor.ActorName(),
				"campaign_id", c.ID.String(),
				"kind", c.Kind,
				"class", c.Class,
				"audience", string(c.Audience),
				"recipients", c.Recipients,
				"existing_only", c.EligibleBefore != nil,
				"starts_at", c.StartsAt.Format(time.RFC3339),
				"ends_at", c.EndsAt.Format(time.RFC3339),
				"reason", c.Reason,
				"replayed", replayed,
				"request_id", RequestID(r.Context()))
		}
		writeJSON(w, map[string]any{"campaign": c, "replayed": replayed})
	}
}

type adminCancelCampaignBody struct {
	Reason string `json:"reason"`
}

// AdminCancelGiftCampaign answers POST /api/admin/economy/gift-campaigns/{id}/cancel: nobody else
// receives it, and the gifts of it nobody has opened leave their boxes. Opened gifts stay paid.
func AdminCancelGiftCampaign(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor := auth.IdentityFrom(r.Context())
		if actor == nil || d.Gifts == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		id, ok := pathUUID(w, r, "id")
		if !ok {
			return
		}
		var body adminCancelCampaignBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid cancellation: "+err.Error())
			return
		}
		c, err := d.Gifts.CancelCampaign(r.Context(), id, actor.ActorName(), body.Reason)
		if err != nil {
			d.refuseGift(w, r, err)
			return
		}
		if d.Logger != nil {
			d.Logger.InfoContext(r.Context(), "staff gift campaign cancelled",
				"actor", actor.ActorName(),
				"campaign_id", c.ID.String(),
				"withdrawn", c.Withdrawn,
				"reason", c.CancelReason,
				"request_id", RequestID(r.Context()))
		}
		writeJSON(w, map[string]any{"campaign": c})
	}
}

// refuseGift maps the gift sentinels, then hands everything else (entitlement and ledger errors)
// to refuseEntitlement, whose mapping is exhaustive over those.
func (d Deps) refuseGift(w http.ResponseWriter, r *http.Request, err error) {
	var unknown *gift.UnknownPlayersError
	switch {
	case errors.As(err, &unknown):
		WriteError(w, r, http.StatusUnprocessableEntity, "unknown_players", unknown.Error())
	case errors.Is(err, gift.ErrInvalidRequest):
		WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, gift.ErrKindNotGift):
		WriteError(w, r, http.StatusUnprocessableEntity, "kind_not_gift", err.Error())
	case errors.Is(err, gift.ErrKeyReused):
		WriteError(w, r, http.StatusConflict, "idempotency_key_reused", err.Error())
	case errors.Is(err, gift.ErrNotFound):
		WriteError(w, r, http.StatusNotFound, "campaign_not_found", "no such gift campaign")
	case errors.Is(err, gift.ErrAlreadyCancelled):
		WriteError(w, r, http.StatusConflict, "campaign_cancelled", err.Error())
	case errors.Is(err, gift.ErrEnded):
		WriteError(w, r, http.StatusConflict, "campaign_ended", err.Error())
	default:
		d.refuseEntitlement(w, r, err)
	}
}
