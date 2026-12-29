package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// The internal item routes at the wire: the body a game server sends, the body it must not, and
// the statuses it gets back. What is behind them — the transaction, the row lock, the rollback —
// is proved in internal/store against a real Postgres; a handler test is about the contract.

// TestConsumeCarriesTheLevelUpInOneBody: copies, currency and a level arrive as one request, and
// every field reaches the ledger. It is the requirement that the build-up be expressible as one
// call, checked at the boundary rather than in the store.
func TestConsumeCarriesTheLevelUpInOneBody(t *testing.T) {
	f := &fakeLedger{consume: ledger.ConsumeResult{PlayerID: playerID, Key: "buildup-1"}}
	body := `{"player_id":"` + playerID.String() + `","key":"buildup-1","reason":"item.upgrade",` +
		`"ref":"item:1001","item_id":"item:1001",` +
		`"items":[{"item":"copy:1001","qty":3}],` +
		`"currencies":[{"currency":"coin","amount":500}],` +
		`"advance":{"field":"level","by":1,"max":10},` +
		`"attrs":{"counter":0,"available_at":"2026-11-05T09:30:00Z"}}` + "\n"

	rec := serve(t, Consume(Deps{Ledger: f}), body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}

	got := f.gotConsume
	if got.ItemID != "item:1001" || len(got.Items) != 1 || got.Items[0].Item != "copy:1001" || got.Items[0].Qty != 3 {
		t.Errorf("item legs = %+v, want one copy:1001 leg of 3 for item:1001", got.Items)
	}
	if len(got.Currencies) != 1 || got.Currencies[0].Currency != "coin" || got.Currencies[0].Amount != 500 {
		t.Errorf("currency legs = %+v, want 500 coin", got.Currencies)
	}
	if got.Advance == nil || got.Advance.Field != "level" || got.Advance.By != 1 || got.Advance.Max != 10 {
		t.Errorf("advance = %+v, want level +1 up to 10", got.Advance)
	}
	if got.Set == nil || string((*got.Set)["counter"]) != "0" || len((*got.Set)["available_at"]) == 0 {
		t.Errorf("attrs patch = %+v, want a counter of 0 and an available_at", got.Set)
	}
}

