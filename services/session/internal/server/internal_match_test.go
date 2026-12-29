package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/api"
	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/loadout"
	"github.com/otomo-live/otomo/services/session/internal/servicekey"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// internalKeys loads one key per internal role: the Allocator's, the Matchmaker's and
// chat's, as SESSION_CALLBACK_KEY_PATH, SESSION_MATCHMAKER_KEY_PATH and
// SESSION_CHAT_KEY_PATH would. It returns the loaded set and the key text per role, so a
// test can present the right one, a wrong one, or neither.
func internalKeys(t *testing.T) (*servicekey.Keys, map[servicekey.Role]string) {
	t.Helper()
	paths := map[servicekey.Role]string{}
	texts := map[servicekey.Role]string{}
	for _, role := range []servicekey.Role{servicekey.RoleAllocator, servicekey.RoleMatchmaker, servicekey.RoleChat, servicekey.RoleEconomy} {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		texts[role] = base64.RawURLEncoding.EncodeToString(raw)
		paths[role] = filepath.Join(t.TempDir(), string(role)+".key")
		if err := os.WriteFile(paths[role], []byte(texts[role]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := servicekey.LoadKeys(paths)
	if err != nil {
		t.Fatal(err)
	}
	return keys, texts
}

// stubMatchStore is a party store that succeeds, so a route's own caller can be checked
// against the status the route promises rather than against a store failure.
type stubMatchStore struct{}

func (stubMatchStore) PartyByID(context.Context, string) (*store.Party, error) {
	return &store.Party{ID: testPartyID, State: store.StateForming, Settings: map[string]string{}}, nil
}

func (stubMatchStore) RosterByID(context.Context, string) (*store.Roster, error) {
	return &store.Roster{PartyID: testPartyID, LeaderID: testPartyID, Players: []string{testPartyID}, Revision: 1}, nil
}

func (stubMatchStore) TransitionParty(context.Context, string, store.Transition) (*store.Party, []store.Notice, error) {
	return &store.Party{ID: testPartyID}, nil, nil
}

type stubPublisher struct{}

func (stubPublisher) Publish(context.Context, string, string, any) (events.Event, error) {
	return events.Event{Seq: 1}, nil
}

func call(t *testing.T, h *harness, method, url, key, body string) int {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// TestEveryInternalRouteAdmitsOnlyItsOwnKey is the internal listener's role matrix, in
// both directions. Every row of internalRoutes() is tried with every configured role's
// key, with a key no role owns and with no key at all: a route answers the callers it
// admits as want says, any other configured key is 403, and a missing or unknown one is
// 401. No internal path is a route on the public listener either.
//
// The roster row names two readers — the Matchmaker and chat — so want says which roles a
// row admits rather than assuming one, and the mirror direction is still asserted for every
// other role: chat's key opens the roster and nothing else, and the Allocator's opens one
// route fewer.
//
// want is a hand-written second copy of the table, the same convention api's specRoutes
// follows: a route added to the table without a row here fails, and a row with no route
// fails. Enumerating the table is what makes a route added later part of the matrix
// instead of being remembered in a list or not.
func TestEveryInternalRouteAdmitsOnlyItsOwnKey(t *testing.T) {
	// query is for the rows whose route refuses a request with no parameters at all: it is
	// appended to the path so the route answers its own caller what it promises rather than
	// the 400 for a missing one. Every other row leaves it empty.
	want := map[string]struct {
		query    string
		body     string
		status   int
		admitted []servicekey.Role
	}{
		api.AllocationEndedPattern:   {body: `{"party_id":"` + testPartyID + `","reason":"ended"}`, status: http.StatusNoContent, admitted: []servicekey.Role{servicekey.RoleAllocator}},
		api.PartyReadPattern:         {status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleMatchmaker}},
		api.PartyRosterPattern:       {status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleMatchmaker, servicekey.RoleChat}},
		api.PartyStatePattern:        {body: `{"from":"forming","to":"queued"}`, status: http.StatusNoContent, admitted: []servicekey.Role{servicekey.RoleMatchmaker}},
		api.MatchEventPattern:        {body: `{"player_id":"` + testPartyID + `","type":"match.found","payload":{}}`, status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleMatchmaker}},
		api.RankAwardPattern:         {body: testRankAwardBody(), status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleMatchmaker}},
		api.RankBoardPattern:         {query: "?rule_type=ranked", status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleMatchmaker}},
		api.RankPlayerPattern:        {status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleMatchmaker}},
		api.PlayerProfilePattern:     {status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleMatchmaker, servicekey.RoleEconomy}},
		api.PlayerLoadoutPattern:     {status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleMatchmaker}},
		api.PlayerLoadoutsPattern:    {body: `{"player_ids":["` + testPartyID + `"]}`, status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleMatchmaker}},
		api.ExtWritePattern:          {body: testExtWriteBody(), status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleMatchmaker}},
		api.PlayerAgePattern:         {status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleChat, servicekey.RoleEconomy, servicekey.RoleMatchmaker}},
		api.PlayerAgeSetPattern:      {body: `{"age_state":"minor"}`, status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleMatchmaker}},
		api.PlayerExperimentsPattern: {status: http.StatusOK, admitted: []servicekey.Role{servicekey.RoleEconomy}},
	}

	keys, byRole := internalKeys(t)
	_, others := internalKeys(t)
	stranger := others[servicekey.RoleAllocator]
	h := newHarness(t, func(d *Deps) {
		d.CallbackKeys = keys
		d.Handlers = &api.Handlers{Match: stubMatchStore{}, Publisher: stubPublisher{}, Returns: &fakeReturner{}, Ranks: stubRankStore{}, Exts: stubExts{}, Profiles: stubProfiles{}, Loadouts: stubLoadouts{}, LoadoutRules: stubLoadoutRules{}, Ages: stubAges{}}
	})
	internal := "http://" + h.InternalAddr().String()

	seen := make(map[string]bool, len(want))
	for _, rt := range internalRoutes() {
		row, ok := want[rt.Pattern]
		if !ok {
			t.Errorf("%s is in the table but has no row in this test", rt.Pattern)
			continue
		}
		seen[rt.Pattern] = true
		method, _, _ := strings.Cut(rt.Pattern, " ")
		path := concretePath(rt.Pattern)

		t.Run(rt.Pattern, func(t *testing.T) {
			for _, role := range []servicekey.Role{servicekey.RoleAllocator, servicekey.RoleMatchmaker, servicekey.RoleChat, servicekey.RoleEconomy} {
				got := call(t, h, method, internal+path+row.query, byRole[role], row.body)
				if slices.Contains(row.admitted, role) {
					if got != row.status {
						t.Errorf("%s's key on its own route = %d, want %d", role, got, row.status)
					}
					continue
				}
				if got != http.StatusForbidden {
					t.Errorf("%s's key on %s = %d, want 403", role, rt.Pattern, got)
				}
			}
			// The row's own list is the same decision the table states: a role this test
			// expects a route to admit must be a role the route names, or the matrix is
			// proving something about a rule the service does not have.
			if !slices.Equal(row.admitted, rt.Roles) {
				t.Errorf("%s admits %v, this test expects %v", rt.Pattern, rt.Roles, row.admitted)
			}
			if got := call(t, h, method, internal+path+row.query, "", row.body); got != http.StatusUnauthorized {
				t.Errorf("no key on %s = %d, want 401", rt.Pattern, got)
			}
			if got := call(t, h, method, internal+path+row.query, stranger, row.body); got != http.StatusUnauthorized {
				t.Errorf("an unknown key on %s = %d, want 401", rt.Pattern, got)
			}
			// And the other direction: no internal path is a route on the public
			// listener, which is the only one a gateway reaches.
			if got := call(t, h, method, h.publicURL+path+row.query, h.playerToken(t), row.body); got != http.StatusNotFound {
				t.Errorf("%s on the public listener with a player token = %d, want 404", rt.Pattern, got)
			}
		})
	}
	for pattern := range want {
		if !seen[pattern] {
			t.Errorf("the table no longer has %s, which this test lists", pattern)
		}
	}
}

