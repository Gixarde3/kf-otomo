package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// fakeCatalogue answers the item read without a database and remembers what it was asked, so a
// handler test can tell a path id from a query parameter and a parsed player id from a string.
type fakeCatalogue struct {
	facts     store.ItemFacts
	err       error
	gotID     string
	gotPlayer uuid.UUID
	calls     int
}

func (f *fakeCatalogue) Item(_ context.Context, id string, playerID uuid.UUID) (store.ItemFacts, error) {
	f.calls++
	f.gotID, f.gotPlayer = id, playerID
	return f.facts, f.err
}

// readItem sends one GET through the handler with the path value net/http would have set.
func readItem(t *testing.T, d Deps, id, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, InternalPrefix+"/items/"+id+query, nil)
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	ReadItem(d)(rec, req)
	return rec
}

// TestReadItemAnswersTheCatalogue: without a player id the answer is the catalogue entry and
// nothing about a player — owned is absent rather than false, because a catalogue read answers
// no question about ownership and a client must not mistake the absence of a player for a
// refusal.
func TestReadItemAnswersTheCatalogue(t *testing.T) {
	fc := &fakeCatalogue{facts: store.ItemFacts{
		Item: "card_title", Stackable: false, MaxStack: 0, DisplaySlot: "title",
	}}
	rec := readItem(t, Deps{Catalogue: fc}, "card_title", "")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if got["item"] != "card_title" || got["display_slot"] != "title" {
		t.Errorf("body = %v, want card_title in slot title", got)
	}
	if _, present := got["owned"]; present {
		t.Errorf("body = %v carries owned, but no player was named", got)
	}
	if fc.gotID != "card_title" || fc.gotPlayer != uuid.Nil() {
		t.Errorf("catalogue asked for %q by %v, want card_title and no player", fc.gotID, fc.gotPlayer)
	}
}

// TestReadItemCarriesThePossession: a player id in the query reaches the catalogue read as a
// UUID and the possession comes back with it, which is the whole reason the two facts are one
// call: a caller deciding "may this player show this item" gets the answer without a second
// round trip.
func TestReadItemCarriesThePossession(t *testing.T) {
	yes := true
	fc := &fakeCatalogue{facts: store.ItemFacts{
		Item: "card_title", DisplaySlot: "title", Owned: &yes,
		Attrs: attrs.Attrs{"level": []byte("3")},
	}}
	rec := readItem(t, Deps{Catalogue: fc}, "card_title", "?player_id="+playerID.String())

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	if fc.gotPlayer != playerID {
		t.Errorf("catalogue asked about player %v, want %v", fc.gotPlayer, playerID)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if got["owned"] != true {
		t.Errorf("body = %v, want owned true", got)
	}
	recorded, ok := got["attrs"].(map[string]any)
	if !ok || recorded["level"].(float64) != 3 {
		t.Errorf("attrs = %v, want the level the possession carries", got["attrs"])
	}
}

// TestReadItemRefuses: the two ways the read can be wrong at the wire. An id the catalogue does
// not have is 404 item_unknown; a player_id that is not a UUID is 400 before the catalogue is
// asked anything, so a typo in a caller's query cannot become a lookup for a player id of
// zeroes.
func TestReadItemRefuses(t *testing.T) {
	cases := []struct {
		name   string
		fc     *fakeCatalogue
		id     string
		query  string
		status int
		code   string
	}{
		{"unknown item", &fakeCatalogue{err: ledger.ErrUnknownItem}, "nope", "", http.StatusNotFound, "item_unknown"},
		{"bad player id", &fakeCatalogue{}, "card_title", "?player_id=not-a-uuid", http.StatusBadRequest, "invalid_body"},
		{"no catalogue wired", nil, "card_title", "", http.StatusInternalServerError, "internal_error"},
	}
	for _, tc := range cases {
		d := Deps{}
		if tc.fc != nil {
			d.Catalogue = tc.fc
		}
		rec := readItem(t, d, tc.id, tc.query)
		if rec.Code != tc.status {
			t.Errorf("%s: status = %d, want %d (%s)", tc.name, rec.Code, tc.status, rec.Body.String())
			continue
		}
		if code := errorCode(t, rec); code != tc.code {
			t.Errorf("%s: code = %q, want %q", tc.name, code, tc.code)
		}
		if tc.fc != nil && tc.code == "invalid_body" && tc.fc.calls != 0 {
			t.Errorf("%s: the catalogue was asked despite the bad query", tc.name)
		}
	}
}
