package rules

import (
	"strings"
	"testing"
)

// TestDisplaySlotIsOptionalAndShaped: an item may say which slot it can fill, and the field is
// optional — an item with no slot is not displayable, which is what most items are. What is
// checked is the shape, because a slot name is written by one service (this one) and matched by
// another (Session, against the set it publishes), and a typo that loads is a value that never
// resolves.
func TestDisplaySlotIsOptionalAndShaped(t *testing.T) {
	r, err := LoadEnv(goodCurrencies,
		`[{"id":"card_title","stackable":false,"display_slot":"title"},{"id":"coin_token","stackable":true,"max_stack":99}]`,
		goodClasses, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	title, ok := r.Item("card_title")
	if !ok || title.DisplaySlot != "title" {
		t.Errorf("card_title = %+v, want display_slot title", title)
	}
	token, ok := r.Item("coin_token")
	if !ok || token.DisplaySlot != "" {
		t.Errorf("coin_token = %+v, want no display_slot", token)
	}

	for _, bad := range []string{"Title", "1title", "a:b", "no spaces", strings.Repeat("a", 33)} {
		_, err := LoadEnv(goodCurrencies,
			`[{"id":"card_title","stackable":false,"display_slot":"`+bad+`"}]`, goodClasses, "")
		if err == nil {
			t.Errorf("display_slot %q was accepted", bad)
			continue
		}
		if !strings.Contains(err.Error(), "display_slot") {
			t.Errorf("display_slot %q: error %q does not name the field", bad, err)
		}
	}
}
