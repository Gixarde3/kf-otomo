package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/economy"
	"github.com/otomo-live/otomo/services/session/internal/rules"
)

// The display routes at the wire: which of economy's answers become which of ours, that a refusal
// writes nothing, and that both writes are idempotent. What is behind them — the row, its primary
// key, the map — is proved in internal/store against a real Postgres.

const testEconomyKey = "test-economy-session-key-0123456789abcdef"

// fakeDisplay is an in-memory DisplayStore that counts what it was asked to change, so a test can
// tell a refusal by the handler (no write) from a refusal by the store.
type fakeDisplay struct {
	mu     sync.Mutex
	slots  map[string]string
	writes int
	clears int
}

func newFakeDisplay() *fakeDisplay { return &fakeDisplay{slots: map[string]string{}} }

func (f *fakeDisplay) SetDisplay(_ context.Context, _ uuid.UUID, slot, item string) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	f.slots[slot] = item
	return time.Unix(1700000000, 0).UTC(), nil
}

func (f *fakeDisplay) ClearDisplay(_ context.Context, _ uuid.UUID, slot string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clears++
	delete(f.slots, slot)
	return nil
}

func (f *fakeDisplay) DisplayMap(_ context.Context, _ uuid.UUID) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]string, len(f.slots))
	for slot, item := range f.slots {
		out[slot] = item
	}
	return out, nil
}

// stubItem is one catalogue entry the stub economy serves.
type stubItem struct {
	slot  string
	owned bool
}

