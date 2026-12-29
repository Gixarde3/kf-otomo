package api

// The removal guard on publishing (design/02-config.md §5).
//
// A release is a whole snapshot: what it leaves out, clients drop. Two omissions are
// expensive enough that a publish must say it means them:
//
//   - every asset the channel head carries is gone and the release carries none at all.
//     Game clients delete content they no longer receive, so this empties every
//     installed game's content.
//   - the head has an update gate (client_update) and the release has none, which turns
//     the gate off for every player.
//
// Such a publish, or a release proposal, is refused with 422 removals_unconfirmed unless
// the body says "confirm_removals": true. A release that replaces the head's assets with
// others, or changes the gate, is not a removal and needs no flag. The gate-only
// republish (POST .../client_update with a null block) removes the gate by its very
// request and is not guarded here.

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/otomo-live/otomo/services/config/internal/store"
)

// removalDetails is the details object of a removals_unconfirmed refusal: what the
// release would take away, measured against the head it was read against.
type removalDetails struct {
	HeadReleaseID int64    `json:"head_release_id"`
	Removes       []string `json:"removes"`
	AssetsRemoved int      `json:"assets_removed"`
	Field         string   `json:"field"`
}

// removalsRefusal decides the guard as a value. A channel without a head has nothing to
// remove, and a base that is no longer the head is left to the store, which answers 409
// stale_release for it.
func (h *Handlers) removalsRefusal(ctx context.Context, ch string, baseReleaseID int64, assets []string,
	clientUpdate []byte, confirmed bool) (*problem, error) {
	if confirmed {
		return nil, nil
	}
	head, err := h.Store.HeadGate(ctx, ch)
	if errors.Is(err, store.ErrChannelNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if head.ReleaseID != baseReleaseID {
		return nil, nil
	}
	d := removalDetails{HeadReleaseID: head.ReleaseID, Removes: []string{}, Field: "confirm_removals"}
	if len(head.AssetSHA256) > 0 && len(assets) == 0 {
		d.Removes = append(d.Removes, "assets")
		d.AssetsRemoved = len(head.AssetSHA256)
	}
	if !isNull(head.ClientUpdate) && isNull(clientUpdate) {
		d.Removes = append(d.Removes, "client_update")
	}
	if len(d.Removes) == 0 {
		return nil, nil
	}
	return &problem{http.StatusUnprocessableEntity, "removals_unconfirmed", removalMessage(d), d}, nil
}

// removalMessage says what would go, in words a caller can show as they are.
func removalMessage(d removalDetails) string {
	var what string
	switch {
	case d.AssetsRemoved > 0 && len(d.Removes) == 2:
		what = "removes all " + countNoun(d.AssetsRemoved, "asset", "assets") + " of the channel head (clients delete that content) and its client_update (the update gate turns off)"
	case d.AssetsRemoved > 0:
		what = "removes all " + countNoun(d.AssetsRemoved, "asset", "assets") + " of the channel head (clients delete that content)"
	default:
		what = "removes the channel head's client_update (the update gate turns off)"
	}
	return "this release " + what + "; send \"confirm_removals\": true if that is intended"
}

func countNoun(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// removalsConfirmed applies the guard and writes the refusal; it reports false when the
// request must stop.
func (h *Handlers) removalsConfirmed(w http.ResponseWriter, r *http.Request, ch string, baseReleaseID int64,
	assets []string, clientUpdate []byte, confirmed bool) bool {
	ref, err := h.removalsRefusal(r.Context(), ch, baseReleaseID, assets, clientUpdate, confirmed)
	if err != nil {
		h.internalError(w, r, err)
		return false
	}
	if ref != nil {
		ref.write(w, r)
		return false
	}
	return true
}
