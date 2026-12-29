package api

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/token"
)

const (
	rosterMatch = "018f4a3e-1c2d-7abc-8def-00000000aa01"
	rosterHost  = "018f4a3e-1c2d-7abc-8def-00000000bb01"
	rosterPeer  = "018f4a3e-1c2d-7abc-8def-00000000bb02"
)

// rosterFixture is a live p2p_host room for rosterMatch hosted by rosterHost, and a real issuer.
func rosterFixture(t *testing.T) (*fakeMatchStore, *fakeRoomStore, *token.Issuer, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	store := &fakeMatchStore{allocation: func(_ context.Context, matchID string) (pool.AllocationInfo, error) {
		if matchID != rosterMatch {
			return pool.AllocationInfo{}, pool.ErrNotFound
		}
		return pool.AllocationInfo{AllocationID: "alloc-1", ServerID: "room-7", Status: "active"}, nil
	}}
	rooms := &fakeRoomStore{hostOf: func(context.Context, string) (string, string, error) {
		return "p2p_host", strings.ToUpper(rosterHost), nil
	}}
	issuer := token.NewIssuer(priv, "otomo-allocator", "otomo-gameserver", time.Minute, nil)
	return store, rooms, issuer, pub
}

func signRoster(t *testing.T, store MatchStore, rooms RoomStore, signer RosterSigner, now time.Time, matchID, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	for _, rt := range rosterRoute(store, rooms, signer, func() time.Time { return now }, nil) {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/matches/"+matchID+"/roster", strings.NewReader(body)))
	return rec
}

const twoMembers = `{"members":[
 {"player_id":"` + rosterHost + `","display_name":"Host 🔥‮","loadout":[],"owned_items":["item.alpha"]},
 {"player_id":"` + rosterPeer + `","display_name":"Peer <&>","owned_items":["item.beta","item.gamma"]}]}`

// TestSignedRosterVerifiesOverItsPayload: the signature is over the payload bytes with the issuer's
// key and kid, the payload is the roster (room and host from the Allocator, never from the
// caller), names are cleaned, lists are never null, and it expires RosterTTL from now.
func TestSignedRosterVerifiesOverItsPayload(t *testing.T) {
	store, rooms, issuer, pub := rosterFixture(t)
	now := time.Unix(1_800_000_000, 0)
	rec := signRoster(t, store, rooms, issuer, now, rosterMatch, twoMembers)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var env RosterEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	payload, err := base64.RawURLEncoding.DecodeString(env.Payload)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := base64.RawURLEncoding.DecodeString(env.Signature)
	if err != nil {
		t.Fatal(err)
	}
	if env.Kid != issuer.Kid() || !ed25519.Verify(pub, payload, sig) {
		t.Fatalf("signature does not verify over the payload with kid %q", env.Kid)
	}
	// roster is for reading (its encoding may differ, e.g. <); it must decode to the payload.
	var fromRoster, fromPayload any
	_ = json.Unmarshal(env.Roster, &fromRoster)
	_ = json.Unmarshal(payload, &fromPayload)
	if a, _ := json.Marshal(fromRoster); string(a) != func() string { b, _ := json.Marshal(fromPayload); return string(b) }() {
		t.Fatalf("roster %s differs from the signed payload %s", env.Roster, payload)
	}
	var r Roster
	if err := json.Unmarshal(payload, &r); err != nil {
		t.Fatal(err)
	}
	if r.MatchID != rosterMatch || r.Room != "room-7" || r.HostPlayerID != rosterHost || r.ExpiresAt != now.Add(RosterTTL).Unix() {
		t.Fatalf("roster = %+v", r)
	}
	if len(r.Members) != 2 || r.Members[0].DisplayName != "Host 🔥" || r.Members[1].DisplayName != "Peer <&>" {
		t.Fatalf("members = %+v", r.Members)
	}
	if r.Members[1].Loadout == nil || len(r.Members[1].OwnedItems) != 2 {
		t.Fatalf("lists = %+v", r.Members[1])
	}
	// The deprecated name carries the same list for the deprecation window.
	if !slices.Equal(r.Members[1].OwnedSpells, r.Members[1].OwnedItems) ||
		!strings.Contains(string(payload), `"owned_items":["item.beta","item.gamma"],"owned_spells":["item.beta","item.gamma"]`) {
		t.Fatalf("payload does not carry the items under both names: %s", payload)
	}
	if !strings.Contains(string(payload), "<&>") {
		t.Fatalf("payload HTML-escaped: %s", payload)
	}
}

// TestSignedRosterAcceptsTheDeprecatedOwnedSpells: a Matchmaker from before the rename sends the
// items as owned_spells. They are read from there when owned_items is absent, and signed under
// both names; owned_items wins when a member has both.
func TestSignedRosterAcceptsTheDeprecatedOwnedSpells(t *testing.T) {
	store, rooms, issuer, _ := rosterFixture(t)
	body := `{"members":[
 {"player_id":"` + rosterHost + `","owned_spells":["item.old"]},
 {"player_id":"` + rosterPeer + `","owned_items":["item.new"],"owned_spells":["item.old"]}]}`
	rec := signRoster(t, store, rooms, issuer, time.Unix(1_800_000_000, 0), rosterMatch, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var env RosterEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(env.Payload)
	var r Roster
	if err := json.Unmarshal(payload, &r); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"item.old", "item.new"} {
		m := r.Members[i]
		if len(m.OwnedItems) != 1 || m.OwnedItems[0] != want || !slices.Equal(m.OwnedSpells, m.OwnedItems) {
			t.Errorf("member %d: owned_items %v, owned_spells %v; want [%s] under both", i, m.OwnedItems, m.OwnedSpells, want)
		}
	}
}

// TestSignedRosterRefusals: what the Allocator knows decides; a bad body never reaches the store.
func TestSignedRosterRefusals(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	onlyPeer := `{"members":[{"player_id":"` + rosterPeer + `","display_name":"p"}]}`
	cases := []struct {
		name   string
		mutate func(*fakeMatchStore, *fakeRoomStore)
		match  string
		body   string
		status int
		code   string
	}{
		{"no members", nil, rosterMatch, `{"members":[]}`, 400, "invalid_request"},
		{"bad player id", nil, rosterMatch, `{"members":[{"player_id":"x"}]}`, 400, "invalid_request"},
		{"duplicate", nil, rosterMatch, `{"members":[{"player_id":"` + rosterHost + `"},{"player_id":"` + strings.ToUpper(rosterHost) + `"}]}`, 400, "invalid_request"},
		{"bad item", nil, rosterMatch, `{"members":[{"player_id":"` + rosterHost + `","owned_items":["item alpha"]}]}`, 400, "invalid_request"},
		{"bad item under the old name", nil, rosterMatch, `{"members":[{"player_id":"` + rosterHost + `","owned_spells":["item alpha"]}]}`, 400, "invalid_request"},
		{"unknown field", nil, rosterMatch, `{"members":[{"player_id":"` + rosterHost + `"}],"room":"evil"}`, 400, "invalid_request"},
		{"unknown match", nil, "018f4a3e-1c2d-7abc-8def-00000000ffff", twoMembers, 404, "not_found"},
		{"match over", func(s *fakeMatchStore, _ *fakeRoomStore) {
			s.allocation = func(context.Context, string) (pool.AllocationInfo, error) {
				return pool.AllocationInfo{AllocationID: "a", ServerID: "room-7", Status: "ended"}, nil
			}
		}, rosterMatch, twoMembers, 409, "allocation_ended"},
		{"dedicated match", func(_ *fakeMatchStore, r *fakeRoomStore) {
			r.hostOf = func(context.Context, string) (string, string, error) { return "otomo-udp", "", nil }
		}, rosterMatch, twoMembers, 409, "not_p2p"},
		{"no host yet", func(_ *fakeMatchStore, r *fakeRoomStore) {
			r.hostOf = func(context.Context, string) (string, string, error) { return "p2p_host", "", nil }
		}, rosterMatch, twoMembers, 409, "no_host"},
		{"host missing from members", nil, rosterMatch, onlyPeer, 409, "host_not_in_roster"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, rooms, issuer, _ := rosterFixture(t)
			if tc.mutate != nil {
				tc.mutate(store, rooms)
			}
			rec := signRoster(t, store, rooms, issuer, now, tc.match, tc.body)
			var e struct {
				Error struct{ Code string } `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &e)
			if rec.Code != tc.status || e.Error.Code != tc.code {
				t.Fatalf("got %d %q, want %d %q (%s)", rec.Code, e.Error.Code, tc.status, tc.code, rec.Body.String())
			}
		})
	}
}

// TestRosterRouteOnlyWithRooms: no rooms (P2P off) means no route at all.
func TestRosterRouteOnlyWithRooms(t *testing.T) {
	store, _, issuer, _ := rosterFixture(t)
	if got := rosterRoute(store, nil, issuer, nil, nil); len(got) != 0 {
		t.Fatalf("%d routes without rooms", len(got))
	}
}

// TestRosterFixtureForTheSDK writes one real envelope, signed with the SDK tests' fixed key (seed
// 32×7), to $ROSTER_FIXTURE_OUT so the game repo's C# verifier test can check it byte for byte.
// Skipped unless the variable is set.
func TestRosterFixtureForTheSDK(t *testing.T) {
	out := os.Getenv("ROSTER_FIXTURE_OUT")
	if out == "" {
		t.Skip("ROSTER_FIXTURE_OUT not set")
	}
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = 7
	}
	issuer := token.NewIssuer(ed25519.NewKeyFromSeed(seed), "otomo-allocator", "otomo-gameserver", time.Minute, nil)
	store, rooms, _, _ := rosterFixture(t)
	rec := signRoster(t, store, rooms, issuer, time.Unix(1_800_000_000, 0), rosterMatch, twoMembers)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if err := os.WriteFile(out, rec.Body.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("kid %s", issuer.Kid())
}
