package attrs

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// The schema, on its own: what a patch may say, what it may not, and how a stored value reads
// back. Everything here runs without a database, because it is the shape of the data rather than
// the transaction around it.

func mustPatch(t *testing.T, raw string) Patch {
	t.Helper()
	var p Patch
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return p
}

// TestPatchRefusesAnUnknownKey: a misspelled key is a refusal, not a field stored for a later
// reader to guess at.
func TestPatchRefusesAnUnknownKey(t *testing.T) {
	for _, raw := range []string{
		`{"levle": 3}`,
		`{"level": 3, "xp": 100}`,
		`{"Count": 1}`,
	} {
		// The body decoder cannot know the declaration, so the refusal is Validate's.
		p := mustPatch(t, raw)
		if err := p.Validate(Default()); !errors.Is(err, ErrInvalid) || !errors.Is(err, ErrUnknown) {
			t.Errorf("%s validated as %+v (err %v), want ErrInvalid (and ErrUnknown)", raw, p, err)
		}
	}
}

// TestPatchRefusesAValueOutsideTheSchema: both numbers are bounded, and a patch that names nothing
// is refused rather than treated as a no-op.
func TestPatchRefusesAValueOutsideTheSchema(t *testing.T) {
	cases := []string{
		`{"level": -1}`,
		`{"counter": -1}`,
		`{"level": 1000000001}`,
		`{"counter": 1000000001}`,
		`{}`,
		`{"available_at": "not-a-time"}`,
		`{"available_at": "2026-11-05T09:30:00"}`,
		`{"available_at": 1762000000}`,
	}
	for _, raw := range cases {
		// Some values are refused while decoding (a timestamp that is not a string, an unknown
		// key) and some when validated (a number out of range, a patch that names nothing). Both
		// are the one sentinel, which is what a route maps to 400.
		var p Patch
		err := json.Unmarshal([]byte(raw), &p)
		if err == nil {
			err = p.Validate(Default())
		}
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s was accepted (err %v), want ErrInvalid", raw, err)
		}
	}
}

// TestPatchNormalisesAvailableAt: one instant is one stored value, whatever offset the caller
// sent, so a comparison of two writes is a comparison of times rather than of spellings.
func TestPatchNormalisesAvailableAt(t *testing.T) {
	p := mustPatch(t, `{"available_at": "2026-11-05T17:30:00+08:00"}`)
	if err := p.Validate(Default()); err != nil {
		t.Fatalf("validate: %v", err)
	}
	got := p.Apply(Default(), Attrs{})
	want := time.Date(2026, 11, 5, 9, 30, 0, 0, time.UTC)
	at, ok := got.Time("available_at")
	if !ok || !at.Equal(want) {
		t.Fatalf("available_at = %v, want %v", at, want)
	}
	if string(got["available_at"]) != `"2026-11-05T09:30:00Z"` {
		t.Errorf("stored as %s, want the UTC form", got["available_at"])
	}
	if _, err := json.Marshal(got); err != nil {
		t.Fatalf("marshal: %v", err)
	}
}

// TestPatchTouchesOnlyItsKeys: a partial patch is partial. This is what makes "reset the counter,
// leave the level alone" one call rather than a read-modify-write the caller could lose.
func TestPatchTouchesOnlyItsKeys(t *testing.T) {
	at := time.Date(2026, 11, 5, 9, 30, 0, 0, time.UTC)
	base := P("level", 7, "counter", 2, "available_at", at).Apply(Default(), Attrs{})

	got := mustPatch(t, `{"counter": 0}`).Apply(Default(), base)
	if got.Int("level") != 7 || got.Int("counter") != 0 {
		t.Errorf("patch of counter gave %+v, want level 7 counter 0", got)
	}
	if _, ok := got.Time("available_at"); !ok {
		t.Error("a patch that did not name available_at cleared it")
	}

	cleared := mustPatch(t, `{"available_at": null}`).Apply(Default(), base)
	if _, ok := cleared.Time("available_at"); ok {
		t.Errorf("available_at = %s after null, want it cleared", cleared["available_at"])
	}
	if cleared.Int("level") != 7 || cleared.Int("counter") != 2 {
		t.Errorf("clearing available_at changed %+v", cleared)
	}
}

