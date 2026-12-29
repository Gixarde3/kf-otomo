package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"uuid"
)

// fakePossessions answers the ownership read and records what it was asked, so a test can tell a
// refusal by the handler (no call) from one by the store.
type fakePossessions struct {
	owned   bool
	err     error
	calls   int
	gotFor  uuid.UUID
	gotItem string
}

func (f *fakePossessions) Owns(_ context.Context, playerID uuid.UUID, itemID string) (bool, error) {
	f.calls++
	f.gotFor, f.gotItem = playerID, itemID
	return f.owned, f.err
}

// ownershipRouter serves one route through a real ServeMux, so the test also proves the pattern's
// two path values are the ones the handler reads — a handler that read the wrong segment would
// answer `owned: false` for every well-formed request.
func ownershipRouter(t *testing.T, d Deps) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	for _, rt := range Routes() {
		if rt.Path != InternalPrefix+"/players/{player_id}/items/{item_id}" {
			continue
		}
		mux.Handle(rt.Pattern(), Handlers(d)[rt.Pattern()])
	}
	path := "/internal/economy/players/" + playerID.String() + "/items/item.one"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// TestOwnsAnswersWhetherThePlayerHoldsIt: the route is the question chat asks about an
// attachment, so the answer has to name the player and the item it answered about and carry the
// boolean. `owned: false` is a 200 — a player holding nothing is not a bad request, and a caller
// that read a 404 as "not owned" would be unable to tell it from a missing route.
func TestOwnsAnswersWhetherThePlayerHoldsIt(t *testing.T) {
	for _, owned := range []bool{true, false} {
		f := &fakePossessions{owned: owned}
		rec := ownershipRouter(t, Deps{Possessions: f})

		if rec.Code != http.StatusOK {
			t.Fatalf("owned=%t: status = %d, want 200 (%s)", owned, rec.Code, rec.Body.String())
		}
		var got ownsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %q: %v", rec.Body.String(), err)
		}
		if got.Owned != owned || got.PlayerID != playerID.String() || got.ItemID != "item.one" {
			t.Fatalf("owned=%t: body = %+v", owned, got)
		}
		if f.calls != 1 || f.gotFor != playerID || f.gotItem != "item.one" {
			t.Fatalf("store saw %d calls for %v/%q", f.calls, f.gotFor, f.gotItem)
		}
	}
}

// TestOwnsRefusesABadPlayerID: the player is a path segment and has to be a UUID. A malformed one
// must not reach the store, or a caller could probe the inventory with a wildcard it invented.
func TestOwnsRefusesABadPlayerID(t *testing.T) {
	mux := http.NewServeMux()
	for _, rt := range Routes() {
		if rt.Path == InternalPrefix+"/players/{player_id}/items/{item_id}" {
			mux.Handle(rt.Pattern(), Handlers(Deps{Possessions: &fakePossessions{}})[rt.Pattern()])
		}
	}
	for name, path := range map[string]string{
		"not a uuid": "/internal/economy/players/nope/items/item.one",
		"nil uuid":   "/internal/economy/players/00000000-0000-0000-0000-000000000000/items/item.one",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (%s)", name, rec.Code, rec.Body.String())
		}
		if code := errorCode(t, rec); code != "invalid_request" {
			t.Errorf("%s: code = %q, want invalid_request", name, code)
		}
	}
}

// TestOwnsIs500WithoutAPossessionRead: a service assembled without the read answers 500 rather
// than `owned: false`, which would silently refuse every attachment in the instance.
func TestOwnsIs500WithoutAPossessionRead(t *testing.T) {
	rec := ownershipRouter(t, Deps{})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "internal_error") {
		t.Fatalf("body %q does not carry internal_error", rec.Body.String())
	}
}

// TestOwnsIs500WhenTheReadFails: a database failure is not "does not own it". Chat maps an
// unavailable Economy to ownership_unavailable and an answer of false to attachment_not_owned;
// making the two the same would blame the player for an outage.
func TestOwnsIs500WhenTheReadFails(t *testing.T) {
	rec := ownershipRouter(t, Deps{Possessions: &fakePossessions{err: errors.New("connection reset")}})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (%s)", rec.Code, rec.Body.String())
	}
}
