// Follows: the asymmetric social relation, additive to friends and blocks (SE-5).
//
// A follow is written by tag OR by id. By tag, a player is addressed by display name and
// discriminator — the "Tanuki#4417" a social screen shows — resolved by the same store
// lookup POST /friends/requests uses, so a tag means the same player on both screens. By
// id, the body carries the player_id directly: it is an id this plane has already handed the
// caller (follow and friend lists, board rows), so accepting it reveals nothing new, and the
// store refuses an id with no profile exactly as it refuses a tag that resolves to none.
// Exactly one of the two forms is allowed per request. Unfollow is addressed by player id,
// which both lists hand back, so a follow list entry can always be acted on without a
// second lookup.
//
// No follow route takes the *caller* from anywhere but the token. There is no follower id
// in a path or a body: the subject of a follow change is the token's subject, so one
// player's token cannot act for another.

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/session/internal/store"
	"uuid"
)

// maxFollowBody caps a follow body, {"display_name","discriminator"} or {"player_id"}.
const maxFollowBody = 1 << 10

// FollowStore is the part of the store the follow handlers use. *store.DB implements it.
//
// FindPlayer is here rather than reached through FriendStore so that this handler's
// dependency is complete on its own: it is the same *store.DB method either way, and a
// follow route does not stop working because the friend wiring changed.
type FollowStore interface {
	FindPlayer(ctx context.Context, displayName string, discriminator int) (string, error)
	Follow(ctx context.Context, follower, followee string) (store.Follow, error)
	Unfollow(ctx context.Context, follower, followee string) error
	ListFollowers(ctx context.Context, player string) ([]store.Follow, error)
	ListFollowing(ctx context.Context, player string) ([]store.Follow, error)
	FollowCounts(ctx context.Context, player string) (followers, following int, err error)
}

// followRequest is the body of POST /follows: a tag (display_name + discriminator) or a
// player_id, never both.
type followRequest struct {
	DisplayName   string `json:"display_name"`
	Discriminator *int   `json:"discriminator"`
	PlayerID      string `json:"player_id"`
}

// followResponse is one entry of a follow list, and the answer to a follow. It carries the
// other player's id, display name and discriminator — everything a social screen needs to
// render a row — and since, when the follow was made. There is no state: a follow is
// either there or it is not.
type followResponse struct {
	PlayerID      string     `json:"player_id"`
	DisplayName   string     `json:"display_name"`
	Discriminator int        `json:"discriminator"`
	Since         *time.Time `json:"since,omitempty"`
}

// followersResponse and followingResponse are two envelopes rather than one with both
// members optional: a list route always answers with its own member, empty list included,
// so a client never reads a missing key as "unknown".
type followersResponse struct {
	Followers []followResponse `json:"followers"`
}

type followingResponse struct {
	Following []followResponse `json:"following"`
}

// followCountResponse is GET /follows/count: how many players follow the caller, and how
// many the caller follows.
type followCountResponse struct {
	Followers int `json:"followers"`
	Following int `json:"following"`
}

func followFrom(f store.Follow) followResponse {
	out := followResponse{PlayerID: f.PlayerID, DisplayName: f.DisplayName, Discriminator: f.Discriminator}
	if !f.Since.IsZero() {
		since := f.Since
		out.Since = &since
	}
	return out
}

func (h *Handlers) followStoreReady(w http.ResponseWriter, r *http.Request) bool {
	if h.Follows == nil {
		h.internalError(w, r, errors.New("no follow store configured"))
		return false
	}
	return true
}

// writeFollowError maps a follow outcome onto its HTTP answer. The codes are the ones the
// friend routes already use for the same situations (blocked, player_not_found,
// profile_not_found, invalid_target), so a client has one vocabulary for both; only the
// block message differs, because the action that was refused here is a follow.
func (h *Handlers) writeFollowError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrProfileNotFound):
		writeProfileNotFound(w, r)
	case errors.Is(err, store.ErrPlayerNotFound):
		WriteError(w, r, http.StatusNotFound, "player_not_found", "no such player")
	case errors.Is(err, store.ErrBlocked):
		WriteError(w, r, http.StatusForbidden, "blocked", "you cannot follow that player")
	case errors.Is(err, store.ErrTargetIsYourself):
		WriteError(w, r, http.StatusBadRequest, "invalid_target", "you cannot follow yourself")
	default:
		h.internalError(w, r, err)
	}
}