// TestConsumeRefusesAnAmountAtTheTopLevel: the body has no top-level amount. A caller that thinks
// it is naming what the call pays finds out at the door — the same bargain the grant route makes,
// because a consume's numbers are prices and every one of them is a leg.
func TestConsumeRefusesAnAmountAtTheTopLevel(t *testing.T) {
	f := &fakeLedger{}
	body := `{"player_id":"` + playerID.String() + `","key":"k","reason":"r","item_id":"item:1001",` +
		`"qty":1,"amount":500000}` + "\n"

	rec := serve(t, Consume(Deps{Ledger: f}), body, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if code := errorCode(t, rec); code != "invalid_body" {
		t.Errorf("code = %q, want invalid_body", code)
	}
	if f.calls != 0 {
		t.Error("the ledger was called for a body it should have refused")
	}
}

// TestItemAttrsMapsAnUndeclaredField: which attributes exist is the instance's declaration, which
// the store checks (the body decoder cannot know it). A field the declaration does not name comes
// back as a 422 naming the field, with its own code, so a misspelled key is not stored for a game to
// read back as zero.
func TestItemAttrsMapsAnUndeclaredField(t *testing.T) {
	f := &fakeLedger{err: fmt.Errorf("%w: attrs field %q is not an item attribute this instance declares", attrs.ErrUnknown, "levle")}
	body := `{"player_id":"` + playerID.String() + `","key":"k","reason":"r","item_id":"item:1001",` +
		`"attrs":{"levle":3}}` + "\n"

	rec := serve(t, ItemAttrs(Deps{Ledger: f}), body, nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	if code := errorCode(t, rec); code != "attr_unknown" {
		t.Errorf("code = %q, want attr_unknown", code)
	}
	if !strings.Contains(rec.Body.String(), "levle") {
		t.Errorf("the refusal does not name the field: %s", rec.Body.String())
	}
}

// TestItemAttrsMapsAnUnheldItem: the game server asking to change state on an item the player does
// not have is a 409 with its own code, so the adapter can tell it apart from a bad body.
func TestItemAttrsMapsAnUnheldItem(t *testing.T) {
	f := &fakeLedger{err: ledger.ErrItemNotHeld}
	rec := serve(t, ItemAttrs(Deps{Ledger: f}),
		`{"player_id":"`+playerID.String()+`","key":"k","reason":"r","item_id":"item:1001","attrs":{"level":1}}`+"\n", nil)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	if code := errorCode(t, rec); code != "item_not_held" {
		t.Errorf("code = %q, want item_not_held", code)
	}
}

// TestItemAdvanceAnswersTheValue: the answer says which value moved and what it now is, which is
// what a build-up screen renders without a second read.
func TestItemAdvanceAnswersTheValue(t *testing.T) {
	f := &fakeLedger{advance: ledger.AdvanceResult{
		PlayerID: playerID, Item: "item:1001",
		Attrs: attrs.Attrs{"level": []byte("4")}, Value: 4,
	}}
	body := `{"player_id":"` + playerID.String() + `","key":"bump-1","reason":"item.upgrade",` +
		`"item_id":"item:1001","advance":{"field":"level","by":1,"max":10}}` + "\n"

	rec := serve(t, ItemAdvance(Deps{Ledger: f}), body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	if f.gotAdvance.Advance.Field != "level" || f.gotAdvance.Advance.By != 1 || f.gotAdvance.Advance.Max != 10 {
		t.Errorf("advance reached the ledger as %+v", f.gotAdvance.Advance)
	}
	var out struct {
		Item  string `json:"item"`
		Value int64  `json:"value"`
		Attrs struct {
			Level int64 `json:"level"`
		} `json:"attrs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode answer: %v", err)
	}
	if out.Item != "item:1001" || out.Value != 4 || out.Attrs.Level != 4 {
		t.Errorf("answer = %+v, want the level 4 it moved to", out)
	}
}

// TestItemRoutesAreOnTheInternalListenerOnly: all three are service-key routes, so none of them is
// reachable with a player token or from the public listener.
func TestItemRoutesAreOnTheInternalListenerOnly(t *testing.T) {
	want := map[string]bool{
		"POST /internal/economy/consume":       false,
		"POST /internal/economy/items/attrs":   false,
		"POST /internal/economy/items/advance": false,
	}
	for _, rt := range Routes() {
		if _, ok := want[rt.Pattern()]; !ok {
			continue
		}
		want[rt.Pattern()] = true
		if rt.Group != GroupInternal {
			t.Errorf("%s is in group %v, want internal", rt.Pattern(), rt.Group)
		}
		if len(rt.Roles) != 1 || rt.Roles[0] != "gameserver" {
			t.Errorf("%s admits roles %v, want only gameserver", rt.Pattern(), rt.Roles)
		}
	}
	for pattern, found := range want {
		if !found {
			t.Errorf("%s is not in the route table", pattern)
		}
	}
}

// TestItemAttrsAnswersTheState: an attrs write answers what the row now holds, so a caller does
// not have to read it back to know what it wrote.
func TestItemAttrsAnswersTheState(t *testing.T) {
	f := &fakeLedger{attrs: ledger.AttrsResult{
		PlayerID: playerID, Item: "item:1001", Attrs: attrs.Attrs{"level": []byte("2"), "counter": []byte("1")},
	}}
	body := `{"player_id":"` + playerID.String() + `","key":"k","reason":"r","item_id":"item:1001",` +
		`"attrs":{"level":2,"counter":1}}` + "\n"

	rec := serve(t, ItemAttrs(Deps{Ledger: f}), body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Item  string `json:"item"`
		Attrs struct {
			Level   int64 `json:"level"`
			Counter int64 `json:"counter"`
		} `json:"attrs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode answer: %v", err)
	}
	if out.Item != "item:1001" || out.Attrs.Level != 2 || out.Attrs.Counter != 1 {
		t.Errorf("answer = %+v, want level 2 counter 1", out)
	}
}
