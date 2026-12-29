package store

import (
	"testing"

	"uuid"
)

// TestDisplayRoundTrip is the row the display routes stand on: one pointer per (player, slot), a
// repeated set of the same item that changes nothing, a set of a different item that does, and a
// clear that removes the row rather than leaving a state to interpret.
func TestDisplayRoundTrip(t *testing.T) {
	db := testDB(t)
	player := newPlayer(t, db, "display-"+uuid.NewV7().String())
	other := newPlayer(t, db, "display-"+uuid.NewV7().String())

	m, err := db.DisplayMap(t.Context(), player)
	if err != nil {
		t.Fatalf("DisplayMap on an empty player: %v", err)
	}
	if m == nil || len(m) != 0 {
		t.Fatalf("DisplayMap = %v, want an empty map (never nil)", m)
	}

	first, err := db.SetDisplay(t.Context(), player, "title", "card_title")
	if err != nil {
		t.Fatalf("SetDisplay: %v", err)
	}
	// The same item again: one row, and the timestamp of the choice does not move, so the row says
	// when the slot last *changed*.
	again, err := db.SetDisplay(t.Context(), player, "title", "card_title")
	if err != nil {
		t.Fatalf("SetDisplay (again): %v", err)
	}
	if !again.Equal(first) {
		t.Errorf("updated_at moved on a repeated set: %s then %s", first, again)
	}

	var rows int
	if err := db.Pool.QueryRow(t.Context(),
		`SELECT count(*) FROM player_display WHERE player_id = $1::uuid`, player.String()).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 1 {
		t.Fatalf("%d rows after setting the same item twice, want 1", rows)
	}

	// A different item is a change, and the slot still holds one row.
	changed, err := db.SetDisplay(t.Context(), player, "title", "card_title_2")
	if err != nil {
		t.Fatalf("SetDisplay (new item): %v", err)
	}
	if changed.Before(again) {
		t.Errorf("updated_at went backwards: %s then %s", again, changed)
	}

	// A second slot, and a second player, whose maps must not see each other.
	if _, err := db.SetDisplay(t.Context(), player, "frame", "card_frame"); err != nil {
		t.Fatalf("SetDisplay (second slot): %v", err)
	}
	if _, err := db.SetDisplay(t.Context(), other, "title", "card_title"); err != nil {
		t.Fatalf("SetDisplay (other player): %v", err)
	}

	m, err = db.DisplayMap(t.Context(), player)
	if err != nil {
		t.Fatalf("DisplayMap: %v", err)
	}
	if len(m) != 2 || m["title"] != "card_title_2" || m["frame"] != "card_frame" {
		t.Errorf("map = %v, want the two slots this player set", m)
	}
	om, err := db.DisplayMap(t.Context(), other)
	if err != nil {
		t.Fatalf("DisplayMap (other): %v", err)
	}
	if len(om) != 1 || om["title"] != "card_title" {
		t.Errorf("other player's map = %v, want only their own slot", om)
	}

	// Clearing removes the row; clearing again, and clearing a slot that was never set, is not an
	// error — a client that retries is not making a mistake.
	for _, slot := range []string{"title", "title", "avatar"} {
		if err := db.ClearDisplay(t.Context(), player, slot); err != nil {
			t.Fatalf("ClearDisplay(%q): %v", slot, err)
		}
	}
	m, err = db.DisplayMap(t.Context(), player)
	if err != nil {
		t.Fatalf("DisplayMap after clearing: %v", err)
	}
	if len(m) != 1 || m["frame"] != "card_frame" {
		t.Errorf("map after clearing = %v, want only the frame", m)
	}

	// An unknown player reads as empty rather than failing: display slots belong to a profile the
	// caller already has, and this read is not where a missing one is discovered.
	if m, err := db.DisplayMap(t.Context(), uuid.NewV7()); err != nil || len(m) != 0 {
		t.Errorf("DisplayMap(unknown player) = %v, %v; want an empty map and no error", m, err)
	}
}

// TestDisplayMapOfAnotherPlayer: the internal profile read asks for a player's map by id alone, so
// it must answer that player's own rows and {} for one with nothing equipped, whoever asks.
func TestDisplayMapOfAnotherPlayer(t *testing.T) {
	db := testDB(t)
	a := newPlayer(t, db, "display-a-"+uuid.NewV7().String())
	b := newPlayer(t, db, "display-b-"+uuid.NewV7().String())
	if _, err := db.SetDisplay(t.Context(), a, "title", "card_title"); err != nil {
		t.Fatalf("SetDisplay: %v", err)
	}
	got, err := db.DisplayMap(t.Context(), a)
	if err != nil || len(got) != 1 || got["title"] != "card_title" {
		t.Fatalf("a's map = %v, %v", got, err)
	}
	got, err = db.DisplayMap(t.Context(), b)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("b's map = %v, %v, want an empty non-nil map", got, err)
	}
}