// TestAdvanceStopsAtItsCeiling: the max level is the caller's rule, refused rather than clamped,
// and refusing leaves the value where it was.
func TestAdvanceStopsAtItsCeiling(t *testing.T) {
	adv := Advance{Field: "level", By: 1, Max: 10}
	if err := adv.Validate(Default()); err != nil {
		t.Fatalf("validate: %v", err)
	}

	next, value, err := adv.Apply(Default(), Attrs(P("level", 9)))
	if err != nil {
		t.Fatalf("9 -> 10: %v", err)
	}
	if value != 10 || next.Int("level") != 10 {
		t.Fatalf("9 + 1 = %d (%+v), want 10", value, next)
	}

	got, value, err := adv.Apply(Default(), Attrs(P("level", 10)))
	if !errors.Is(err, ErrAboveMax) {
		t.Fatalf("10 + 1 = %v (value %d), want ErrAboveMax", err, value)
	}
	if got.Int("level") != 10 {
		t.Errorf("a refused advance left level %d, want the unchanged 10", got.Int("level"))
	}
}

// TestAdvanceMovesOneFieldOnly: a counter advance does not touch the level, and a typo in the
// field name is refused rather than silently moving the other one.
func TestAdvanceMovesOneFieldOnly(t *testing.T) {
	next, value, err := (Advance{Field: "counter", By: 3}).Apply(Default(), Attrs(P("level", 3, "counter", 1)))
	if err != nil {
		t.Fatalf("advance counter: %v", err)
	}
	if value != 4 || next.Int("counter") != 4 || next.Int("level") != 3 {
		t.Errorf("counter advance gave %+v (value %d), want level 3 counter 4", next, value)
	}

	for _, adv := range []Advance{
		{Field: "xp", By: 1},
		{Field: "", By: 1},
		{Field: "level", By: 0},
		{Field: "level", By: -1},
	} {
		if err := adv.Validate(Default()); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v validated (err %v), want ErrInvalid", adv, err)
		}
	}
}

// TestStoredAndDecodeAgree: the empty state is an object on the row and nothing on the wire, and a
// value written by a newer build still reads here — a read must not fail a player's inventory.
func TestStoredAndDecodeAgree(t *testing.T) {
	if got := (Attrs{}).Stored(); got != "{}" {
		t.Errorf("empty stored as %s, want {}", got)
	}

	zero, err := Decode([]byte(`{}`))
	if err != nil || !zero.IsZero() {
		t.Errorf("decode {} = %+v (%v), want the zero value", zero, err)
	}
	nul, err := Decode([]byte(`null`))
	if err != nil || !nul.IsZero() {
		t.Errorf("decode null = %+v (%v), want the zero value", nul, err)
	}
	empty, err := Decode(nil)
	if err != nil || !empty.IsZero() {
		t.Errorf("decode nil = %+v (%v), want the zero value", empty, err)
	}

	future, err := Decode([]byte(`{"level": 6, "counter": 1, "affinity": "fire"}`))
	if err != nil {
		t.Fatalf("decode a value with a newer key: %v", err)
	}
	if future.Int("level") != 6 || future.Int("counter") != 1 {
		t.Errorf("decode with a newer key = %+v, want level 6 counter 1", future)
	}

	at := time.Date(2026, 11, 5, 9, 30, 0, 0, time.UTC)
	stored := Attrs(P("level", 2, "counter", 1, "available_at", at)).Stored()
	back, err := Decode([]byte(stored))
	if err != nil {
		t.Fatalf("decode %s: %v", stored, err)
	}
	if back.Int("level") != 2 || back.Int("counter") != 1 || !hasAt(back, at) {
		t.Errorf("round trip of %s gave %+v", stored, back)
	}
}

func hasAt(a Attrs, want time.Time) bool {
	got, ok := a.Time("available_at")
	return ok && got.Equal(want)
}
