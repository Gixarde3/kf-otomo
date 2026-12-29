package rules

import (
	"strings"
	"testing"
)

// TestDisplaySlotsAreDataAndClosed: the slots a player may point at an item are a published list,
// not a constant. The compiled-in default is none; a document supplies them; a document
// that lists none declares none; and a name that is not in the list is not allowed — which is what
// makes a typo in a client a refusal instead of a row nothing reads.
func TestDisplaySlotsAreDataAndClosed(t *testing.T) {
	def := Defaults()
	if len(def.Display.Slots) != 0 || def.Display.Allows("title") {
		t.Errorf("Defaults().Display = %v, want no slots; the list is closed", def.Display.Slots)
	}

	r, err := Parse([]byte(`{"display":{"slots":["avatar"]}}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !r.Display.Allows("avatar") || r.Display.Allows("title") {
		t.Errorf("Display = %v, want exactly what the document declares", r.Display.Slots)
	}

	empty, err := Parse([]byte(`{"display":{"slots":[]}}`))
	if err != nil {
		t.Fatalf("Parse(empty list): %v", err)
	}
	if len(empty.Display.Slots) != 0 || empty.Display.Allows("title") {
		t.Errorf("Display = %v, want no slots", empty.Display.Slots)
	}

	for _, bad := range []struct{ doc, want string }{
		{`{"display":{"slots":["title","title"]}}`, "twice"},
		{`{"display":{"slots":["Title"]}}`, "display.slots"},
		{`{"display":{"slots":[""]}}`, "display.slots"},
		{`{"display":{"slots":["two words"]}}`, "display.slots"},
		{`{"display":{"slots":["` + strings.Repeat("a", 33) + `"]}}`, "display.slots"},
		{`{"display":{"slot":["title"]}}`, "unknown field"},
	} {
		if _, err := Parse([]byte(bad.doc)); err == nil {
			t.Errorf("Parse(%s) accepted the document", bad.doc)
		} else if !strings.Contains(err.Error(), bad.want) {
			t.Errorf("Parse(%s) = %q, want a message naming %q", bad.doc, err, bad.want)
		}
	}
}
