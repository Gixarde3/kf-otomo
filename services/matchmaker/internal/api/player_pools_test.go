package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/rules"
)

// The pools a party may queue in come from matchmaking.rules (03-matchmaker R8, R11). Each refusal
// writes nothing: the party is still idle afterwards.
func TestEnqueueIsCheckedAgainstThePools(t *testing.T) {
	q := newPlayerQueue(t)
	pool := "pool-" + uuid.New().String()
	loaded := &rules.Rules{DefaultPool: pool, Pools: map[string]rules.Pool{
		pool: {MatchSize: 8, PartyMaxSize: 4, Transport: "otomo-udp",
			Lobby: map[string][]string{"mode": {"standard", "practice"}}, Queue: rules.Queue{MaxWaitSeconds: 180}},
		"solo-" + pool: {MatchSize: 1, PartyMaxSize: 1, Transport: "otomo-udp", Queue: rules.Queue{MaxWaitSeconds: 60}},
	}}
	inForce := func() *rules.Rules { return loaded }

	cases := []struct {
		name   string
		rules  func() *rules.Rules
		body   string
		status int
		code   string
	}{
		{"no rules loaded yet", func() *rules.Rules { return nil }, `{"settings":{"mode":"standard"}}`,
			http.StatusServiceUnavailable, "queue_unavailable"},
		{"no rules wired", nil, `{"settings":{"mode":"standard"}}`,
			http.StatusServiceUnavailable, "queue_unavailable"},
		{"a pool the rules do not name", inForce, `{"pool_id":"nope","settings":{"mode":"standard"}}`,
			http.StatusBadRequest, "invalid_request"},
		{"settings the pool does not take", inForce, `{"settings":{"mode":"unlisted"}}`,
			http.StatusConflict, "no_pool_for_settings"},
		{"a setting the pool filters on, missing", inForce, `{"settings":{}}`,
			http.StatusConflict, "no_pool_for_settings"},
		{"a party larger than party_max_size", inForce, `{"pool_id":"solo-` + pool + `","settings":{}}`,
			http.StatusConflict, "party_too_large"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			leader := uuid.New().String()
			roster := partyOf(leader)
			h := Enqueue(PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: c.rules})
			status, body, _ := playerCall(t, h, http.MethodPost, matchURL(roster.PartyID), c.body, leader)
			if status != c.status || errorCode(body) != c.code {
				t.Fatalf("status %d code %q, want %d %s", status, errorCode(body), c.status, c.code)
			}
			state, err := q.DB.PartyState(context.Background(), roster.PartyID)
			if err != nil {
				t.Fatal(err)
			}
			if !state.Idle() {
				t.Fatalf("state after a refusal = %+v, want idle", state)
			}
		})
	}

	// Absent, the pool is the rules' default_pool (R8).
	leader := uuid.New().String()
	roster := partyOf(leader)
	h := Enqueue(PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: inForce})
	status, body, _ := playerCall(t, h, http.MethodPost, matchURL(roster.PartyID), `{"settings":{"mode":"practice"}}`, leader)
	if status != http.StatusCreated || body["pool_id"] != pool {
		t.Fatalf("enqueue with no pool = %d %v, want 201 in the default pool %s", status, body, pool)
	}
}