// followPlayer serves POST /follows {"display_name","discriminator"} or {"player_id"}. It
// answers 200 with the player followed and since, also when the caller already follows them:
// a follow is idempotent, so a retried tap is not an error. 403 blocked, 404 player_not_found
// or profile_not_found, 400 invalid_player_tag (neither or both addressing forms, or a bad
// tag), invalid_player_id (a malformed uuid) or invalid_target (a self-follow).
func (h *Handlers) followPlayer(w http.ResponseWriter, r *http.Request) {
	var req followRequest
	if !decodeBody(w, r, maxFollowBody, &req) {
		return
	}
	name := strings.TrimSpace(req.DisplayName)
	byTag := name != "" || req.Discriminator != nil
	byID := req.PlayerID != ""
	if byTag == byID {
		WriteError(w, r, http.StatusBadRequest, "invalid_player_tag",
			"address the player by display_name+discriminator or by player_id, not both")
		return
	}
	var target string
	if byID {
		id, err := uuid.Parse(req.PlayerID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_player_id", "player_id must be a UUID")
			return
		}
		target = id.String()
	} else if name == "" || req.Discriminator == nil || *req.Discriminator < 1 || *req.Discriminator > 9999 {
		WriteError(w, r, http.StatusBadRequest, "invalid_player_tag",
			"display_name and discriminator (a number from 1 to 9999) are required")
		return
	}
	if !h.followStoreReady(w, r) {
		return
	}
	if !byID {
		var err error
		target, err = h.Follows.FindPlayer(r.Context(), name, *req.Discriminator)
		if err != nil {
			h.writeFollowError(w, r, err)
			return
		}
	}
	them, err := h.Follows.Follow(r.Context(), caller(r), target)
	if err != nil {
		h.writeFollowError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, followFrom(them))
}

// unfollowPlayer serves DELETE /follows/{player_id}: 204, also when the caller was not
// following that player. Unfollowing only removes the caller's own direction; the other
// player's follow, if any, is theirs to remove.
func (h *Handlers) unfollowPlayer(w http.ResponseWriter, r *http.Request) {
	other, ok := pathID(w, r, "player_id", "invalid_player_id")
	if !ok || !h.followStoreReady(w, r) {
		return
	}
	if err := h.Follows.Unfollow(r.Context(), caller(r), other); err != nil {
		h.writeFollowError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// listFollowers serves GET /follows/followers: who follows the caller, most recent first,
// with the name and discriminator a client renders. A player either side has blocked is
// left out.
func (h *Handlers) listFollowers(w http.ResponseWriter, r *http.Request) {
	if !h.followStoreReady(w, r) {
		return
	}
	all, err := h.Follows.ListFollowers(r.Context(), caller(r))
	if err != nil {
		h.writeFollowError(w, r, err)
		return
	}
	out := followersResponse{Followers: make([]followResponse, 0, len(all))}
	for _, f := range all {
		out.Followers = append(out.Followers, followFrom(f))
	}
	writeJSON(w, http.StatusOK, out)
}

// listFollowing serves GET /follows/following: whom the caller follows, same shape and the
// same block filter.
func (h *Handlers) listFollowing(w http.ResponseWriter, r *http.Request) {
	if !h.followStoreReady(w, r) {
		return
	}
	all, err := h.Follows.ListFollowing(r.Context(), caller(r))
	if err != nil {
		h.writeFollowError(w, r, err)
		return
	}
	out := followingResponse{Following: make([]followResponse, 0, len(all))}
	for _, f := range all {
		out.Following = append(out.Following, followFrom(f))
	}
	writeJSON(w, http.StatusOK, out)
}

// followCount serves GET /follows/count: both directions in one answer, so a profile screen
// shows "12 followers · 3 following" without reading two lists. The counts apply the same
// block filter as the lists.
func (h *Handlers) followCount(w http.ResponseWriter, r *http.Request) {
	if !h.followStoreReady(w, r) {
		return
	}
	followers, following, err := h.Follows.FollowCounts(r.Context(), caller(r))
	if err != nil {
		h.writeFollowError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, followCountResponse{Followers: followers, Following: following})
}
