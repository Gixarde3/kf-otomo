package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/gift"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// fakeGifts records what the handlers asked the store and answers what the test set.
type fakeGifts struct {
	boxFor    uuid.UUID
	openID    uuid.UUID
	openFor   uuid.UUID
	created   gift.CampaignRequest
	cancelBy  string
	gifts     []gift.Gift
	problems  []gift.DeliveryProblem
	openRes   gift.OpenResult
	campaign  gift.Campaign
	err       error
	createErr error
}

func (f *fakeGifts) Box(_ context.Context, p uuid.UUID) ([]gift.Gift, []gift.DeliveryProblem, error) {
	f.boxFor = p
	return f.gifts, f.problems, f.err
}

func (f *fakeGifts) Open(_ context.Context, id, p uuid.UUID) (gift.OpenResult, error) {
	f.openID, f.openFor = id, p
	return f.openRes, f.err
}

func (f *fakeGifts) CreateCampaign(_ context.Context, req gift.CampaignRequest) (gift.Campaign, bool, error) {
	f.created = req
	return f.campaign, false, f.createErr
}

func (f *fakeGifts) Campaigns(context.Context, bool, int) ([]gift.Campaign, error) {
	return []gift.Campaign{f.campaign}, f.err
}

func (f *fakeGifts) Campaign(context.Context, uuid.UUID) (gift.Campaign, error) {
	return f.campaign, f.err
}

func (f *fakeGifts) Recipients(context.Context, uuid.UUID, int) ([]uuid.UUID, error) {
	return []uuid.UUID{}, nil
}

func (f *fakeGifts) CancelCampaign(_ context.Context, _ uuid.UUID, actor, _ string) (gift.Campaign, error) {
	f.cancelBy = actor
	return f.campaign, f.err
}

func (f *fakeGifts) Options() []store.GiftKindOption { return []store.GiftKindOption{} }

func routeFor(t *testing.T, method, path string) Route {
	t.Helper()
	for _, rt := range Routes() {
		if rt.Method == method && rt.Path == path {
			return rt
		}
	}
	t.Fatalf("no route %s %s", method, path)
	return Route{}
}

// TestGiftRoutesAreInTheirDomains: the box and the open are the player's; reading campaigns is
// viewer and sending or cancelling one is live_ops, like a hand-made grant.
func TestGiftRoutesAreInTheirDomains(t *testing.T) {
	cases := []struct {
		method, path string
		group        Group
		min          auth.Role
	}{
		{http.MethodGet, PlayerPrefix + "/gifts", GroupPlayer, auth.RoleViewer},
		{http.MethodPost, PlayerPrefix + "/gifts/{id}/open", GroupPlayer, auth.RoleViewer},
		{http.MethodGet, AdminPrefix + "/gift-options", GroupStaff, auth.RoleViewer},
		{http.MethodGet, AdminPrefix + "/gift-campaigns", GroupStaff, auth.RoleViewer},
		{http.MethodGet, AdminPrefix + "/gift-campaigns/{id}", GroupStaff, auth.RoleViewer},
		{http.MethodPost, AdminPrefix + "/gift-campaigns", GroupStaff, auth.RoleLiveOps},
		{http.MethodPost, AdminPrefix + "/gift-campaigns/{id}/cancel", GroupStaff, auth.RoleLiveOps},
	}
	for _, c := range cases {
		rt := routeFor(t, c.method, c.path)
		if rt.Group != c.group || (c.group == GroupStaff && rt.MinRole != c.min) {
			t.Errorf("%s %s = %s/%s, want %s/%s", c.method, c.path, rt.Group, rt.MinRole, c.group, c.min)
		}
	}
}

// TestPlayerGiftsReadsTheTokensPlayer: the box is the verified token's, whatever the query says, and
// an empty box is an empty array.
func TestPlayerGiftsReadsTheTokensPlayer(t *testing.T) {
	player := uuid.New()
	f := &fakeGifts{}
	rt := routeFor(t, http.MethodGet, PlayerPrefix+"/gifts")
	rec := serveRoute(t, rt.Pattern(), PlayerGifts(Deps{Gifts: f}), http.MethodGet,
		rt.Path+"?player_id="+uuid.New().String(), "", auth.WithIdentity(t.Context(), &auth.Identity{Subject: player}))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if f.boxFor != player {
		t.Errorf("box read for %s, want the token's %s", f.boxFor, player)
	}
	if !strings.Contains(rec.Body.String(), `"gifts":[]`) {
		t.Errorf("body = %s, want an empty gifts array", rec.Body)
	}
}