// stubProfiles finds every player, so the profile read answers its own caller 200 and the
// matrix tells a rendered profile from a refused key.
type stubProfiles struct{ api.ProfileStore }

// stubAges answers every player as unknown and stores whatever it is given.
type stubAges struct{}

func (stubAges) GetAge(_ context.Context, id uuid.UUID) (store.Age, error) {
	return store.Age{PlayerID: id, State: store.AgeUnknown}, nil
}

func (stubAges) SetAge(_ context.Context, id uuid.UUID, c store.AgeChange) (store.Age, error) {
	return store.Age{PlayerID: id, State: c.State, SetBy: c.SetBy}, nil
}

func (stubProfiles) GetProfile(_ context.Context, id uuid.UUID) (store.Profile, error) {
	return store.Profile{PlayerID: id, DisplayName: "Tanuki", Discriminator: 4417, Ext: []byte("{}")}, nil
}

type stubLoadouts struct{ api.LoadoutStore }

func (stubLoadouts) GetLive(_ context.Context, id uuid.UUID, v int, _ time.Duration) (store.Loadout, error) {
	return store.Loadout{PlayerID: id, SchemaVersion: v, Revision: 1, Document: []byte(`{"schema_version":1,"revision":1}`)}, nil
}

type stubLoadoutRules struct{ api.LoadoutRules }

func (stubLoadoutRules) Policy(context.Context) (loadout.Policy, error) {
	return loadout.Policy{ActiveVersion: 1}, nil
}