// stubEconomy serves GET /internal/economy/items/{id} the way economy does, and returns Session's
// real client pointed at it. The test therefore exercises the client's mapping from that service's
// answers — 404 item_unknown, a catalogue entry with or without the possession — rather than a
// stand-in for the idea of a client. An item absent from items is answered 404 item_unknown; an
// item present is answered with its display_slot and, when the caller named a player, `owned`.
func stubEconomy(t *testing.T, items map[string]stubItem) *economy.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/economy/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+testEconomyKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":"unauthorized"}}`)
			return
		}
		id := r.PathValue("id")
		it, ok := items[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"item_unknown","message":"the item is not in the catalogue"}}`)
			return
		}
		body := map[string]any{
			"item": id, "stackable": false, "max_stack": 0,
			"display_slot": it.slot, "attrs": map[string]any{},
		}
		if r.URL.Query().Get("player_id") != "" {
			body["owned"] = it.owned
		}
		_ = json.NewEncoder(w).Encode(body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return economy.New(srv.URL, testEconomyKey, srv.Client())
}

// displayRules returns rules that declare the given slots, which is what an instance publishes.
func displayRules(slots ...string) rules.Static {
	r := rules.Defaults()
	r.Display.Slots = slots
	return rules.Static{R: r}
}

// displayCall sends one request through the handler, with the caller's identity and the path value
// net/http would have set from the pattern.
func displayCall(t *testing.T, h *Handlers, method, pattern, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(method+" "+PlayerPrefix+pattern, h.For(Route{Method: method, Path: PlayerPrefix + pattern}))
	req := httptest.NewRequest(method, PlayerPrefix+path, strings.NewReader(body))
	req = req.WithContext(auth.WithIdentity(t.Context(), &auth.Identity{Subject: testPlayer.String()}))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// TestSetDisplayIsReadableFromBothReads: a displayable item the player owns becomes the slot's
// pointer, and a client sees it in GET /display *and* in GET /me — the second is the requirement
// that a card arrives in one call rather than two.
func TestSetDisplayIsReadableFromBothReads(t *testing.T) {
	d := newFakeDisplay()
	profiles := newFakeProfiles()
	if _, _, err := profiles.InitProfile(t.Context(), testPlayer, func() string { return "Tanuki" }); err != nil {
		t.Fatalf("InitProfile: %v", err)
	}
	items := stubEconomy(t, map[string]stubItem{"card_title": {slot: "title", owned: true}})
	h := &Handlers{Display: d, DisplayItems: items, Profiles: profiles, Rules: displayRules("title", "frame")}

	rec := displayCall(t, h, http.MethodPut, "/display/{slot}", "/display/title", `{"item_id":"card_title"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /display/title = %d %s", rec.Code, rec.Body)
	}
	if got := decodeMap(t, rec); got["title"] != "card_title" || len(got) != 1 {
		t.Errorf("PUT answered %v, want {title: card_title}", got)
	}

	rec = displayCall(t, h, http.MethodGet, "/display", "/display", "")
	if got := decodeMap(t, rec); got["title"] != "card_title" {
		t.Errorf("GET /display = %v, want the slot that was set", got)
	}

	rec = displayCall(t, h, http.MethodGet, "/me", "/me", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /me = %d %s", rec.Code, rec.Body)
	}
	var prof struct {
		Display map[string]string `json:"display"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &prof); err != nil {
		t.Fatalf("decode GET /me: %v", err)
	}
	if prof.Display["title"] != "card_title" {
		t.Errorf("GET /me display = %v, want the same map as GET /display", prof.Display)
	}
}

// TestSetDisplayRefusals: each refusal in the order the handler decides it, and nothing is written
// by any of them. The two that depend on economy — the item does not exist, and the player does not
// hold it — come back through the real client from a real (stub) HTTP server, so a 500 here would
// mean the mapping is wrong rather than the case missing.
func TestSetDisplayRefusals(t *testing.T) {
	cases := []struct {
		name   string
		items  map[string]stubItem
		slot   string
		body   string
		status int
		code   string
	}{
		{
			name: "not owned", items: map[string]stubItem{"card_title": {slot: "title", owned: false}},
			slot: "title", body: `{"item_id":"card_title"}`,
			status: http.StatusForbidden, code: "item_not_owned",
		},
		{
			name: "another slot", items: map[string]stubItem{"card_frame": {slot: "frame", owned: true}},
			slot: "title", body: `{"item_id":"card_frame"}`,
			status: http.StatusUnprocessableEntity, code: "item_not_displayable",
		},
		{
			name: "no slot at all", items: map[string]stubItem{"sword": {slot: "", owned: true}},
			slot: "title", body: `{"item_id":"sword"}`,
			status: http.StatusUnprocessableEntity, code: "item_not_displayable",
		},
		{
			name: "unknown slot", items: map[string]stubItem{"card_title": {slot: "title", owned: true}},
			slot: "titel", body: `{"item_id":"card_title"}`,
			status: http.StatusBadRequest, code: "slot_unknown",
		},
		{
			name: "unknown item", items: nil,
			slot: "title", body: `{"item_id":"no_such_item"}`,
			status: http.StatusNotFound, code: "item_unknown",
		},
		{
			name: "no item_id", items: map[string]stubItem{"card_title": {slot: "title", owned: true}},
			slot: "title", body: `{}`,
			status: http.StatusBadRequest, code: "invalid_body",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newFakeDisplay()
			h := &Handlers{
				Display:      d,
				DisplayItems: stubEconomy(t, tc.items),
				Rules:        displayRules("title", "frame"),
			}
			rec := displayCall(t, h, http.MethodPut, "/display/{slot}", "/display/"+tc.slot, tc.body)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.status, rec.Body)
			}
			if got := errorCodeOf(t, rec); got != tc.code {
				t.Errorf("code = %q, want %q", got, tc.code)
			}
			if d.writes != 0 {
				t.Errorf("%d writes for a refused set, want 0", d.writes)
			}
		})
	}
}

// TestDisplayWritesAreIdempotent: setting the same item twice is a 200 and leaves one slot, and
// clearing is a 200 whether or not the slot held anything — a client that retries a tap, or clears a
// slot it never set, is not making an error.
func TestDisplayWritesAreIdempotent(t *testing.T) {
	d := newFakeDisplay()
	h := &Handlers{
		Display:      d,
		DisplayItems: stubEconomy(t, map[string]stubItem{"card_title": {slot: "title", owned: true}}),
		Rules:        displayRules("title", "frame"),
	}

	for i := range 2 {
		rec := displayCall(t, h, http.MethodPut, "/display/{slot}", "/display/title", `{"item_id":"card_title"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("set %d = %d %s", i+1, rec.Code, rec.Body)
		}
	}
	if len(d.slots) != 1 || d.slots["title"] != "card_title" {
		t.Errorf("slots = %v after setting twice, want one pointer", d.slots)
	}

	for i := range 2 {
		rec := displayCall(t, h, http.MethodDelete, "/display/{slot}", "/display/title", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("clear %d = %d %s", i+1, rec.Code, rec.Body)
		}
		if got := decodeMap(t, rec); len(got) != 0 {
			t.Errorf("clear %d answered %v, want {}", i+1, got)
		}
	}

	// A slot that was never set.
	rec := displayCall(t, h, http.MethodDelete, "/display/{slot}", "/display/frame", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("clearing an unset slot = %d %s", rec.Code, rec.Body)
	}

	// And a slot the rules do not declare is refused even for a delete, so a typo cannot look
	// like it cleared something.
	rec = displayCall(t, h, http.MethodDelete, "/display/{slot}", "/display/titel", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("clearing an undeclared slot = %d, want 400", rec.Code)
	}
}