// TestPlayerOpenGiftUsesThePathAndTheToken: the gift is the path's and the player the token's; an
// expired gift is 410 and a missing one 404.
func TestPlayerOpenGiftUsesThePathAndTheToken(t *testing.T) {
	player, id := uuid.New(), uuid.New()
	rt := routeFor(t, http.MethodPost, PlayerPrefix+"/gifts/{id}/open")
	target := strings.Replace(rt.Path, "{id}", id.String(), 1)
	ctx := auth.WithIdentity(t.Context(), &auth.Identity{Subject: player})

	f := &fakeGifts{openRes: gift.OpenResult{Applied: true}}
	rec := serveRoute(t, rt.Pattern(), PlayerOpenGift(Deps{Gifts: f}), http.MethodPost, target, "", ctx)
	if rec.Code != http.StatusOK || f.openID != id || f.openFor != player {
		t.Fatalf("status %d, opened %s for %s; want 200, %s for %s", rec.Code, f.openID, f.openFor, id, player)
	}
	for _, c := range []struct {
		err  error
		code int
		want string
	}{
		{entitlement.ErrExpired, http.StatusGone, "entitlement_expired"},
		{entitlement.ErrNotFound, http.StatusNotFound, "entitlement_not_found"},
	} {
		f := &fakeGifts{err: c.err}
		rec := serveRoute(t, rt.Pattern(), PlayerOpenGift(Deps{Gifts: f}), http.MethodPost, target, "", ctx)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%v: %d %s, want %d %s", c.err, rec.Code, rec.Body, c.code, c.want)
		}
	}
}

// TestCreateCampaignTakesTheActorFromTheToken: the body cannot name the sender, times are RFC3339,
// ids are UUIDs, and an unknown player is 422 with the ids listed.
func TestCreateCampaignTakesTheActorFromTheToken(t *testing.T) {
	rt := routeFor(t, http.MethodPost, AdminPrefix+"/gift-campaigns")
	staff := auth.WithIdentity(t.Context(), &auth.Identity{Actor: "staff-7", Name: "Rin"})
	p := uuid.New()
	body := `{"title":"Thanks","message":"m","kind":"gift","class":"gift.small","audience":"players",` +
		`"player_ids":["` + p.String() + `"],"ends_at":"2030-01-02T03:04:05Z","reason":"r","idempotency_key":"k"}`

	f := &fakeGifts{campaign: gift.Campaign{ID: uuid.New()}}
	rec := serveRoute(t, rt.Pattern(), AdminCreateGiftCampaign(Deps{Gifts: f}), http.MethodPost, rt.Path, body, staff)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if f.created.Actor != "Rin" || f.created.Audience != gift.AudiencePlayers || len(f.created.PlayerIDs) != 1 ||
		f.created.PlayerIDs[0] != p || !f.created.EndsAt.Equal(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("request = %+v", f.created)
	}

	withActor := strings.Replace(body, `"reason":"r"`, `"reason":"r","actor":"someone-else"`, 1)
	rec = serveRoute(t, rt.Pattern(), AdminCreateGiftCampaign(Deps{Gifts: &fakeGifts{}}), http.MethodPost, rt.Path, withActor, staff)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("a body naming an actor = %d, want 400", rec.Code)
	}
	badID := strings.Replace(body, p.String(), "not-a-uuid", 1)
	rec = serveRoute(t, rt.Pattern(), AdminCreateGiftCampaign(Deps{Gifts: &fakeGifts{}}), http.MethodPost, rt.Path, badID, staff)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("a malformed player id = %d, want 400", rec.Code)
	}

	unknown := &fakeGifts{createErr: &gift.UnknownPlayersError{IDs: []uuid.UUID{p}}}
	rec = serveRoute(t, rt.Pattern(), AdminCreateGiftCampaign(Deps{Gifts: unknown}), http.MethodPost, rt.Path, body, staff)
	var envelope struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &envelope)
	if rec.Code != http.StatusUnprocessableEntity || envelope.Error.Code != "unknown_players" ||
		!strings.Contains(envelope.Error.Message, p.String()) {
		t.Errorf("unknown players = %d %s", rec.Code, rec.Body)
	}
}

// TestCancelCampaignRecordsTheActor: the cancellation names the token's staff member.
func TestCancelCampaignRecordsTheActor(t *testing.T) {
	rt := routeFor(t, http.MethodPost, AdminPrefix+"/gift-campaigns/{id}/cancel")
	target := strings.Replace(rt.Path, "{id}", uuid.New().String(), 1)
	f := &fakeGifts{}
	rec := serveRoute(t, rt.Pattern(), AdminCancelGiftCampaign(Deps{Gifts: f}), http.MethodPost, target, `{"reason":"oops"}`,
		auth.WithIdentity(t.Context(), &auth.Identity{Actor: "staff-1"}))
	if rec.Code != http.StatusOK || f.cancelBy != "staff-1" {
		t.Errorf("status %d, cancelled by %q", rec.Code, f.cancelBy)
	}
	f = &fakeGifts{err: gift.ErrAlreadyCancelled}
	rec = serveRoute(t, rt.Pattern(), AdminCancelGiftCampaign(Deps{Gifts: f}), http.MethodPost, target, `{"reason":"oops"}`,
		auth.WithIdentity(t.Context(), &auth.Identity{Actor: "staff-1"}))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "campaign_cancelled") {
		t.Errorf("second cancel = %d %s", rec.Code, rec.Body)
	}
}
