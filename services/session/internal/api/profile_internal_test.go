package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/store"
)

func doPlayerProfile(t *testing.T, h *Handlers, id string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/internal/session/players/"+id, nil)
	req.SetPathValue("player_id", id)
	rec := httptest.NewRecorder()
	h.PlayerProfile(rec, req)
	return rec
}

func TestPlayerProfileBodies(t *testing.T) {
	named := time.Unix(1_700_000_000, 0).UTC()
	idNamed := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789d1")
	idEmpty := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789d2")
	idUnnamed := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789d3")
	f := newFakeProfiles()
	f.profiles[idNamed] = store.Profile{PlayerID: idNamed, DisplayName: "Tanuki", Discriminator: 4417,
		NameChangedAt: &named, Ext: []byte(`{"decks":[{"name":"a"}]}`)}
	f.profiles[idEmpty] = store.Profile{PlayerID: idEmpty, DisplayName: "Kitsune", Discriminator: 7, NameChangedAt: &named, Ext: []byte(`{}`)}
	// A profile the store built in memory carries no ext at all; it must still read {}.
	f.profiles[idUnnamed] = store.Profile{PlayerID: idUnnamed, DisplayName: "Player0042", Discriminator: 12}
	h := &Handlers{Profiles: f}

	for _, tc := range []struct {
		id   uuid.UUID
		want string
	}{
		{idNamed, `{"player_id":"` + idNamed.String() + `","display_name":"Tanuki","discriminator":4417,"named":true,"ext":{"decks":[{"name":"a"}]}}`},
		{idEmpty, `{"player_id":"` + idEmpty.String() + `","display_name":"Kitsune","discriminator":7,"named":true,"ext":{}}`},
		{idUnnamed, `{"player_id":"` + idUnnamed.String() + `","display_name":"Player0042","discriminator":12,"named":false,"ext":{}}`},
	} {
		rec := doPlayerProfile(t, h, tc.id.String())
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d %s, want 200", tc.id, rec.Code, rec.Body)
		}
		if got := strings.TrimSpace(rec.Body.String()); got != tc.want {
			t.Errorf("body = %s\nwant   %s", got, tc.want)
		}
	}
}

func TestPlayerProfileErrors(t *testing.T) {
	h := &Handlers{Profiles: newFakeProfiles()}
	for _, tc := range []struct {
		name, id, code string
		status         int
	}{
		{"unknown player", "018f4a3e-1c2d-7abc-8def-0123456789d9", "player_not_found", http.StatusNotFound},
		{"malformed", "not-a-uuid", "invalid_player_id", http.StatusBadRequest},
		{"nil", "00000000-0000-0000-0000-000000000000", "invalid_player_id", http.StatusBadRequest},
	} {
		rec := doPlayerProfile(t, h, tc.id)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"`+tc.code+`"`) {
			t.Errorf("%s: %d %s, want %d %s", tc.name, rec.Code, rec.Body, tc.status, tc.code)
		}
	}
}

func TestPlayerProfileStoreFailureIs500(t *testing.T) {
	f := &failingProfiles{fakeProfiles: newFakeProfiles()}
	rec := doPlayerProfile(t, &Handlers{Profiles: f}, testPlayer.String())
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	if rec := doPlayerProfile(t, &Handlers{}, testPlayer.String()); rec.Code != http.StatusInternalServerError {
		t.Errorf("no store: status = %d, want 500", rec.Code)
	}
}

type failingProfiles struct{ *fakeProfiles }

func (failingProfiles) GetProfile(_ context.Context, _ uuid.UUID) (store.Profile, error) {
	return store.Profile{}, errors.New("db down")
}

// The internal profile read carries the player's equipped display map, the same map GET /display
// serves the caller. A Handlers with no display store leaves the key out entirely, which is what the
// bodies above assert; a running service always has one.
func TestPlayerProfileCarriesTheDisplayMap(t *testing.T) {
	id := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789e1")
	f := newFakeProfiles()
	f.profiles[id] = store.Profile{PlayerID: id, DisplayName: "Tanuki", Discriminator: 7, Ext: []byte(`{}`)}
	disp := newFakeDisplay()
	h := &Handlers{Profiles: f, Display: disp}

	rec := doPlayerProfile(t, h, id.String())
	want := `{"player_id":"` + id.String() + `","display_name":"Tanuki","discriminator":7,"named":false,"ext":{},"display":{}}`
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || got != want {
		t.Fatalf("nothing equipped: %d %s\nwant %s", rec.Code, got, want)
	}

	disp.slots["title"] = "card_title"
	disp.slots["frame"] = "card_frame"
	rec = doPlayerProfile(t, h, id.String())
	want = `{"player_id":"` + id.String() + `","display_name":"Tanuki","discriminator":7,"named":false,"ext":{},"display":{"frame":"card_frame","title":"card_title"}}`
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || got != want {
		t.Fatalf("two slots: %d %s\nwant %s", rec.Code, got, want)
	}
	if disp.writes != 0 || disp.clears != 0 {
		t.Errorf("the read wrote: %d sets, %d clears", disp.writes, disp.clears)
	}

	// 404 is unchanged, and a player with no profile never reaches the display store.
	if rec := doPlayerProfile(t, h, "018f4a3e-1c2d-7abc-8def-0123456789e9"); rec.Code != http.StatusNotFound ||
		!strings.Contains(rec.Body.String(), `"player_not_found"`) {
		t.Errorf("unknown player: %d %s", rec.Code, rec.Body)
	}
}

type failingDisplay struct{ *fakeDisplay }

func (failingDisplay) DisplayMap(context.Context, uuid.UUID) (map[string]string, error) {
	return nil, errors.New("db down")
}

func TestPlayerProfileDisplayFailureIs500(t *testing.T) {
	f := newFakeProfiles()
	f.profiles[testPlayer] = store.Profile{PlayerID: testPlayer, DisplayName: "Tanuki", Discriminator: 7}
	rec := doPlayerProfile(t, &Handlers{Profiles: f, Display: failingDisplay{newFakeDisplay()}}, testPlayer.String())
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
}

// The internal profile read carries when the profile was made, which the economy uses to keep a
// gift campaign to the players who existed before it started.
func TestPlayerProfileCarriesCreatedAt(t *testing.T) {
	id := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789e2")
	f := newFakeProfiles()
	f.profiles[id] = store.Profile{PlayerID: id, DisplayName: "Tanuki", Discriminator: 7, Ext: []byte(`{}`),
		CreatedAt: time.Date(2026, 11, 1, 8, 0, 0, 0, time.FixedZone("x", 8*3600))}
	rec := doPlayerProfile(t, &Handlers{Profiles: f}, id.String())
	if !strings.Contains(rec.Body.String(), `"created_at":"2026-11-01T00:00:00Z"`) {
		t.Fatalf("body = %s, want created_at in UTC", rec.Body)
	}
}