// TestSetDisplayWithoutEconomy: a deployment without SESSION_ECONOMY_KEY_PATH cannot establish
// ownership, so it refuses the set with a 503 the client can retry later rather than a 500 it would
// read as a bug, and it writes nothing.
func TestSetDisplayWithoutEconomy(t *testing.T) {
	d := newFakeDisplay()
	h := &Handlers{Display: d, Rules: displayRules("title")}

	rec := displayCall(t, h, http.MethodPut, "/display/{slot}", "/display/title", `{"item_id":"card_title"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body)
	}
	if got := errorCodeOf(t, rec); got != "display_unavailable" {
		t.Errorf("code = %q, want display_unavailable", got)
	}
	if d.writes != 0 {
		t.Errorf("%d writes without an economy read, want 0", d.writes)
	}

	// The read still works: a pointer already stored does not need the catalogue.
	if rec := displayCall(t, h, http.MethodGet, "/display", "/display", ""); rec.Code != http.StatusOK {
		t.Errorf("GET /display without an economy key = %d, want 200", rec.Code)
	}
}

// TestSetDisplayWithEconomyUnreachable: a deployment that runs without economy (its compose profile
// off) has a URL and a key but nothing answers. The set is the same 503 display_unavailable as with
// no key, not a 500, and it writes nothing.
func TestSetDisplayWithEconomyUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	dead := srv.URL
	srv.Close() // nothing listens there any more: the connection is refused
	d := newFakeDisplay()
	h := &Handlers{Display: d, DisplayItems: economy.New(dead, testEconomyKey, nil), Rules: displayRules("title")}

	rec := displayCall(t, h, http.MethodPut, "/display/{slot}", "/display/title", `{"item_id":"card_title"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body)
	}
	if got := errorCodeOf(t, rec); got != "display_unavailable" {
		t.Errorf("code = %q, want display_unavailable", got)
	}
	if d.writes != 0 {
		t.Errorf("%d writes without an economy answer, want 0", d.writes)
	}
}

// TestNoDeclaredSlotsRefusesEverySlot: an instance that publishes an empty list has said it has no
// display slots, and then every name is undeclared. The list is closed either way — this is the
// half of that rule that says deleting a slot from the document stops it being writable, instead of
// leaving the last value anyone stored as the only thing still allowed.
func TestUndeclaredSlotsByDefault(t *testing.T) {
	h := &Handlers{Display: newFakeDisplay(), DisplayItems: stubEconomy(t, nil), Rules: displayRules()}
	rec := displayCall(t, h, http.MethodPut, "/display/{slot}", "/display/title", `{"item_id":"card_title"}`)
	if rec.Code != http.StatusBadRequest || errorCodeOf(t, rec) != "slot_unknown" {
		t.Fatalf("status = %d %s, want 400 slot_unknown", rec.Code, rec.Body)
	}
}

// decodeMap reads a {slot: item_id} body.
func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	var out map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

// errorCodeOf reads the COM-5 code out of a session response.
func errorCodeOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return body.Error.Code
}
