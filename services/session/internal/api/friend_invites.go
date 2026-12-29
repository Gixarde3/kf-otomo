// Friend invitations: a code a player shares that makes whoever redeems it and the sharer
// friends at once. The limits are session.rules `invites`; this file knows none of them as a
// constant. Every route acts for the token's subject: no path or body names the caller.

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/session/internal/store"
)

// maxFriendInviteBody caps a redeem body, {"code"}.
const maxFriendInviteBody = 1 << 10

// FriendInviteStore is the part of the store the invite handlers use. *store.DB implements it.
type FriendInviteStore interface {
	GetFriendInvite(ctx context.Context, player string, ttl time.Duration) (store.FriendInvite, error)
	RotateFriendInvite(ctx context.Context, player string) (store.FriendInvite, error)
	RedeemFriendInvite(ctx context.Context, redeemer, code string, ttl time.Duration, maxRedemptions, maxFriends int) (store.Friend, []store.Notice, error)
}

// friendInviteResponse is GET /friends/invite and the answer to a rotate. expires_at is null when
// the policy sets no ttl.
type friendInviteResponse struct {
	Code        string     `json:"code"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   *time.Time `json:"expires_at"`
	Redemptions int        `json:"redemptions"`
}

type redeemFriendInviteRequest struct {
	Code string `json:"code"`
}

func friendInviteFrom(inv store.FriendInvite, ttl time.Duration) friendInviteResponse {
	out := friendInviteResponse{Code: inv.Code, CreatedAt: inv.CreatedAt, Redemptions: inv.Redemptions}
	if ttl > 0 {
		exp := inv.CreatedAt.Add(ttl)
		out.ExpiresAt = &exp
	}
	return out
}

// friendInviteReady answers 403 invites_disabled when the policy turns invitations off, and 500
// when no store is wired.
func (h *Handlers) friendInviteReady(w http.ResponseWriter, r *http.Request) bool {
	if h.Invites == nil {
		h.internalError(w, r, errors.New("no invite store configured"))
		return false
	}
	if !h.rules().Invites.Enabled {
		WriteError(w, r, http.StatusForbidden, "invites_disabled", "friend invitations are turned off")
		return false
	}
	return true
}

func (h *Handlers) writeInviteError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrFriendInviteNotFound) {
		writeInviteNotFound(w, r)
		return
	}
	h.writeFriendError(w, r, err)
}

func writeInviteNotFound(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusNotFound, "invite_not_found", "that invite code does not work")
}

// getFriendInvite serves GET /friends/invite: the caller's one invite, made on the first read.
func (h *Handlers) getFriendInvite(w http.ResponseWriter, r *http.Request) {
	if !h.friendInviteReady(w, r) {
		return
	}
	ttl := h.rules().Invites.TTL()
	inv, err := h.Invites.GetFriendInvite(r.Context(), caller(r), ttl)
	if err != nil {
		h.writeInviteError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, friendInviteFrom(inv, ttl))
}

// rotateFriendInvite serves POST /friends/invite/rotate: the old code stops working, a new one is
// answered.
func (h *Handlers) rotateFriendInvite(w http.ResponseWriter, r *http.Request) {
	if !h.friendInviteReady(w, r) {
		return
	}
	inv, err := h.Invites.RotateFriendInvite(r.Context(), caller(r))
	if err != nil {
		h.writeInviteError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, friendInviteFrom(inv, h.rules().Invites.TTL()))
}

// redeemFriendInvite serves POST /friends/invite/redeem {"code"}: the caller and the code's owner
// become friends. It answers the owner in the shape of a GET /friends entry, 200 also when
// they already were friends. Every attempt counts against the redeem rate, a wrong code as
// much as a right one.
func (h *Handlers) redeemFriendInvite(w http.ResponseWriter, r *http.Request) {
	if !h.friendInviteReady(w, r) {
		return
	}
	var req redeemFriendInviteRequest
	if !decodeBody(w, r, maxFriendInviteBody, &req) {
		return
	}
	if strings.TrimSpace(req.Code) == "" {
		WriteError(w, r, http.StatusBadRequest, "invalid_code", "code is required")
		return
	}
	me := caller(r)
	policy := h.rules().Invites
	if h.Limits != nil {
		wait, err := h.Limits.Allow(r.Context(), "invite_redeem", me, policy.RedeemRate.Count, policy.RedeemRate.Window())
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		if wait > 0 {
			secs := int64((wait + time.Second - 1) / time.Second)
			w.Header().Set("Retry-After", strconv.FormatInt(max(secs, 1), 10))
			WriteError(w, r, http.StatusTooManyRequests, "rate_limit_exceeded",
				fmt.Sprintf("at most %d invite codes every %d seconds", policy.RedeemRate.Count, policy.RedeemRate.WindowSeconds))
			return
		}
	}
	code, ok := store.NormalizeFriendInviteCode(req.Code)
	if !ok {
		writeInviteNotFound(w, r)
		return
	}
	them, notices, err := h.Invites.RedeemFriendInvite(r.Context(), me, code,
		policy.TTL(), policy.MaxRedeems(), h.rules().Friends.MaxFriends)
	if err != nil {
		h.writeInviteError(w, r, err)
		return
	}
	h.publish(r, notices)
	resp := friendFrom(them)
	resp.State = store.FriendAccepted
	resp.PartySize, resp.PartyMax = them.PartySize, them.PartyMax
	if h.Presence != nil {
		if statuses, err := h.Presence.Statuses(r.Context(), []string{them.PlayerID}); err == nil {
			resp.Status = statuses[them.PlayerID]
		}
	}
	writeJSON(w, http.StatusOK, resp)
}
