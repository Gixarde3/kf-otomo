package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Economy lists a player's copies of instanced items in owned_items, one descriptor string each
// after the item's id (design/33 §7), and bounds what it answers so that the roster built from it
// fits this service's limits. These constants are Economy's side of that agreement
// (services/economy/internal/store/inventory.go): all the lists of one roster share
// ownedBudgetBytes, counted as the JSON they become, and a list that left descriptors out ends
// with "OMITTED:<n>". They are restated here because that package is another module's internal
// one; if Economy's budget grows, this test is what says whether the roster still fits.
//
// matchmakerMaxRosterEnvelope is the Matchmaker's side (maxRosterEnvelope in
// services/matchmaker/internal/allocation/roster.go): the most of this service's answer it reads.
const (
	economyOwnedBudgetBytes     = 192 << 10
	economyOmittedPrefix        = "OMITTED:"
	matchmakerMaxRosterEnvelope = 2 << 20
)

// TestSignedRosterAcceptsEconomysLargestAnswer: the largest roster Economy can cause is signed. A
// match of 64 members, every display name at its longest, every owned_items list filled to that
// member's whole share of Economy's budget with the longest descriptors there are and closed by
// the marker: the request stays inside maxRosterBodyBytes with room to spare, every entry is
// accepted as it is, the marker survives into the signed payload, and the answer (which carries
// the lists twice while owned_spells is a deprecated alias, and the payload twice, once as
// base64) fits what the Matchmaker reads of it.
func TestSignedRosterAcceptsEconomysLargestAnswer(t *testing.T) {
	store, rooms, issuer, _ := rosterFixture(t)

	const players = maxRosterMembers
	share := economyOwnedBudgetBytes / players
	// The longest descriptor Economy emits is maxRosterItemLength characters: it refuses, when
	// its rules load, an item whose descriptor could be longer.
	longest := func(i int) string {
		head := fmt.Sprintf("item.kind_%03d:zzzzzzzzzzzz:", i)
		return head + strings.Repeat("9", maxRosterItemLength-len(head))
	}
	members := make([]RosterMember, players)
	for m := range members {
		id := fmt.Sprintf("018f4a3e-1c2d-7abc-8def-0000000001%02x", m)
		if m == 0 {
			id = rosterHost
		}
		var owned []string
		used := 0
		add := func(entry string) bool {
			// Economy counts an entry as its characters, two quotes and a comma.
			if used+len(entry)+3 > share || len(owned) >= maxRosterItems {
				return false
			}
			owned = append(owned, entry)
			used += len(entry) + 3
			return true
		}
		marker := economyOmittedPrefix + "1234567890"
		used += len(marker) + 3 // Economy keeps the marker's room back
		for i := 0; i < 9; i++ {
			add(fmt.Sprintf("item.kind_%03d", i))
		}
		for i := 0; add(longest(i)); i++ {
		}
		owned = append(owned, marker)
		if len(owned) > maxRosterItems {
			t.Fatalf("the test built %d entries", len(owned))
		}
		members[m] = RosterMember{
			PlayerID:    id,
			DisplayName: strings.Repeat("🔥", maxRosterNameRunes), // four bytes a rune
			Loadout:     []string{},
			OwnedItems:  owned,
		}
	}
	body, err := json.Marshal(rosterRequest{Members: members})
	if err != nil {
		t.Fatal(err)
	}
	if len(body) > maxRosterBodyBytes {
		t.Fatalf("Economy's largest answer makes a roster request of %d bytes; the limit is %d", len(body), maxRosterBodyBytes)
	}
	// The margin the two budgets leave between them, so a change to either shows up here.
	if margin := maxRosterBodyBytes - len(body); margin < 16<<10 {
		t.Errorf("only %d bytes are left under the body limit; Economy's budget and this limit were set to leave at least 16 KiB", margin)
	}

	rec := signRoster(t, store, rooms, issuer, time.Unix(1_800_000_000, 0), rosterMatch, string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%.300s)", rec.Code, rec.Body.String())
	}
	if n := rec.Body.Len(); n > matchmakerMaxRosterEnvelope {
		t.Fatalf("the signed answer is %d bytes; the Matchmaker reads at most %d", n, matchmakerMaxRosterEnvelope)
	}
	var env RosterEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	payload, err := base64.RawURLEncoding.DecodeString(env.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var signed Roster
	if err := json.Unmarshal(payload, &signed); err != nil {
		t.Fatal(err)
	}
	if len(signed.Members) != players {
		t.Fatalf("signed members = %d, want %d", len(signed.Members), players)
	}
	for i, m := range signed.Members {
		want := members[i].OwnedItems
		if len(m.OwnedItems) != len(want) || m.OwnedItems[len(want)-1] != want[len(want)-1] || m.OwnedItems[9] != want[9] {
			t.Fatalf("member %d: the signed list is not the list that was sent", i)
		}
	}
}

// TestRosterEntryPatternAdmitsACopyAndTheMarker: the two shapes Economy adds to owned_items are
// roster entries as this service defines one.
func TestRosterEntryPatternAdmitsACopyAndTheMarker(t *testing.T) {
	for _, entry := range []string{
		"item.alpha:k3f9a2c17d0q:3.1.54.31.30.20.8.0.0.0.0",
		"gear:4010001:k3f9a2c17d0q:12.255.10000.255.10000.255.10000.255.10000.255.10000",
		economyOmittedPrefix + "41",
	} {
		if !rosterItemPattern.MatchString(entry) || len(entry) > maxRosterItemLength {
			t.Errorf("%q is not a roster entry", entry)
		}
	}
}
