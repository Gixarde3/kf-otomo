package store

// fitCopies decides, without a database, which copy_currency duplicates get their copy.

import (
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

func TestRollFitCopiesHonoursRoomInDrawOrder(t *testing.T) {
	draws := []ledger.Draw{
		{Item: "gem:1"},
		{Item: "gem:1", Duplicate: true, CopyItem: "copy:1"},
		{Item: "gem:2", Duplicate: true, CopyItem: "copy:2"},
		{Item: "gem:1", Duplicate: true, CopyItem: "copy:1"},
		{Item: "gem:1", Duplicate: true, CopyItem: "copy:1"},
		{Item: "gem:3", Duplicate: true, CopyItem: "copy:3"},
	}
	// copy:1 has room for 2, copy:2 for none, copy:3 is uncapped.
	got, dropped := fitCopies(draws, map[string]int64{"copy:1": 2, "copy:2": 0})
	if got["copy:1"] != 2 || got["copy:2"] != 0 || got["copy:3"] != 1 || len(got) != 2 {
		t.Errorf("granted = %v, want copy:1 2 and copy:3 1", got)
	}
	if dropped != 2 {
		t.Errorf("dropped = %d, want 2", dropped)
	}
	want := []string{"", "copy:1", "", "copy:1", "", "copy:3"}
	for i, d := range draws {
		if d.CopyItem != want[i] {
			t.Errorf("draw %d CopyItem = %q, want %q", i, d.CopyItem, want[i])
		}
	}
}

func TestRollFitCopiesWithNoCopiesGrantsNothing(t *testing.T) {
	draws := []ledger.Draw{{Item: "gem:1", Duplicate: true, PaidCurrency: "force", PaidAmount: 50}}
	got, dropped := fitCopies(draws, nil)
	if len(got) != 0 || dropped != 0 {
		t.Errorf("granted %v dropped %d, want nothing", got, dropped)
	}
	if draws[0].PaidAmount != 50 {
		t.Errorf("fitCopies touched the payment: %+v", draws[0])
	}
}
